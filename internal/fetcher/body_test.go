package fetcher

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"io"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

func gzipEncode(data []byte) ([]byte, error) {
	return compressWith(func(w io.Writer) io.WriteCloser { return gzip.NewWriter(w) }, data)
}

func zlibEncode(data []byte) ([]byte, error) {
	return compressWith(func(w io.Writer) io.WriteCloser { return zlib.NewWriter(w) }, data)
}

func rawDeflateEncode(data []byte) ([]byte, error) {
	return compressWith(func(w io.Writer) io.WriteCloser {
		fw, _ := flate.NewWriter(w, flate.DefaultCompression)
		return fw
	}, data)
}

func brotliEncode(data []byte) ([]byte, error) {
	return compressWith(func(w io.Writer) io.WriteCloser { return brotli.NewWriter(w) }, data)
}

func zstdEncode(data []byte) ([]byte, error) {
	return compressWith(func(w io.Writer) io.WriteCloser {
		enc, _ := zstd.NewWriter(w)
		return enc
	}, data)
}

// compressWith writes data through newWriter and returns the compressed bytes.
func compressWith(newWriter func(io.Writer) io.WriteCloser, data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := newWriter(&buf)
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func TestDecodeContent(t *testing.T) {
	t.Parallel()

	payload := []byte("<html><body>decoded payload</body></html>")
	tests := []struct {
		name   string
		header string
		encode func([]byte) ([]byte, error)
	}{
		{name: "gzip", header: "gzip", encode: gzipEncode},
		{name: "deflate zlib wrapped", header: "deflate", encode: zlibEncode},
		{name: "deflate raw", header: "deflate", encode: rawDeflateEncode},
		{name: "brotli", header: "br", encode: brotliEncode},
		{name: "zstd", header: "zstd", encode: zstdEncode},
		{
			name:   "gzip then brotli",
			header: "gzip, br",
			encode: func(data []byte) ([]byte, error) {
				inner, err := gzipEncode(data)
				if err != nil {
					return nil, err
				}
				return brotliEncode(inner)
			},
		},
		{name: "identity", header: "identity", encode: func(data []byte) ([]byte, error) { return data, nil }},
		{name: "empty header", header: "", encode: func(data []byte) ([]byte, error) { return data, nil }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			encoded, err := tc.encode(payload)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			reader, cleanup, err := decodeContent(bytes.NewReader(encoded), tc.header)
			if err != nil {
				t.Fatalf("decodeContent: %v", err)
			}
			defer cleanup()
			got, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !bytes.Equal(got, payload) {
				t.Errorf("decoded = %q, want %q", got, payload)
			}
		})
	}
}

func TestDecodeContentRejectsTooManyCodings(t *testing.T) {
	t.Parallel()

	// gzipLayers returns payload gzipped depth times, so a header listing depth gzip codings decodes it.
	gzipLayers := func(depth int) []byte {
		data := []byte("<html><body>layered</body></html>")
		for range depth {
			encoded, err := gzipEncode(data)
			if err != nil {
				t.Fatalf("gzip: %v", err)
			}
			data = encoded
		}
		return data
	}
	tests := []struct {
		name    string
		header  string
		depth   int
		wantErr bool
	}{
		{name: "at limit", header: "gzip, gzip, gzip", depth: 3, wantErr: false},
		{name: "identity ignored", header: "identity, gzip, identity, gzip, identity, gzip", depth: 3, wantErr: false},
		{name: "over limit", header: "gzip, gzip, gzip, gzip", depth: 4, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reader, cleanup, err := decodeContent(bytes.NewReader(gzipLayers(tc.depth)), tc.header)
			if err == nil {
				defer cleanup()
				if _, err = io.ReadAll(reader); err != nil {
					t.Fatalf("read decoded body: %v", err)
				}
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("decodeContent(%q) error = %v, wantErr %v", tc.header, err, tc.wantErr)
			}
		})
	}
}

func TestDecodeContentUnsupportedCoding(t *testing.T) {
	t.Parallel()

	_, _, err := decodeContent(bytes.NewReader([]byte("x")), "compress")
	if err == nil {
		t.Fatal("decodeContent accepted unsupported coding compress")
	}
}

func TestReadBodyLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		size    int
		limit   int64
		wantErr bool
	}{
		{name: "exactly at limit", size: 1024, limit: 1024},
		{name: "one byte over limit", size: 1025, limit: 1024, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			data, err := readBody(bytes.NewReader(make([]byte, tc.size)), "", tc.limit)
			if !tc.wantErr {
				if err != nil || len(data) != tc.size {
					t.Fatalf("readBody = %d bytes, %v; want %d bytes", len(data), err, tc.size)
				}
				return
			}
			if code, _ := rcerr.CodeOf(err); code != rcerr.CodeBodyTooLarge {
				t.Fatalf("error = %v, want BODY_TOO_LARGE", err)
			}
		})
	}
}

func TestDecodeCharset(t *testing.T) {
	t.Parallel()

	sjis, err := japanese.ShiftJIS.NewEncoder().String("日本語テキスト")
	if err != nil {
		t.Fatalf("encode Shift_JIS: %v", err)
	}
	latin1, err := charmap.ISO8859_1.NewEncoder().String("café")
	if err != nil {
		t.Fatalf("encode ISO-8859-1: %v", err)
	}

	metaLatin1Prefix := `<meta charset="iso-8859-1"><p>`
	metaShiftJISPrefix := `<meta charset="shift_jis"><p>`
	metaLatin2Prefix := `<meta charset="iso-8859-2"><p>`

	tests := []struct {
		name        string
		mediaType   string
		contentType string
		input       []byte
		wantText    string
		wantCharset string
	}{
		{
			name:        "shift_jis from header",
			mediaType:   "text/html",
			contentType: "text/html; charset=Shift_JIS",
			input:       []byte(sjis),
			wantText:    "日本語テキスト",
			wantCharset: "shift_jis",
		},
		{
			name:        "iso-8859-1 from header",
			mediaType:   "text/html",
			contentType: "text/html; charset=ISO-8859-1",
			input:       []byte(latin1),
			wantText:    "café",
			wantCharset: "windows-1252",
		},
		{
			name:        "utf-8 bom stripped",
			mediaType:   "text/plain",
			contentType: "text/plain; charset=utf-8",
			input:       []byte("\xef\xbb\xbfhi"),
			wantText:    "hi",
			wantCharset: "utf-8",
		},
		{
			name:        "xhtml decoded",
			mediaType:   "application/xhtml+xml",
			contentType: "application/xhtml+xml; charset=ISO-8859-1",
			input:       []byte(latin1),
			wantText:    "café",
			wantCharset: "windows-1252",
		},
		{
			name:        "undeclared invalid utf-8 decoded as windows-1252",
			mediaType:   "text/html",
			contentType: "text/html",
			input:       []byte(latin1),
			wantText:    "café",
			wantCharset: "windows-1252",
		},
		{
			name:        "undeclared utf-8 decoded as utf-8",
			mediaType:   "text/html",
			contentType: "text/html",
			input:       []byte("café"),
			wantText:    "café",
			wantCharset: "utf-8",
		},
		{
			name:        "undeclared utf-8 beyond sniff window decoded as utf-8",
			mediaType:   "text/html",
			contentType: "text/html",
			input:       []byte(strings.Repeat("a", 1100) + "café"),
			wantText:    strings.Repeat("a", 1100) + "café",
			wantCharset: "utf-8",
		},
		{
			name:        "http iso-8859-1 with utf-8 bytes stays windows-1252",
			mediaType:   "text/html",
			contentType: "text/html; charset=ISO-8859-1",
			input:       []byte("café"),
			wantText:    "cafÃ©",
			wantCharset: "windows-1252",
		},
		{
			name:        "http windows-1252 with utf-8 bytes stays windows-1252",
			mediaType:   "text/html",
			contentType: "text/html; charset=windows-1252",
			input:       []byte("café"),
			wantText:    "cafÃ©",
			wantCharset: "windows-1252",
		},
		{
			name:        "undeclared ascii left unchanged",
			mediaType:   "text/html",
			contentType: "text/html",
			input:       []byte("<p>plain ascii</p>"),
			wantText:    "<p>plain ascii</p>",
			wantCharset: "windows-1252",
		},
		{
			name:        "meta iso-8859-1 invalid utf-8 decoded as windows-1252",
			mediaType:   "text/html",
			contentType: "text/html",
			input:       []byte(metaLatin1Prefix + string(latin1)),
			wantText:    metaLatin1Prefix + "café",
			wantCharset: "windows-1252",
		},
		{
			name:        "meta iso-8859-1 valid utf-8 overridden to utf-8",
			mediaType:   "text/html",
			contentType: "text/html",
			input:       []byte(metaLatin1Prefix + "café"),
			wantText:    metaLatin1Prefix + "café",
			wantCharset: "utf-8",
		},
		{
			name:        "meta iso-8859-2 valid utf-8 stays iso-8859-2",
			mediaType:   "text/html",
			contentType: "text/html",
			input:       []byte(metaLatin2Prefix + "café"),
			wantText:    metaLatin2Prefix + "caf\u0102\u0160",
			wantCharset: "iso-8859-2",
		},
		{
			name:        "meta shift_jis decoded",
			mediaType:   "text/html",
			contentType: "text/html",
			input:       []byte(metaShiftJISPrefix + string(sjis)),
			wantText:    metaShiftJISPrefix + "日本語テキスト",
			wantCharset: "shift_jis",
		},
		{
			name:        "json left untouched",
			mediaType:   "application/json",
			contentType: "application/json",
			input:       []byte("\xe9"),
			wantText:    "\xe9",
			wantCharset: "",
		},
		{
			name:        "binary left untouched",
			mediaType:   "image/png",
			contentType: "image/png",
			input:       []byte{0xff, 0x00, 0x01},
			wantText:    "\xff\x00\x01",
			wantCharset: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, charsetName, err := decodeCharset(tc.input, tc.mediaType, tc.contentType, 1<<20)
			if err != nil {
				t.Fatalf("decodeCharset: %v", err)
			}
			if string(got) != tc.wantText {
				t.Errorf("text = %q, want %q", got, tc.wantText)
			}
			if charsetName != tc.wantCharset {
				t.Errorf("charset = %q, want %q", charsetName, tc.wantCharset)
			}
		})
	}
}

