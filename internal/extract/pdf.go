package extract

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/ledongthuc/pdf"
)

// pdfTextTimeout bounds one pdftotext run and one pure-Go parse.
const pdfTextTimeout = 20 * time.Second

// pdfWaitDelay bounds how long Wait blocks on output pipes after pdftotext exits or is killed.
const pdfWaitDelay = 2 * time.Second

// pdfMaxTextBytes caps the text pdftotext may write. Output beyond it stops the process and is a warning.
const pdfMaxTextBytes = 4 << 20

// pdfStderrWarningBytes caps the pdftotext stderr copied into the warning. Bytes beyond it are discarded.
const pdfStderrWarningBytes = 512

// pdfGoMaxBodyBytes is the largest PDF the pure-Go reader parses. It cannot bound the memory a compressed
// stream expands to, so the input size is the only limit it has.
const pdfGoMaxBodyBytes = 8 << 20

// pdfGoMaxConcurrent caps concurrent pure-Go PDF parses so a storm of slow or hostile PDFs cannot stack unbounded
// parser goroutines.
const pdfGoMaxConcurrent = 2

// pdfNoTextWarning is the warning set when the PDF yields no non-whitespace text.
const pdfNoTextWarning = "no extractable text (possibly a scanned PDF)"

// errPDFOutputTooLarge is returned by a cappedBuffer that stops its process.
var errPDFOutputTooLarge = errors.New("pdftotext output exceeds the size limit")

// errPDFGoOutputTooLarge is returned by parsePDFGo when extracted text exceeds the output byte cap.
var errPDFGoOutputTooLarge = errors.New("pure-Go PDF text output exceeds the size limit")

// pdfGoSem bounds concurrent pure-Go PDF parses across the process.
var pdfGoSem = make(chan struct{}, pdfGoMaxConcurrent)

// lookPathPDFToText locates the pdftotext binary. Tests replace it to force the pure-Go path.
var lookPathPDFToText = func(name string) (string, error) {
	return exec.LookPath(name)
}

// extractPDF extracts the text of the first opts.MaxPDFPages pages.
//
// It prefers the host pdftotext binary and falls back to the pure-Go reader when pdftotext is absent.
// A canceled ctx is returned as an error; other failures become warnings.
func extractPDF(ctx context.Context, doc Document, opts Options) (*Result, error) {
	maxPages := opts.MaxPDFPages
	if maxPages == 0 {
		maxPages = defaultMaxPDFPages
	}

	res := &Result{}
	var text string
	if bin, err := lookPathPDFToText("pdftotext"); err == nil {
		text, err = runPDFToText(ctx, bin, doc.Body, maxPages)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("extract pdf: %w", ctxErr)
			}
			res.Metadata.Warning = "pdftotext failed: " + err.Error()
		}
	} else {
		var err error
		text, res.Metadata.PageCount, err = extractPDFGo(ctx, doc.Body, maxPages)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("extract pdf: %w", ctxErr)
			}
			res.Metadata.Warning = "pure-Go PDF extraction failed: " + err.Error()
		}
	}

	res.Markdown = text
	if strings.TrimSpace(text) == "" && res.Metadata.Warning == "" {
		res.Metadata.Warning = pdfNoTextWarning
	}
	return res, nil
}

