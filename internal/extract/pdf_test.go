package extract

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildTestPDF returns a one-page PDF whose content stream shows text in Helvetica.
//
// The object offsets in the cross-reference table are computed, so the file is valid for real parsers.
func buildTestPDF(t *testing.T, text string) []byte {
	t.Helper()
	content := fmt.Sprintf("BT /F1 24 Tf 72 72 Td (%s) Tj ET", text)
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 144] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return buf.Bytes()
}

// forcePDFToText replaces the pdftotext lookup for the duration of the test. found false forces the pure-Go path.
//
// It mutates a package variable, so tests that call it must not run in parallel.
func forcePDFToText(t *testing.T, found bool) {
	t.Helper()
	original := lookPathPDFToText
	t.Cleanup(func() { lookPathPDFToText = original })
	lookPathPDFToText = func(name string) (string, error) {
		if found {
			return original(name)
		}
		return "", exec.ErrNotFound
	}
}

func TestExtractPDFPureGo(t *testing.T) {
	forcePDFToText(t, false)
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: buildTestPDF(t, "Hello PDF")}, Options{})

	if !strings.Contains(res.Markdown, "Hello") || !strings.Contains(res.Markdown, "PDF") {
		t.Fatalf("Markdown = %q, want the page text", res.Markdown)
	}
	if res.Metadata.PageCount != 1 {
		t.Errorf("PageCount = %d, want 1", res.Metadata.PageCount)
	}
	if res.Metadata.Warning != "" {
		t.Errorf("Warning = %q, want none", res.Metadata.Warning)
	}
}

func TestExtractPDFPdftotext(t *testing.T) {
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("pdftotext not installed")
	}
	forcePDFToText(t, true)
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: buildTestPDF(t, "Hello PDF")}, Options{MaxPDFPages: 1})

	if !strings.Contains(res.Markdown, "Hello PDF") {
		t.Fatalf("Markdown = %q, want the page text", res.Markdown)
	}
	if res.Metadata.Warning != "" {
		t.Errorf("Warning = %q, want none", res.Metadata.Warning)
	}
}

func TestExtractPDFNoExtractableText(t *testing.T) {
	forcePDFToText(t, false)
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: buildTestPDF(t, "")}, Options{})

	if strings.TrimSpace(res.Markdown) != "" {
		t.Fatalf("Markdown = %q, want blank", res.Markdown)
	}
	if res.Metadata.Warning != pdfNoTextWarning {
		t.Errorf("Warning = %q, want %q", res.Metadata.Warning, pdfNoTextWarning)
	}
}

func TestExtractPDFInvalidBytesWarns(t *testing.T) {
	forcePDFToText(t, false)
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: []byte("%PDF-1.4 truncated")}, Options{})

	if res.Metadata.Warning == "" {
		t.Fatal("Warning is empty for a broken PDF, want a warning rather than an error")
	}
}

func TestExtractPDFPdftotextErrorWarns(t *testing.T) {
	forcePDFToText(t, true)
	original := lookPathPDFToText
	lookPathPDFToText = func(string) (string, error) { return "/nonexistent/pdftotext", nil }
	t.Cleanup(func() { lookPathPDFToText = original })

	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: buildTestPDF(t, "Hello")}, Options{})
	if !strings.HasPrefix(res.Metadata.Warning, "pdftotext failed:") {
		t.Fatalf("Warning = %q, want a pdftotext failure warning", res.Metadata.Warning)
	}
}

func TestExtractPDFCanceledContext(t *testing.T) {
	forcePDFToText(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := extractPDFGo(ctx, buildTestPDF(t, "Hello"), 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("extractPDFGo error = %v, want context.Canceled", err)
	}
}

// usePDFToTextScript points the pdftotext lookup at a shell script written to the test directory. It mutates a
// package variable, so callers must not run in parallel.
func usePDFToTextScript(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script stand-in for pdftotext needs a POSIX shell")
	}
	bin := filepath.Join(t.TempDir(), "pdftotext")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil { //nolint:gosec // test stand-in executable.
		t.Fatalf("write stand-in: %v", err)
	}
	original := lookPathPDFToText
	t.Cleanup(func() { lookPathPDFToText = original })
	lookPathPDFToText = func(string) (string, error) { return bin, nil }
}

func TestExtractPDFToTextOutputCapStopsProcess(t *testing.T) {
	usePDFToTextScript(t, `while :; do printf 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n'; done`)
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: buildTestPDF(t, "Hello")}, Options{})

	if !strings.Contains(res.Metadata.Warning, "exceeds the size limit") {
		t.Fatalf("Warning = %q, want an output-size warning", res.Metadata.Warning)
	}
	if len(res.Markdown) != 0 {
		t.Fatalf("Markdown has %d bytes, want none after an overflow", len(res.Markdown))
	}
}

func TestExtractPDFToTextStderrWarningIsCapped(t *testing.T) {
	usePDFToTextScript(t, `head -c 10000 /dev/zero | tr '\0' 'e' >&2; exit 1`)
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: buildTestPDF(t, "Hello")}, Options{})

	if !strings.HasPrefix(res.Metadata.Warning, "pdftotext failed:") {
		t.Fatalf("Warning = %q, want a pdftotext failure warning", res.Metadata.Warning)
	}
	if len(res.Metadata.Warning) > pdfStderrWarningBytes+200 {
		t.Fatalf("Warning is %d bytes, want stderr capped at %d", len(res.Metadata.Warning), pdfStderrWarningBytes)
	}
}

func TestExtractPDFCanceledContextIsError(t *testing.T) {
	usePDFToTextScript(t, `cat >/dev/null; printf 'text'`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Extract(ctx, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: buildTestPDF(t, "Hello")}, Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Extract error = %v, want context.Canceled", err)
	}
}

func TestExtractPDFGoRefusesOversizedBody(t *testing.T) {
	forcePDFToText(t, false)
	body := make([]byte, pdfGoMaxBodyBytes+1)
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: body}, Options{})

	if !strings.HasPrefix(res.Metadata.Warning, "pure-Go PDF extraction failed:") || !strings.Contains(res.Metadata.Warning, "limit") {
		t.Fatalf("Warning = %q, want an oversized-body warning", res.Metadata.Warning)
	}
}

// FuzzExtractPDFGo feeds arbitrary bytes to the pure-Go PDF reader that is used when pdftotext is missing. The
// reader is third-party code that panics on some inputs: extractPDFGo must turn every panic into an error and return
// within its timeout.
func FuzzExtractPDFGo(f *testing.F) {
	f.Add([]byte("%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Count 1/Kids[3 0 R]>>endobj\n" +
		"3 0 obj<</Type/Page/Parent 2 0 R>>endobj\ntrailer<</Root 1 0 R>>\n%%EOF"))
	f.Add([]byte("%PDF-1.7\n"))
	f.Add([]byte("not a pdf"))
	f.Fuzz(func(t *testing.T, body []byte) {
		start := time.Now()
		_, _, _ = extractPDFGo(context.Background(), body, 3)
		if elapsed := time.Since(start); elapsed > pdfTextTimeout+2*time.Second {
			t.Fatalf("extractPDFGo took %v, want at most the %v timeout", elapsed, pdfTextTimeout)
		}
	})
}
