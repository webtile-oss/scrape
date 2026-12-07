package scheduler

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
)

// keySeparator joins the fields of a KeyParts key. Every string field is rendered with strconv.Quote, which
// escapes control bytes, so this byte never appears inside a field.
const keySeparator = "\x1f"

// KeyParts holds every request field that changes a scrape result. Its Key is the coalescing key: requests
// whose KeyParts differ in any field never share an in-flight execution.
type KeyParts struct {
	URL, Render                                                 string
	OnlyMain, RemoveBase64, SkipTLS, Mobile, ScreenshotFullPage bool
	WaitFor, MaxChars, MaxPDFPages, TimeoutMs                   int
	Formats, IncludeTags, ExcludeTags                           []string
	Headers                                                     map[string]string
}

// Key returns a deterministic string that differs whenever any field differs. Formats, IncludeTags and
// ExcludeTags compare as sorted, de-duplicated sets, so their order and repeats do not matter. Headers are sorted by lowercase name and
// hashed with SHA-256, so header values never appear in the key. The receiver is not modified.
func (k KeyParts) Key() string {
	fields := []string{
		strconv.Quote(k.URL),
		strconv.Quote(k.Render),
		boolField(k.OnlyMain),
		boolField(k.RemoveBase64),
		boolField(k.SkipTLS),
		boolField(k.Mobile),
		boolField(k.ScreenshotFullPage),
		strconv.Itoa(k.WaitFor),
		strconv.Itoa(k.MaxChars),
		strconv.Itoa(k.MaxPDFPages),
		strconv.Itoa(k.TimeoutMs),
		listField(k.Formats),
		listField(k.IncludeTags),
		listField(k.ExcludeTags),
		headersDigest(k.Headers),
	}
	return strings.Join(fields, keySeparator)
}

// boolField renders b as "1" or "0".
func boolField(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// listField renders items as a bracketed, quoted list of the sorted, de-duplicated items. Sorting copies the
// items, so the input is not modified.
func listField(items []string) string {
	sorted := slices.Compact(slices.Sorted(slices.Values(items)))
	quoted := make([]string, len(sorted))
	for i, item := range sorted {
		quoted[i] = strconv.Quote(item)
	}
	return "[" + strings.Join(quoted, ",") + "]"
}

// headerPair is one custom request header as it contributes to the headers digest.
type headerPair struct {
	name  string
	value string
}

// headersDigest returns the hex SHA-256 of the headers sorted by lowercase name, then value.
func headersDigest(headers map[string]string) string {
	pairs := make([]headerPair, 0, len(headers))
	for name, value := range headers {
		pairs = append(pairs, headerPair{name: strings.ToLower(name), value: value})
	}
	slices.SortFunc(pairs, func(a, b headerPair) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.value, b.value))
	})
	encoded := make([]string, len(pairs))
	for i, p := range pairs {
		encoded[i] = strconv.Quote(p.name) + ":" + strconv.Quote(p.value)
	}
	sum := sha256.Sum256([]byte(strings.Join(encoded, ",")))
	return hex.EncodeToString(sum[:])
}