// TestDecodeCharsetUTF8FallbackEnforcesLimit checks that when the sniff window is pure ASCII (causing
// DetermineEncoding to guess windows-1252) and the tail contains valid UTF-8, the UTF-8 fallback still enforces limit.
func TestDecodeCharsetUTF8FallbackEnforcesLimit(t *testing.T) {
	t.Parallel()

	input := []byte(strings.Repeat("a", textSniffBytes+200) + "café")

	got, charsetName, err := decodeCharset(input, "text/html", "text/html", int64(len(input)))
	if err != nil {
		t.Fatalf("decodeCharset at exact limit: %v", err)
	}
	if charsetName != "utf-8" || !bytes.Equal(got, input) {
		t.Fatalf("decodeCharset at exact limit = (%d bytes, %q), want (%d bytes, utf-8)", len(got), charsetName, len(input))
	}

	_, _, err = decodeCharset(input, "text/html", "text/html", int64(len(input)-1))
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeBodyTooLarge {
		t.Fatalf("decodeCharset over limit error = %v, want %s", err, rcerr.CodeBodyTooLarge)
	}
}

func TestDecodeCharsetSniffedUTF8ReplacesInvalidBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    []byte
		wantText string
	}{
		{
			name:     "invalid byte beyond sniff window",
			input:    []byte("é" + strings.Repeat("a", 2000) + "\xff"),
			wantText: "é" + strings.Repeat("a", 2000) + "\uFFFD",
		},
		{
			name:     "invalid byte after short utf-8 prefix",
			input:    []byte("é\xff"),
			wantText: "é\uFFFD",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, _, err := decodeCharset(tc.input, "text/html", "text/html", 1<<20)
			if err != nil {
				t.Fatalf("decodeCharset: %v", err)
			}
			if !utf8.Valid(got) {
				t.Fatalf("decodeCharset output is not valid UTF-8: %q", got)
			}
			if string(got) != tc.wantText {
				t.Errorf("text = %q, want %q", got, tc.wantText)
			}
		})
	}
}

