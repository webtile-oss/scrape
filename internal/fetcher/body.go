package fetcher

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/unicode"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// utf8BOM is the UTF-8 byte order mark, removed from decoded text.
const utf8BOM = "\xef\xbb\xbf"

// textSniffBytes is how many leading body bytes the charset detector examines.
const textSniffBytes = 1024

// zstdMaxWindowBytes caps the window a zstd frame may declare, as fhttp does per RFC 9659.
// The decoder default allows 512 MiB, which a 9-byte hostile frame can make it allocate.
const zstdMaxWindowBytes = 8 << 20

// bodyGrowStep is how many bytes a resident-body reservation grows by when the body read passes it.
const bodyGrowStep = 1 << 20

// bodyInitialReserve is the resident-body reservation of a response whose size is not known in advance.
const bodyInitialReserve = 2 << 20

// maxContentCodings caps how many non-identity codings one Content-Encoding value may list.
// Each coding allocates its own decoder, so an unbounded list lets a server stack them far past the zstd window cap.
const maxContentCodings = 3

// readBody decodes body according to contentEncoding and returns at most limit decoded bytes.
func readBody(body io.Reader, contentEncoding string, limit int64) ([]byte, error) {
	return readBodyCharged(body, contentEncoding, limit, nil)
}

// readBodyCharged is readBody for a response whose decoded bytes are charged to the resident-body budget. A
// failed growth of the charge is returned as the charge's error. A nil charge reads without one.
func readBodyCharged(body io.Reader, contentEncoding string, limit int64, charge *bodyCharge) ([]byte, error) {
	decoded, cleanup, err := decodeContent(body, contentEncoding)
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeFetchFailed, "decode content", err)
	}
	defer cleanup()

	if charge == nil {
		return readDecoded(decoded, limit)
	}
	data, err := readDecoded(charge.wrap(decoded), limit)
	if charge.err != nil {
		return nil, charge.err
	}
	return data, err
}

// readDecoded returns at most limit bytes of the decoded stream.
//
// It reads through io.LimitReader(limit+1), so a stream that expands past limit fails with BODY_TOO_LARGE without being
// held in memory. It is split out of readBody so that tests can count the bytes the decoder produces.
func readDecoded(decoded io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(decoded, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, rcerr.New(rcerr.CodeBodyTooLarge, fmt.Sprintf("decoded body exceeds %d bytes", limit))
	}
	return data, nil
}

// decodeContent wraps body in the decoders named by a Content-Encoding value.
//
// Codings are applied in reverse header order, as the sender applied them. An empty value or
// "identity" passes the body through. A value with more than maxContentCodings other codings is
// rejected before any decoder is built. The returned cleanup releases decoders that hold goroutines.
//
// Decoding happens here, not in the transports. The std transport never decodes. The tls-client
// transports decode a response whose Content-Encoding is exactly one of gzip, deflate, br, or zstd
// and strip that header, so this function sees a compressed body only for other headers, such as
// "identity, gzip", and for the std backend.
func decodeContent(body io.Reader, contentEncoding string) (io.Reader, func(), error) {
	var closers []func()
	cleanup := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}

	reader := body
	codings := strings.Split(contentEncoding, ",")
	if n := countCodings(codings); n > maxContentCodings {
		return nil, nil, fmt.Errorf("%d content codings exceed the limit of %d", n, maxContentCodings)
	}
	for i := len(codings) - 1; i >= 0; i-- {
		coding := strings.ToLower(strings.TrimSpace(codings[i]))
		var err error
		switch coding {
		case "", "identity":
		case "gzip", "x-gzip":
			reader, err = gzip.NewReader(reader)
		case "deflate":
			reader, err = newDeflateReader(reader)
		case "br":
			reader = brotli.NewReader(reader)
		case "zstd":
			var dec *zstd.Decoder
			dec, err = zstd.NewReader(reader, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(zstdMaxWindowBytes))
			if err == nil {
				closers = append(closers, dec.Close)
				reader = dec
			}
		default:
			err = fmt.Errorf("unsupported content coding %q", coding)
		}
		if err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	return reader, cleanup, nil
}

// countCodings returns how many of codings apply a transform, ignoring empty and identity entries.
func countCodings(codings []string) int {
	n := 0
	for _, c := range codings {
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "", "identity":
		default:
			n++
		}
	}
	return n
}

// newDeflateReader decodes a "deflate" body, which is zlib-wrapped by RFC 9110 but is sent raw by some servers.
//
// A zlib header is recognized by its compression method 8 and its two-byte checksum (the header
// value is a multiple of 31); anything else is decoded as raw DEFLATE.
func newDeflateReader(r io.Reader) (io.Reader, error) {
	buffered := bufio.NewReader(r)
	head, _ := buffered.Peek(2)
	if len(head) == 2 && head[0]&0x0f == 8 && (uint16(head[0])<<8|uint16(head[1]))%31 == 0 {
		zr, err := zlib.NewReader(buffered)
		if err != nil {
			return nil, err
		}
		return zr, nil
	}
	return flate.NewReader(buffered), nil
}

