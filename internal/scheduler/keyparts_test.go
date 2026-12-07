package scheduler

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// baseKeyParts returns a fully populated KeyParts that tests copy and mutate.
func baseKeyParts() KeyParts {
	return KeyParts{
		URL:                "https://example.com/page",
		Render:             "http",
		OnlyMain:           true,
		RemoveBase64:       true,
		SkipTLS:            false,
		Mobile:             false,
		ScreenshotFullPage: false,
		WaitFor:            1500,
		MaxChars:           20000,
		MaxPDFPages:        10,
		TimeoutMs:          30000,
		Formats:            []string{"markdown", "links"},
		IncludeTags:        []string{"article", "main"},
		ExcludeTags:        []string{"nav", "footer"},
		Headers:            map[string]string{"Authorization": "Bearer trace-secret-xyz", "X-Trace": "req-7"},
	}
}

func TestKeyPartsDifferInAnySingleField(t *testing.T) {
	t.Parallel()
	base := baseKeyParts()
	baseKey := base.Key()

	mutations := []struct {
		name   string
		mutate func(k *KeyParts)
	}{
		{name: "url", mutate: func(k *KeyParts) { k.URL = "https://example.com/other" }},
		{name: "render", mutate: func(k *KeyParts) { k.Render = "browser" }},
		{name: "onlyMain", mutate: func(k *KeyParts) { k.OnlyMain = false }},
		{name: "removeBase64", mutate: func(k *KeyParts) { k.RemoveBase64 = false }},
		{name: "skipTLS", mutate: func(k *KeyParts) { k.SkipTLS = true }},
		{name: "mobile", mutate: func(k *KeyParts) { k.Mobile = true }},
		{name: "screenshotFullPage", mutate: func(k *KeyParts) { k.ScreenshotFullPage = true }},
		{name: "timeoutMs", mutate: func(k *KeyParts) { k.TimeoutMs = 30001 }},
		{name: "waitFor", mutate: func(k *KeyParts) { k.WaitFor = 1501 }},
		{name: "maxChars", mutate: func(k *KeyParts) { k.MaxChars = 20001 }},
		{name: "maxPDFPages", mutate: func(k *KeyParts) { k.MaxPDFPages = 11 }},
		{name: "format added", mutate: func(k *KeyParts) { k.Formats = append(slices.Clone(k.Formats), "html") }},
		{name: "format replaced", mutate: func(k *KeyParts) { k.Formats = []string{"markdown", "text"} }},
		{name: "include added", mutate: func(k *KeyParts) { k.IncludeTags = append(slices.Clone(k.IncludeTags), "aside") }},
		{name: "exclude removed", mutate: func(k *KeyParts) { k.ExcludeTags = []string{"nav"} }},
		{name: "header value", mutate: func(k *KeyParts) { k.Headers = map[string]string{"Authorization": "Bearer other", "X-Trace": "req-7"} }},
		{name: "header name", mutate: func(k *KeyParts) { k.Headers = map[string]string{"Cookie": "a=b", "X-Trace": "req-7"} }},
		{name: "header added", mutate: func(k *KeyParts) {
			k.Headers = maps.Clone(k.Headers)
			k.Headers["Accept"] = "text/html"
		}},
		{name: "headers removed", mutate: func(k *KeyParts) { k.Headers = nil }},
	}
	for _, tt := range mutations {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			k := baseKeyParts()
			tt.mutate(&k)
			if k.Key() == baseKey {
				t.Fatalf("Key unchanged after changing %s", tt.name)
			}
		})
	}
}

func TestKeyPartsEqualInputsGiveEqualKeys(t *testing.T) {
	t.Parallel()
	a := baseKeyParts()

	b := baseKeyParts()
	b.Formats = []string{"links", "markdown"}
	b.IncludeTags = []string{"main", "article"}
	b.ExcludeTags = []string{"footer", "nav"}
	b.Headers = map[string]string{"X-Trace": "req-7", "Authorization": "Bearer trace-secret-xyz"}

	d := baseKeyParts()
	d.Formats = []string{"links", "markdown", "markdown"}
	d.IncludeTags = []string{"article", "main", "article"}
	d.ExcludeTags = []string{"footer", "nav", "nav", "footer"}

	c := baseKeyParts()
	c.Headers = map[string]string{"x-trace": "req-7", "authorization": "Bearer trace-secret-xyz"}

	if a.Key() != b.Key() {
		t.Fatalf("reordered slices or map changed Key:\n%s\n%s", a.Key(), b.Key())
	}
	if a.Key() != d.Key() {
		t.Fatalf("repeated list items changed Key:\n%s\n%s", a.Key(), d.Key())
	}
	if a.Key() != c.Key() {
		t.Fatalf("header name case changed Key:\n%s\n%s", a.Key(), c.Key())
	}
}

func TestKeyPartsDoesNotMutateInput(t *testing.T) {
	t.Parallel()
	k := baseKeyParts()
	k.Formats = []string{"web", "markdown", "html"}
	k.IncludeTags = []string{"z", "a"}
	k.ExcludeTags = []string{"y", "b"}
	formats := slices.Clone(k.Formats)
	include := slices.Clone(k.IncludeTags)
	exclude := slices.Clone(k.ExcludeTags)
	headers := maps.Clone(k.Headers)

	_ = k.Key()

	if !slices.Equal(k.Formats, formats) || !slices.Equal(k.IncludeTags, include) || !slices.Equal(k.ExcludeTags, exclude) {
		t.Fatalf("slices mutated: formats=%v include=%v exclude=%v", k.Formats, k.IncludeTags, k.ExcludeTags)
	}
	if !maps.Equal(k.Headers, headers) {
		t.Fatalf("headers mutated: %v", k.Headers)
	}
}

func TestKeyPartsHeaderValuesNeverAppear(t *testing.T) {
	t.Parallel()
	k := baseKeyParts()
	key := k.Key()
	for _, secret := range []string{"trace-secret-xyz", "req-7", "Bearer"} {
		if strings.Contains(key, secret) {
			t.Fatalf("Key %q embeds header value fragment %q", key, secret)
		}
	}
}

func TestKeyPartsSeparatorBytesDoNotCollide(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		a, b KeyParts
	}{
		{
			name: "separator byte inside URL",
			a:    KeyParts{URL: "a\x1fb", Render: "c"},
			b:    KeyParts{URL: "a", Render: "b\x1fc"},
		},
		{
			name: "list delimiter inside one format",
			a:    KeyParts{Formats: []string{"a,b"}},
			b:    KeyParts{Formats: []string{"a", "b"}},
		},
		{
			name: "header delimiters inside one value",
			a:    KeyParts{Headers: map[string]string{"a": "x,b:y"}},
			b:    KeyParts{Headers: map[string]string{"a": "x", "b": "y"}},
		},
		{
			name: "separator byte inside render",
			a:    KeyParts{Render: "a\x1f1"},
			b:    KeyParts{Render: "a", WaitFor: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.a.Key() == tt.b.Key() {
				t.Fatalf("keys collide:\n%q\n%q", tt.a.Key(), tt.b.Key())
			}
		})
	}
}