func TestMediaTypeOf(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"Text/HTML; charset=UTF-8": "text/html",
		"application/pdf":          "application/pdf",
		"":                         "",
	}
	for in, want := range tests {
		if got := mediaTypeOf(in); got != want {
			t.Errorf("mediaTypeOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// hostileZstdFrame is a 9-byte zstd frame declaring a 512 MiB window with an empty last block.
var hostileZstdFrame = []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x98, 0x01, 0x00, 0x00}

// TestReadBodyRejectsHostileZstdWindow checks that a frame declaring a window above zstdMaxWindowBytes
// fails without allocating the declared window. It is not parallel: it reads process-wide allocation counters.
func TestReadBodyRejectsHostileZstdWindow(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := readBody(bytes.NewReader(hostileZstdFrame), "zstd", 1<<20)
	runtime.ReadMemStats(&after)

	if err == nil {
		t.Fatal("readBody accepted a 512 MiB zstd window")
	}
	const allocLimit = 64 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > allocLimit {
		t.Fatalf("readBody allocated %d bytes for a hostile zstd frame, want at most %d", allocated, allocLimit)
	}
}

// countingReader counts the bytes that Read returns from r.
type countingReader struct {
	r io.Reader
	n int64
}

// Read reads from r and adds the bytes it returns to n.
func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// gzipBomb returns a reader that streams a gzip of expanded zero bytes as it is read. Closing the reader stops the
// producer goroutine.
func gzipBomb(expanded int) *io.PipeReader {
	pr, pw := io.Pipe()
	go func() {
		zw := gzip.NewWriter(pw)
		chunk := make([]byte, 64<<10)
		for written := 0; written < expanded; written += len(chunk) {
			if _, err := zw.Write(chunk); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		_ = pw.CloseWithError(zw.Close())
	}()
	return pr
}

// TestReadBodyGzipBombStaysBounded streams a 128 MiB gzip of zeros with a 1 MiB cap. The decoder must produce exactly
// limit+1 bytes before the read stops, so a read that buffers more than the cap fails the test. The read must fail with
// BODY_TOO_LARGE, and readBody must not allocate anything close to the expanded size. It is not parallel: it reads
// process-wide allocation counters.
func TestReadBodyGzipBombStaysBounded(t *testing.T) {
	const expanded = 128 << 20
	const limit = 1 << 20

	bomb := gzipBomb(expanded)
	defer func() { _ = bomb.Close() }()
	decoded, cleanup, err := decodeContent(bomb, "gzip")
	if err != nil {
		t.Fatalf("decodeContent: %v", err)
	}
	defer cleanup()
	counted := &countingReader{r: decoded}
	_, err = readDecoded(counted, limit)

	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeBodyTooLarge {
		t.Fatalf("readDecoded error = %v, want BODY_TOO_LARGE", err)
	}
	if counted.n != limit+1 {
		t.Fatalf("decoder produced %d bytes, want exactly %d (the limit plus one)", counted.n, limit+1)
	}

	bomb2 := gzipBomb(expanded)
	defer func() { _ = bomb2.Close() }()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = readBody(bomb2, "gzip", limit)
	runtime.ReadMemStats(&after)

	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeBodyTooLarge {
		t.Fatalf("readBody error = %v, want BODY_TOO_LARGE", err)
	}
	const allocLimit = 64 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > allocLimit {
		t.Fatalf("readBody allocated %d bytes for a gzip bomb, want at most %d", allocated, allocLimit)
	}
}

// TestDecodeCharsetUTF8ReturnsInputWithoutCopy checks that valid UTF-8 comes back as the same backing array, with
// only a leading BOM cut off, and that invalid UTF-8 is still decoded into a new slice.
func TestDecodeCharsetUTF8ReturnsInputWithoutCopy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		input       []byte
		contentType string
		// wantOffset is the index in input where the returned slice starts.
		wantOffset int
		wantCopy   bool
	}{
		{name: "declared utf-8 is not copied", input: []byte("<p>café</p>"), contentType: "text/html; charset=utf-8", wantOffset: 0},
		{name: "sniffed utf-8 is not copied", input: []byte("<p>café</p>"), contentType: "text/html", wantOffset: 0},
		{name: "bom is cut without a copy", input: append([]byte(utf8BOM), "<p>café</p>"...), contentType: "text/html", wantOffset: 3},
		{name: "invalid utf-8 is decoded into a copy", input: []byte("<p>\xff</p>"), contentType: "text/html; charset=utf-8", wantCopy: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, _, err := decodeCharset(tt.input, "text/html", tt.contentType, 1<<20)
			if err != nil {
				t.Fatalf("decodeCharset: %v", err)
			}
			if tt.wantCopy {
				if len(got) > 0 && &got[0] == &tt.input[0] {
					t.Fatal("decodeCharset returned the input array for invalid UTF-8, want a decoded copy")
				}
				return
			}
			if len(got) == 0 || &got[0] != &tt.input[tt.wantOffset] {
				t.Fatalf("decodeCharset returned a copy of valid UTF-8, want the input array at offset %d", tt.wantOffset)
			}
		})
	}
}