// decodeCharset converts textual data to UTF-8 and strips a leading UTF-8 BOM.
//
// The UTF-8 output must not exceed limit bytes, or decodeCharset returns BODY_TOO_LARGE. Textual
// media types are text/*, application/xhtml+xml, application/xml, and any +xml type.
// Other data is returned unchanged with an empty charset name.
func decodeCharset(data []byte, mediaType, contentType string, limit int64) ([]byte, string, error) {
	if !isTextual(mediaType) {
		return data, "", nil
	}
	sniff := data
	if len(sniff) > textSniffBytes {
		sniff = sniff[:textSniffBytes]
	}
	enc, name, certain := charset.DetermineEncoding(sniff, contentType)
	if name == "windows-1252" && !certain && containsNonASCII(data) && utf8.Valid(data) {
		// The sniff window cut off the UTF-8 bytes, so the default was a guess and the full body is UTF-8.
		// Fall through to the utf-8 branch so BOM trimming and the size limit check run uniformly.
		name = "utf-8"
	}
	if name == "utf-8" && utf8.Valid(data) {
		// Valid UTF-8 decodes to the same bytes, so the data is returned without a copy. Only the BOM is cut.
		decoded := bytes.TrimPrefix(data, []byte(utf8BOM))
		if int64(len(decoded)) > limit {
			return nil, "", rcerr.New(rcerr.CodeBodyTooLarge, fmt.Sprintf("decoded text exceeds %d bytes", limit))
		}
		return decoded, name, nil
	}
	if enc == encoding.Nop {
		// Nop passes bytes through unchanged. The UTF-8 decoder replaces invalid sequences with U+FFFD, as the declared-charset path does.
		enc = unicode.UTF8
	}
	// The reader stops after limit plus the BOM length, so decoding never allocates more than
	// limit bytes of output, whatever the expansion of the source encoding.
	decoded, err := io.ReadAll(io.LimitReader(enc.NewDecoder().Reader(bytes.NewReader(data)), limit+int64(len(utf8BOM))+1))
	if err != nil {
		return nil, "", rcerr.Wrap(rcerr.CodeFetchFailed, "decode charset "+name, err)
	}
	decoded = bytes.TrimPrefix(decoded, []byte(utf8BOM))
	if int64(len(decoded)) > limit {
		return nil, "", rcerr.New(rcerr.CodeBodyTooLarge, fmt.Sprintf("decoded text exceeds %d bytes", limit))
	}
	return decoded, name, nil
}

// bodyCharge holds the resident-body reservation of one response. It grows the reservation by bodyGrowStep each time
// the decoded bytes read pass the reserved size, so the budget covers the read buffer as it fills. The reservation never
// grows past limit: the byte that reveals an oversized body needs no reservation, because the read fails with
// BODY_TOO_LARGE. A charge belongs to the goroutine that reads the body.
type bodyCharge struct {
	ctx      context.Context
	res      BodyReservation
	src      io.Reader
	reserved int64
	limit    int64
	read     int64
	// err is the failure of the first growth that was refused. It is set before Read returns that failure.
	err error
}

// wrap returns the charge as an io.Reader over src.
func (c *bodyCharge) wrap(src io.Reader) io.Reader {
	c.src = src
	return c
}

// Read reads from the wrapped body and grows the reservation when the bytes read pass it.
func (c *bodyCharge) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	n, err := c.src.Read(p)
	c.read += int64(n)
	for c.read > c.reserved && c.reserved < c.limit {
		step := min(bodyGrowStep, c.limit-c.reserved)
		if growErr := c.res.Grow(c.ctx, step); growErr != nil {
			c.err = budgetFailure(c.ctx, growErr)
			return 0, c.err
		}
		c.reserved += step
	}
	return n, err
}

// release gives the reservation back. It is safe on a nil charge, which holds nothing.
func (c *bodyCharge) release() {
	if c != nil && c.res != nil {
		c.res.Release()
	}
}

// containsNonASCII reports whether data holds a byte outside the ASCII range.
func containsNonASCII(data []byte) bool {
	for _, b := range data {
		if b >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

// isTextual reports whether a media type carries text that must be decoded to UTF-8.
func isTextual(mediaType string) bool {
	return strings.HasPrefix(mediaType, "text/") ||
		mediaType == "application/xhtml+xml" ||
		mediaType == "application/xml" ||
		strings.HasSuffix(mediaType, "+xml")
}
