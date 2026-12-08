package extract

import (
	"io"
	"net/url"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// ytWatchPage returns a hand-written watch page with invented data: footer links in the visible HTML and the video in
// the player response of an inline script, as YouTube serves it. player is the JSON object after the marker.
func ytWatchPage(player string) string {
	return `<!DOCTYPE html><html><head><title>A gopher builds a pond - YouTube</title>` +
		`<meta name="description" content="Short summary"></head><body><script>var ytInitialPlayerResponse = ` + player +
		`;var meta = document.createElement('meta');</script><div id="footer"><a href="https://www.youtube.com/about/">About</a>` +
		`<a href="https://www.youtube.com/t/terms">Terms</a></div><script>var ytInitialData = {"x":1};</script></body></html>`
}

// ytPlayer is a player response for video abc123XYZ_-.
const ytPlayer = `{"responseContext":{"a":[1,2,{"b":"}"}]},"videoDetails":{"videoId":"abc123XYZ_-","title":"A gopher builds a pond",` +
	`"lengthSeconds":"3725","channelId":"UC1","shortDescription":"Step one: dig.\n\nStep two: fill.\nStep three: wait.",` +
	`"viewCount":"1234567","author":"Pond Club","isLiveContent":false},"microformat":{"playerMicroformatRenderer":` +
	`{"publishDate":"2026-03-04T05:06:07-07:00","category":"Education","ownerProfileUrl":"http://www.youtube.com/@pondclub"}}}`

const ytWatchMarkdown = "# A gopher builds a pond\n\n" +
	"[Pond Club](http://www.youtube.com/@pondclub) · 2026-03-04 · 1:02:05 · 1,234,567 views · Education\n\n" +
	"Video: [https://www.youtube.com/watch?v=abc123XYZ\\_-](https://www.youtube.com/watch?v=abc123XYZ_-)\n\n" +
	"## Description\n\n" +
	"Step one: dig.\n\n" +
	"Step two: fill.  \nStep three: wait."

func TestYouTubeWatch(t *testing.T) {
	t.Parallel()

	res := extractFixture(t, "https://www.youtube.com/watch?v=abc123XYZ_-&t=10s", ytWatchPage(ytPlayer), Options{OnlyMainContent: true})
	if res.Markdown != ytWatchMarkdown {
		t.Fatalf("Markdown =\n%s\n\nwant\n%s", res.Markdown, ytWatchMarkdown)
	}
	if strings.Contains(res.Markdown, "Terms") {
		t.Fatal("Markdown contains the footer, want only the video")
	}
	for _, wantLink := range []string{
		"http://www.youtube.com/@pondclub",
		"https://www.youtube.com/watch?v=abc123XYZ_-",
	} {
		if !slices.Contains(res.Links, wantLink) {
			t.Errorf("Links = %v, want %q merged from site article", res.Links, wantLink)
		}
	}
}

func TestYouTubeWatchVariants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		url     string
		page    string
		want    []string
		notWant []string
	}{
		{name: "shorts address", url: "https://m.youtube.com/shorts/abc123XYZ_-", page: ytWatchPage(ytPlayer), want: []string{"# A gopher builds a pond"}},
		{name: "live address", url: "https://www.youtube.com/live/abc123XYZ_-?feature=share", page: ytWatchPage(ytPlayer), want: []string{"# A gopher builds a pond"}},
		{name: "embed address", url: "https://www.youtube.com/embed/abc123XYZ_-", page: ytWatchPage(ytPlayer), want: []string{"# A gopher builds a pond"}},
		{
			name: "compact assignment without spaces", url: "https://www.youtube.com/watch?v=abc123XYZ_-",
			page: `<!DOCTYPE html><html><body><script>var ytInitialPlayerResponse=` + ytPlayer + `;</script></body></html>`,
			want: []string{"# A gopher builds a pond"},
		},
		{
			name: "window bracketed double-quoted assignment", url: "https://www.youtube.com/watch?v=abc123XYZ_-",
			page: `<!DOCTYPE html><html><body><script>window["ytInitialPlayerResponse"] = ` + ytPlayer + `;</script></body></html>`,
			want: []string{"# A gopher builds a pond"},
		},
		{
			name: "window bracketed single-quoted compact assignment", url: "https://www.youtube.com/watch?v=abc123XYZ_-",
			page: `<!DOCTYPE html><html><body><script>window['ytInitialPlayerResponse']=` + ytPlayer + `;</script></body></html>`,
			want: []string{"# A gopher builds a pond"},
		},
		{
			name: "decoy occurrences before real assignment", url: "https://www.youtube.com/watch?v=abc123XYZ_-",
			page: `<!DOCTYPE html><html><body><!-- ytInitialPlayerResponse -->` +
				`<script>var k="ytInitialPlayerResponse"; if (window.ytInitialPlayerResponse == null) {} var ytInitialPlayerResponse = {};</script>` +
				`<script>window["ytInitialPlayerResponse"] = ` + ytPlayer + `;</script></body></html>`,
			want: []string{"# A gopher builds a pond"},
		},
		{
			name: "singular view count", url: "https://www.youtube.com/watch?v=abc123XYZ_-",
			page: ytWatchPage(strings.Replace(ytPlayer, `"viewCount":"1234567"`, `"viewCount":"1"`, 1)),
			want: []string{"1 view · Education"}, notWant: []string{"1 views"},
		},
		{
			name: "live stream has no duration", url: "https://www.youtube.com/watch?v=abc123XYZ_-",
			page: ytWatchPage(strings.Replace(ytPlayer, `"isLiveContent":false`, `"isLiveContent":true`, 1)),
			want: []string{"Pond Club](http://www.youtube.com/@pondclub) · 2026-03-04 · 1,234,567 views"}, notWant: []string{"1:02:05"},
		},
		{
			name: "script profile link is not linked", url: "https://www.youtube.com/watch?v=abc123XYZ_-",
			page: ytWatchPage(strings.Replace(ytPlayer, "http://www.youtube.com/@pondclub", "javascript:alert(1)", 1)),
			want: []string{"\n\nPond Club · 2026-03-04"}, notWant: []string{"javascript:"},
		},
		{
			name: "html in the title stays text", url: "https://www.youtube.com/watch?v=abc123XYZ_-",
			page: ytWatchPage(strings.Replace(ytPlayer, `"title":"A gopher builds a pond"`, `"title":"<img src=x onerror=alert(1)>"`, 1)),
			want: []string{`# &lt;img src=x onerror=alert(1)&gt;`}, notWant: []string{"<img"},
		},
		{
			name: "another video's response is ignored", url: "https://www.youtube.com/watch?v=zzzzzzzzzzz",
			page: ytWatchPage(ytPlayer), notWant: []string{"# A gopher builds a pond"},
		},
		{name: "malformed response is ignored", url: "https://www.youtube.com/watch?v=abc123XYZ_-", page: ytWatchPage(`{"videoDetails":`), notWant: []string{"Description"}},
		{name: "missing response is ignored", url: "https://www.youtube.com/watch?v=abc123XYZ_-", page: ytWatchPage("null"), notWant: []string{"Description"}},
		{name: "other host", url: "https://notyoutube.com/watch?v=abc123XYZ_-", page: ytWatchPage(ytPlayer), notWant: []string{"Description"}},
		{name: "channel page", url: "https://www.youtube.com/@pondclub", page: ytWatchPage(ytPlayer), notWant: []string{"Description"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := extractFixture(t, tt.url, tt.page, Options{OnlyMainContent: true})
			for _, w := range tt.want {
				if !strings.Contains(res.Markdown, w) {
					t.Errorf("Markdown lacks %q; Markdown:\n%s", w, res.Markdown)
				}
			}
			for _, w := range tt.notWant {
				if strings.Contains(res.Markdown, w) {
					t.Errorf("Markdown contains %q; Markdown:\n%s", w, res.Markdown)
				}
			}
		})
	}
}