// runPDFToText runs pdftotext over the first maxPages pages of body, feeding body on stdin.
//
// The process is bounded by pdfTextTimeout, pdfMaxTextBytes of output, and the memory limit applied by
// pdfToTextCommand. A timeout or an output overflow is reported as an error that names the cause, and a
// canceled ctx is reported as an error that wraps ctx.Err().
func runPDFToText(ctx context.Context, bin string, body []byte, maxPages int) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, pdfTextTimeout)
	defer cancel()

	cmd := pdfToTextCommand(runCtx, bin, "-f", "1", "-l", strconv.Itoa(maxPages), "-enc", "UTF-8", "-", "-")
	cmd.Stdin = bytes.NewReader(body)
	stdout := &cappedBuffer{max: pdfMaxTextBytes, onExceed: cancel}
	stderr := &cappedBuffer{max: pdfStderrWarningBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = pdfWaitDelay
	err := runPDFCommand(cmd)

	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("pdftotext canceled: %w", ctx.Err())
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return "", fmt.Errorf("pdftotext timed out after %s", pdfTextTimeout)
	case stdout.exceeded:
		return "", fmt.Errorf("%w of %d bytes", errPDFOutputTooLarge, pdfMaxTextBytes)
	case err != nil:
		return "", fmt.Errorf("run %s: %w: %s", bin, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// cappedBuffer keeps at most max bytes written to it.
//
// With onExceed set, the first write past max calls onExceed and fails, so the writer can stop its process.
// Without onExceed, bytes past max are discarded and the write succeeds.
type cappedBuffer struct {
	buf      bytes.Buffer
	max      int
	exceeded bool
	onExceed func()
}

// Write stores p up to the cap and reports an overflow as described on cappedBuffer.
func (b *cappedBuffer) Write(p []byte) (int, error) {
	room := b.max - b.buf.Len()
	if len(p) <= room {
		b.buf.Write(p)
		return len(p), nil
	}
	b.buf.Write(p[:room])
	b.exceeded = true
	if b.onExceed != nil {
		b.onExceed()
		return room, errPDFOutputTooLarge
	}
	return len(p), nil
}

// String returns the kept bytes.
func (b *cappedBuffer) String() string {
	return b.buf.String()
}

// extractPDFGo extracts text with github.com/ledongthuc/pdf from the first maxPages pages.
//
// Bodies larger than pdfGoMaxBodyBytes are refused, accumulated output is capped at pdfMaxTextBytes, and at most
// pdfGoMaxConcurrent parses run concurrently across the process. The parse runs in its own goroutine, so the call
// returns when ctx is done or pdfTextTimeout elapses; the semaphore slot is released only when that goroutine exits.
//
// It returns the document page count when the PDF opens, and the text extracted so far with an error when a
// page fails.
func extractPDFGo(ctx context.Context, body []byte, maxPages int) (string, int, error) {
	if len(body) > pdfGoMaxBodyBytes {
		return "", 0, fmt.Errorf("%d bytes exceed the %d-byte limit for the pure-Go reader", len(body), pdfGoMaxBodyBytes)
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, pdfTextTimeout)
	defer cancel()

	select {
	case pdfGoSem <- struct{}{}:
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}

	type parsed struct {
		text      string
		pageCount int
		err       error
	}
	done := make(chan parsed, 1)
	go func() {
		var r parsed
		defer func() {
			<-pdfGoSem
			done <- r
		}()
		r.text, r.pageCount, r.err = parsePDFGo(ctx, body, maxPages, pdfMaxTextBytes)
	}()
	select {
	case r := <-done:
		return r.text, r.pageCount, r.err
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}
}

// parsePDFGo reads the first maxPages pages of body, checking ctx before each page and capping accumulated output at
// maxBytes. A panic inside the parser is converted to an error.
func parsePDFGo(ctx context.Context, body []byte, maxPages, maxBytes int) (text string, pageCount int, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic while parsing pdf: %v", r)
		}
	}()

	reader, err := pdf.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return "", 0, err
	}
	pageCount = reader.NumPage()

	var b strings.Builder
	for i := 1; i <= min(pageCount, maxPages); i++ {
		if err := ctx.Err(); err != nil {
			return b.String(), pageCount, err
		}
		pageText, err := reader.Page(i).GetPlainText(nil)
		if err != nil {
			return b.String(), pageCount, fmt.Errorf("page %d: %w", i, err)
		}
		if len(pageText) > maxBytes-b.Len() {
			return "", pageCount, fmt.Errorf("%w of %d bytes", errPDFGoOutputTooLarge, maxBytes)
		}
		b.WriteString(pageText)
	}
	return b.String(), pageCount, nil
}
