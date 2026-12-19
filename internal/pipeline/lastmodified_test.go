package pipeline

import (
	"testing"
	"time"
)

func TestHeaderLastModified(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	cases := map[string]string{
		"Mon, 17 Jun 2024 13:50:20 GMT": "2024-06-17T13:50:20Z",
		"Sat, 19 Dec 2026 11:55:00 GMT": "", // within 10 minutes of the fetch: a dynamic page's own clock
		"Sun, 20 Dec 2026 12:00:00 GMT": "", // future
		"Thu, 01 Jan 1970 00:00:00 GMT": "", // epoch placeholder
		"yesterday":                     "",
		"":                              "",
	}
	for in, want := range cases {
		if got := headerLastModified(in, now); got != want {
			t.Errorf("headerLastModified(%q) = %q, want %q", in, got, want)
		}
	}
}
