package extract

import (
	"encoding/json"
	"strings"
)

// extractFenced wraps the verbatim body in a fenced code block tagged lang and keeps the body verbatim in RawHTML.
func extractFenced(doc Document, lang string) *Result {
	body := string(doc.Body)
	fence := fenceFor(body)
	var md strings.Builder
	md.WriteString(fence + lang + "\n")
	md.WriteString(body)
	if !strings.HasSuffix(body, "\n") {
		md.WriteByte('\n')
	}
	md.WriteString(fence + "\n")
	return &Result{Markdown: md.String(), RawHTML: body}
}

// fenceFor returns a backtick fence of at least three backticks that is longer than every run of backticks
// at the start of a line of body, so the body cannot close the fence.
func fenceFor(body string) string {
	longest := 0
	for line := range strings.SplitSeq(body, "\n") {
		run := len(line) - len(strings.TrimLeft(line, "`"))
		longest = max(longest, run)
	}
	return strings.Repeat("`", max(3, longest+1))
}

// extractJSON wraps the verbatim JSON body in a json fenced block and warns when the body is not valid JSON.
func extractJSON(doc Document) *Result {
	res := extractFenced(doc, "json")
	if !json.Valid(doc.Body) {
		res.Metadata.Warning = "invalid JSON"
	}
	return res
}

// extractPlain passes a text body through verbatim as Markdown and as RawHTML.
func extractPlain(doc Document) *Result {
	body := string(doc.Body)
	return &Result{Markdown: body, RawHTML: body}
}