func TestYouTubeHelpers(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		secs int
		want string
	}{{5, "0:05"}, {65, "1:05"}, {3600, "1:00:00"}, {3725, "1:02:05"}} {
		if got := formatDuration(tt.secs); got != tt.want {
			t.Errorf("formatDuration(%d) = %q, want %q", tt.secs, got, tt.want)
		}
	}
	for _, tt := range []struct {
		n    uint64
		want string
	}{{0, "0"}, {999, "999"}, {1000, "1,000"}, {1234567, "1,234,567"}, {18446744073709551615, "18,446,744,073,709,551,615"}} {
		if got := groupDigits(tt.n); got != tt.want {
			t.Errorf("groupDigits(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

func TestYouTubeUnplayableStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		player      string
		wantMD      []string
		wantWarning string
	}{
		{
			name:        "age-gated with reason",
			player:      `{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm your age"}}`,
			wantMD:      []string{"# Video unavailable", "LOGIN\\_REQUIRED: Sign in to confirm your age", "https://www.youtube.com/watch?v=abc123XYZ_-"},
			wantWarning: "YouTube video unavailable (LOGIN_REQUIRED): Sign in to confirm your age",
		},
		{
			name:        "removed without reason",
			player:      `{"playabilityStatus":{"status":"ERROR"}}`,
			wantMD:      []string{"# Video unavailable", "ERROR", "https://www.youtube.com/watch?v=abc123XYZ_-"},
			wantWarning: "YouTube video unavailable (ERROR)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := extractFixture(t, "https://www.youtube.com/watch?v=abc123XYZ_-", ytWatchPage(tt.player), Options{OnlyMainContent: true})
			for _, w := range tt.wantMD {
				if !strings.Contains(res.Markdown, w) {
					t.Errorf("Markdown lacks %q:\n%s", w, res.Markdown)
				}
			}
			for _, footer := range []string{"About", "Terms"} {
				if strings.Contains(res.Markdown, footer) {
					t.Errorf("Markdown fell back to footer %q:\n%s", footer, res.Markdown)
				}
			}
			if res.Metadata.Warning != tt.wantWarning {
				t.Errorf("Warning = %q, want %q", res.Metadata.Warning, tt.wantWarning)
			}
			if !slices.Contains(res.Links, "https://www.youtube.com/watch?v=abc123XYZ_-") {
				t.Errorf("Links = %v, want canonical video link", res.Links)
			}
		})
	}
}