// fuzzCodings are the Content-Encoding values FuzzReadBody chooses from, including stacked and unknown codings.
var fuzzCodings = []string{"", "identity", "gzip", "deflate", "br", "zstd", "gzip, gzip", "gzip, br, zstd", "gzip, gzip, gzip, gzip", "x-unknown"}

// FuzzReadBody feeds arbitrary compressed bodies from untrusted servers to readBody. Whatever the bytes and the
// coding, it must not panic and must never return more than the limit: a decompression bomb or a broken stream ends
// in BODY_TOO_LARGE or FETCH_FAILED once mapped by failure, as Fetch does.
func FuzzReadBody(f *testing.F) {
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(bytes.Repeat([]byte("a"), 1<<20))
	_ = w.Close()
	f.Add(uint8(2), gz.Bytes())
	f.Add(uint8(0), []byte("plain"))
	f.Add(uint8(3), []byte{0x78, 0x9c, 0x03, 0x00})
	f.Add(uint8(5), []byte{0x28, 0xb5, 0x2f, 0xfd})
	f.Fuzz(func(t *testing.T, coding uint8, body []byte) {
		const limit = 64 << 10
		data, err := readBody(bytes.NewReader(body), fuzzCodings[int(coding)%len(fuzzCodings)], limit)
		if err != nil {
			// Fetch maps a read error with failure, as finish does.
			if code, ok := rcerr.CodeOf(failure(context.Background(), err)); !ok || (code != rcerr.CodeBodyTooLarge && code != rcerr.CodeFetchFailed) {
				t.Fatalf("readBody error %v, want BODY_TOO_LARGE or FETCH_FAILED", err)
			}
			return
		}
		if len(data) > limit {
			t.Fatalf("readBody returned %d bytes, more than the %d-byte limit", len(data), limit)
		}
	})
}

// FuzzDecodeCharset feeds arbitrary bytes and Content-Type values from untrusted servers to decodeCharset. A textual
// body must come back as valid UTF-8 without a BOM and within the limit, whatever its declared or sniffed charset.
func FuzzDecodeCharset(f *testing.F) {
	f.Add([]byte("caf\xe9"), "text/html; charset=windows-1252")
	f.Add([]byte("\xef\xbb\xbfhello"), "text/plain")
	f.Add([]byte(`<meta charset="shift_jis">`+"\x82\xa0"), "text/html")
	f.Add([]byte("\xff\xfeh\x00i\x00"), "text/html; charset=utf-16")
	f.Add([]byte("\x1b$B$\"\x1b(B"), "text/html; charset=iso-2022-jp")
	f.Add([]byte(strings.Repeat("a", 1200)+"café"), "text/html")
	f.Fuzz(func(t *testing.T, data []byte, contentType string) {
		const limit = 64 << 10
		mediaType := mediaTypeOf(contentType)
		out, _, err := decodeCharset(data, mediaType, contentType, limit)
		if err != nil {
			if code, ok := rcerr.CodeOf(err); !ok || (code != rcerr.CodeBodyTooLarge && code != rcerr.CodeFetchFailed) {
				t.Fatalf("decodeCharset error %v, want BODY_TOO_LARGE or FETCH_FAILED", err)
			}
			return
		}
		if !isTextual(mediaType) {
			if !bytes.Equal(out, data) {
				t.Fatal("decodeCharset changed a non-textual body")
			}
			return
		}
		if !utf8.Valid(out) || bytes.HasPrefix(out, []byte(utf8BOM)) || len(out) > limit {
			t.Fatalf("decodeCharset output: valid UTF-8 %t, BOM %t, %d bytes (limit %d)", utf8.Valid(out), bytes.HasPrefix(out, []byte(utf8BOM)), len(out), limit)
		}
	})
}