func TestYouTubeEmptyBylineSkipped(t *testing.T) {
	t.Parallel()
	player := `{"videoDetails":{"videoId":"abc123XYZ_-","title":"Minimal Title"}}`
	res := extractFixture(t, "https://www.youtube.com/watch?v=abc123XYZ_-", ytWatchPage(player), Options{OnlyMainContent: true})
	if strings.Contains(res.HTML, "<p></p>") {
		t.Fatalf("HTML contains empty byline <p></p>: %s", res.HTML)
	}
	if !strings.Contains(res.Markdown, "# Minimal Title") {
		t.Fatalf("Markdown missing title:\n%s", res.Markdown)
	}
}

func TestYouTubeRespectsExcludeTags(t *testing.T) {
	t.Parallel()
	page := `<!DOCTYPE html><html><body><script>var ytInitialPlayerResponse = ` + ytPlayer + `;</script>` +
		`<main><p>Static page body kept when excludeTags skips site article.</p></main>` +
		`<div id="footer"><a href="https://www.youtube.com/t/terms">Terms</a></div></body></html>`
	res := extractFixture(t, "https://www.youtube.com/watch?v=abc123XYZ_-", page, Options{
		OnlyMainContent: true,
		ExcludeTags:     []string{"#footer"},
	})
	if strings.Contains(res.Markdown, "Terms") {
		t.Fatalf("Markdown contains excluded #footer:\n%s", res.Markdown)
	}
	if strings.Contains(res.Markdown, "Pond Club") {
		t.Fatalf("youTubeWatch ran despite ExcludeTags:\n%s", res.Markdown)
	}
	if !strings.Contains(res.Markdown, "Static page body kept") {
		t.Fatalf("Markdown missing filtered DOM content:\n%s", res.Markdown)
	}
}

func TestYouTubeJSONDecodeSizeCap(t *testing.T) {
	t.Parallel()
	// Padding pushes videoDetails past ytMaxPlayerJSONBytes so LimitReader aborts JSON decoding cleanly.
	huge := `{"pad":"` + strings.Repeat("x", ytMaxPlayerJSONBytes+1024) + `","videoDetails":{"videoId":"abc123XYZ_-","title":"Too Big"}}`
	article, warning := youTubeWatch([]byte(ytWatchPage(huge)), mustURL(t, "https://www.youtube.com/watch?v=abc123XYZ_-"))
	if article != nil || warning != "" {
		t.Fatalf("youTubeWatch accepted >4 MiB player response: article=%v warning=%q", article != nil, warning)
	}
}

// FuzzYouTubeWatch feeds arbitrary page bodies from a watch address through youTubeWatch. The body and its JSON are
// untrusted: it must not panic, and an article, when built, must render and convert.
func FuzzYouTubeWatch(f *testing.F) {
	f.Add(ytWatchPage(ytPlayer))
	f.Add(ytWatchPage(`{"videoDetails":{"videoId":"abc123XYZ_-","title":"t","lengthSeconds":"-5","viewCount":"x"}}`))
	f.Add(`window["ytInitialPlayerResponse"]={"playabilityStatus":{"status":"ERROR","reason":"Video unavailable"}}`)
	f.Add("ytInitialPlayerResponse = " + strings.Repeat("[", 20000))
	pageURL, err := url.Parse("https://www.youtube.com/watch?v=abc123XYZ_-")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, body string) {
		article, _ := youTubeWatch([]byte(body), pageURL)
		if article == nil {
			return
		}
		if err := html.Render(io.Discard, article); err != nil {
			t.Fatalf("render: %v", err)
		}
		if _, err := newConverter().ConvertNode(article); err != nil {
			t.Fatalf("convert: %v", err)
		}
	})
}
