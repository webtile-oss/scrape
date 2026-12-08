package extract

import (
	"context"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// redditThreadURL is the address the Reddit fixture is extracted from.
const redditThreadURL = "https://www.reddit.com/r/examplesub/comments/abc123/is_the_gopher_a_good_mascot/"

// redditThreadMarkdown is the Markdown of testdata/reddit/thread.html: the post with its byline, the comments with
// their authors, scores and dates in reply order, and the note on the comments the page did not load.
const redditThreadMarkdown = "# Is the gopher a good mascot?\n" +
	"\n" +
	"r/examplesub · u/pond\\_keeper · 128 points · 7 comments · 2026-03-04\n" +
	"\n" +
	"Our club is choosing a mascot and the gopher keeps coming up.\n" +
	"\n" +
	"Is it friendly enough for a pond club poster?\n" +
	"\n" +
	"## Comments\n" +
	"\n" +
	"- **u/lily\\_pad** · 42 points · 2026-03-04\n" +
	"  \n" +
	"  Yes, the gopher is perfect. It is cheerful and easy to draw.\n" +
	"  \n" +
	"  - **u/reed\\_bed** · 1 point · 2026-03-04\n" +
	"    \n" +
	"    Agreed, and children like it.\n" +
	"    \n" +
	"    - **\\[deleted]** · -3 points · 2026-03-05\n" +
	"      \n" +
	"      \\[deleted]\n" +
	"- **u/tadpole\\_9** · 17 points · 2026-03-06\n" +
	"  \n" +
	"  A heron would look more serious.\n" +
	"  \n" +
	"  ```\n" +
	"  mascot := \"heron\"\n" +
	"  ```\n" +
	"\n" +
	"*4 of 7 comments are on this page; Reddit loads the rest on demand.*"

// redditThreadNoteText identifies Markdown that redditThread produced for the fixture.
const redditThreadNoteText = "4 of 7 comments are on this page"

// readRedditFixture returns testdata/reddit/thread.html.
func readRedditFixture(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("testdata/reddit/thread.html")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return string(body)
}

// extractFixture extracts body as an HTML document fetched from rawURL with opts.
func extractFixture(t *testing.T, rawURL, body string, opts Options) *Result {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", rawURL, err)
	}
	res, err := Extract(context.Background(), Document{URL: u, ContentType: "text/html; charset=utf-8", Body: []byte(body)}, opts)
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	return res
}

// TestRedditThread checks that a Reddit comments page is reduced to the post and its comments, without the page
// controls, promoted posts, keyword search links and related posts around them.
func TestRedditThread(t *testing.T) {
	t.Parallel()

	res := extractFixture(t, redditThreadURL, readRedditFixture(t), Options{OnlyMainContent: true, RemoveBase64Images: true})
	if res.Markdown != redditThreadMarkdown {
		t.Fatalf("Markdown =\n%s\n\nwant\n%s", res.Markdown, redditThreadMarkdown)
	}
	for _, clutter := range []string{
		"Award", "Report", "Upvote", "Downvote", "Go to comments", "Share", "Reply", "more reply", "Promoted", "Shop Now",
		"Pond Supplies", "Best frog names", "Newt or salamander", "Garden hoses", "Log In", "search/?q", "cId=",
	} {
		if strings.Contains(res.Markdown, clutter) {
			t.Errorf("Markdown contains %q, want it left out", clutter)
		}
	}
	if res.Metadata.MainContentFallback || res.Metadata.Warning != "" {
		t.Fatalf("fallback/warning = %t/%q, want false/empty", res.Metadata.MainContentFallback, res.Metadata.Warning)
	}
	if res.Metadata.MainContentRatio <= 0 || res.Metadata.MainContentRatio > 1 {
		t.Fatalf("MainContentRatio = %v, want a share in (0, 1]", res.Metadata.MainContentRatio)
	}
	// Links still come from the whole page, so an agent can follow the related posts.
	if !slices.Contains(res.Links, "https://www.reddit.com/r/examplesub/comments/zzz999/best_frog_names/") {
		t.Fatalf("Links = %v, want the related post link from the whole page", res.Links)
	}
}

// TestRedditThreadVariants covers the post line, the link of a link post, and the pages and options for which the
// thread article is not built.
func TestRedditThreadVariants(t *testing.T) {
	t.Parallel()

	fixture := readRedditFixture(t)
	selfHref := `content-href="https://www.reddit.com/r/examplesub/comments/abc123/is_the_gopher_a_good_mascot/"`
	tests := []struct {
		name     string
		url      string
		body     string
		opts     Options
		wantNote bool
		want     []string
		notWant  []string
	}{
		{
			name:     "link post shows its link",
			url:      redditThreadURL,
			body:     strings.Replace(fixture, selfHref, `content-href="https://videos.example/gopher-talk"`, 1),
			opts:     Options{OnlyMainContent: true},
			wantNote: true,
			want:     []string{"Link: [https://videos.example/gopher-talk](https://videos.example/gopher-talk)"},
		},
		{
			name:     "text post links to itself and shows no link line",
			url:      redditThreadURL,
			body:     fixture,
			opts:     Options{OnlyMainContent: true},
			wantNote: true,
			notWant:  []string{"Link:"},
		},
		{
			name:     "deleted post author keeps its placeholder",
			url:      redditThreadURL,
			body:     strings.Replace(fixture, `author="pond_keeper"`, `author="[deleted]"`, 1),
			opts:     Options{OnlyMainContent: true},
			wantNote: true,
			want:     []string{"r/examplesub · \\[deleted] · 128 points"},
		},
		{
			name:     "all comments on the page leave no note",
			url:      redditThreadURL,
			body:     strings.Replace(fixture, `comment-count="7"`, `comment-count="4"`, 1),
			opts:     Options{OnlyMainContent: true},
			wantNote: false,
			want:     []string{"## Comments", "u/tadpole\\_9"},
			notWant:  []string{"comments are on this page"},
		},
		{
			name:     "other subdomains of reddit.com",
			url:      "https://new.reddit.com/r/examplesub/comments/abc123/is_the_gopher_a_good_mascot/",
			body:     fixture,
			opts:     Options{OnlyMainContent: true},
			wantNote: true,
		},
		{
			name:     "same markup on another host uses the generic path",
			url:      "https://forum.example/r/examplesub/comments/abc123/",
			body:     fixture,
			opts:     Options{OnlyMainContent: true},
			wantNote: false,
		},
		{
			name:     "lookalike host uses the generic path",
			url:      "https://notreddit.com/r/examplesub/comments/abc123/",
			body:     fixture,
			opts:     Options{OnlyMainContent: true},
			wantNote: false,
		},
		{
			name:     "onlyMainContent false returns the whole page",
			url:      redditThreadURL,
			body:     fixture,
			opts:     Options{},
			wantNote: false,
			want:     []string{"Best frog names"},
		},
		{
			name:     "includeTags take precedence",
			url:      redditThreadURL,
			body:     fixture,
			opts:     Options{OnlyMainContent: true, IncludeTags: []string{"shreddit-comment-tree"}},
			wantNote: false,
		},
		{
			name:     "excludeTags apply before the thread is built",
			url:      redditThreadURL,
			body:     fixture,
			opts:     Options{OnlyMainContent: true, ExcludeTags: []string{`shreddit-comment[author="tadpole_9"]`}},
			wantNote: false,
			want:     []string{"3 of 7 comments are on this page", "u/lily\\_pad"},
			notWant:  []string{"tadpole", "heron"},
		},
		{
			name: "a feed with two posts uses the generic path",
			url:  redditThreadURL,
			body: strings.Replace(fixture, "<shreddit-comments-page-ad>",
				`<shreddit-post view-context="CommentsPage" post-title="Second"></shreddit-post><shreddit-comments-page-ad>`, 1),
			opts:     Options{OnlyMainContent: true},
			wantNote: false,
		},
		{
			name:     "a post outside a comments page uses the generic path",
			url:      redditThreadURL,
			body:     strings.Replace(fixture, `view-context="CommentsPage"`, `view-context="SubredditFeed"`, 1),
			opts:     Options{OnlyMainContent: true},
			wantNote: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := extractFixture(t, tt.url, tt.body, tt.opts)
			if got := strings.Contains(res.Markdown, redditThreadNoteText); got != tt.wantNote {
				t.Fatalf("thread note present = %t, want %t; Markdown:\n%s", got, tt.wantNote, res.Markdown)
			}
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

// TestRedditCommentTreeDepths checks that comments nest by their depth attribute, that a depth deeper than the
// existing levels attaches to the deepest level, and that a missing or invalid depth is 0.
func TestRedditCommentTreeDepths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		depths []string
		want   []int
	}{
		{name: "flat", depths: []string{"0", "0", "0"}, want: []int{0, 0, 0}},
		{name: "replies and back", depths: []string{"0", "1", "2", "1", "0"}, want: []int{0, 1, 2, 1, 0}},
		{name: "skipped level attaches to the deepest", depths: []string{"0", "3", "1"}, want: []int{0, 1, 1}},
		{name: "first comment deeper than 0", depths: []string{"2", "0"}, want: []int{0, 0}},
		{name: "invalid depths are 0", depths: []string{"0", "x", "-1", ""}, want: []int{0, 0, 0, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			comments := make([]*html.Node, len(tt.depths))
			for i, d := range tt.depths {
				c := element(0, "shreddit-comment")
				c.Attr = []html.Attribute{{Key: "author", Val: "a" + string(rune('0'+i))}}
				if d != "" {
					c.Attr = append(c.Attr, html.Attribute{Key: "depth", Val: d})
				}
				comments[i] = c
			}
			if got := itemLevels(redditCommentTree(comments)); !slices.Equal(got, tt.want) {
				t.Fatalf("levels = %v, want %v", got, tt.want)
			}
		})
	}
}

// itemLevels returns the nesting level of every <li> under list in document order; items of list itself are level 0.
func itemLevels(list *html.Node) []int {
	var levels []int
	var walk func(n *html.Node, level int)
	walk = func(n *html.Node, level int) {
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			switch child.Data {
			case "li":
				levels = append(levels, level)
				walk(child, level)
			case "ul":
				walk(child, level+1)
			default:
				walk(child, level)
			}
		}
	}
	walk(list, 0)
	return levels
}

// FuzzRedditThread feeds arbitrary page bodies from a Reddit address to the thread and listing builders. The page is untrusted
// input: whatever its markup, extraction must not panic, and a thread article, when built, must stay a valid tree.
func FuzzRedditThread(f *testing.F) {
	body, err := os.ReadFile("testdata/reddit/thread.html")
	if err != nil {
		f.Fatalf("read fixture: %v", err)
	}
	f.Add(string(body))
	f.Add(redditListingPage)
	f.Add(`<shreddit-post view-context="CommentsPage" comment-count="99999999999999999999"></shreddit-post>`)
	f.Add(`<shreddit-post view-context="CommentsPage"></shreddit-post><shreddit-comment depth="9223372036854775807">` +
		`<shreddit-comment depth="-9"><div slot="comment"><a href="/search/?cId=1"><a href="/search/?cId=2">x</a></a></div>` +
		`</shreddit-comment></shreddit-comment>`)
	f.Add(`<shreddit-post view-context="CommentsPage" content-href="javascript:alert(1)" created-timestamp="\x00"></shreddit-post>`)
	pageURL, err := url.Parse(redditThreadURL)
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, page string) {
		root, err := html.Parse(strings.NewReader(page))
		if err != nil {
			return
		}
		for _, article := range []*html.Node{redditThread(root, pageURL), redditListing(root, pageURL, "t")} {
			if article == nil {
				continue
			}
			if err := html.Render(io.Discard, article); err != nil {
				t.Fatalf("render article: %v", err)
			}
			if _, err := newConverter().ConvertNode(article); err != nil {
				t.Fatalf("convert article: %v", err)
			}
		}
	})
}

func TestRedditHelpers(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ in, want string }{
		{"2026-08-28T22:17:00.483000+0000", "2026-08-28"},
		{"2026-08-28", "2026-08-28"},
		{"2026-8-28T00:00:00", ""},
		{"yesterday", ""},
		{"", ""},
	} {
		if got := isoDatePrefix(tt.in); got != tt.want {
			t.Errorf("isoDatePrefix(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	for _, tt := range []struct{ in, want string }{
		{"pond_keeper", "u/pond_keeper"},
		{"[deleted]", "[deleted]"},
		{"[removed]", "[removed]"},
		{"", "[unknown]"},
	} {
		if got := redditUser(tt.in); got != tt.want {
			t.Errorf("redditUser(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	for _, tt := range []struct{ n, want string }{{"1", "1 point"}, {"-1", "-1 point"}, {"0", "0 points"}, {"42", "42 points"}} {
		if got := plural(tt.n, "point"); got != tt.want {
			t.Errorf("plural(%q) = %q, want %q", tt.n, got, tt.want)
		}
	}
	for _, tt := range []struct {
		host string
		want bool
	}{
		{"reddit.com", true}, {"www.reddit.com", true}, {"WWW.Reddit.COM.", true}, {"sh.reddit.com", true},
		{"notreddit.com", false}, {"reddit.com.example", false}, {"redd.it", false}, {"", false},
	} {
		if got := isRedditHost(tt.host); got != tt.want {
			t.Errorf("isRedditHost(%q) = %t, want %t", tt.host, got, tt.want)
		}
	}
}

// redditListingPage is a hand-written subreddit page with invented posts: a link post, a text post, a promoted post
// and the page controls around them.
const redditListingPage = `<!DOCTYPE html><html><head><title>Pond club news</title></head><body><shreddit-app>
<nav><a href="https://www.reddit.com/login/">Log In</a></nav><main>
<shreddit-post permalink="/r/examplesub/comments/a1/new_pond_pump/" content-href="https://pumps.example/review"
  view-context="SubredditFeed" comment-count="3" created-timestamp="2026-03-04T05:06:07.000000+0000"
  post-title="New pond pump" post-type="link" score="12" subreddit-prefixed-name="r/examplesub" author="lily_pad">
  <button>Upvote</button><button>Join</button></shreddit-post>
<shreddit-ad-post class="promotedlink" post-title="Buy garden hoses"><a href="https://ads.example/x">Shop Now</a></shreddit-ad-post>
<shreddit-post permalink="/r/examplesub/comments/a2/frog_census/"
  content-href="https://www.reddit.com/r/examplesub/comments/a2/frog_census/" view-context="SubredditFeed"
  comment-count="1" created-timestamp="2026-03-05T05:06:07.000000+0000" post-title="Frog census [results]"
  post-type="text" score="1" subreddit-prefixed-name="r/examplesub" author="reed_bed"><button>Share</button></shreddit-post>
</main><aside><a href="https://www.reddit.com/r/othersub/">Related community</a></aside></shreddit-app></body></html>`

const redditListingMarkdown = "# Pond club news\n\n" +
	"1. [**New pond pump**](https://www.reddit.com/r/examplesub/comments/a1/new_pond_pump/)  \n" +
	"   r/examplesub · u/lily\\_pad · 12 points · 3 comments · 2026-03-04  \n" +
	"   Link: [https://pumps.example/review](https://pumps.example/review)\n" +
	"2. [**Frog census \\[results\\]**](https://www.reddit.com/r/examplesub/comments/a2/frog_census/)  \n" +
	"   r/examplesub · u/reed\\_bed · 1 point · 1 comment · 2026-03-05"

func TestRedditListing(t *testing.T) {
	t.Parallel()

	res := extractFixture(t, "https://www.reddit.com/r/examplesub/", redditListingPage, Options{OnlyMainContent: true})
	if res.Markdown != redditListingMarkdown {
		t.Fatalf("Markdown =\n%s\n\nwant\n%s", res.Markdown, redditListingMarkdown)
	}
	for _, wantLink := range []string{
		"https://www.reddit.com/r/examplesub/comments/a1/new_pond_pump/",
		"https://pumps.example/review",
		"https://www.reddit.com/r/examplesub/comments/a2/frog_census/",
	} {
		if !slices.Contains(res.Links, wantLink) {
			t.Errorf("Links = %v, want %q merged from listing", res.Links, wantLink)
		}
	}
	other := extractFixture(t, "https://forum.example/r/examplesub/", redditListingPage, Options{OnlyMainContent: true})
	if strings.Contains(other.Markdown, "r/examplesub · u/lily") {
		t.Fatalf("listing built for another host; Markdown:\n%s", other.Markdown)
	}
	empty := strings.ReplaceAll(redditListingPage, "post-title=", "data-title=")
	if res := extractFixture(t, "https://www.reddit.com/r/examplesub/", empty, Options{OnlyMainContent: true}); strings.Contains(res.Markdown, "1. [**") {
		t.Fatalf("listing built from posts without titles; Markdown:\n%s", res.Markdown)
	}
}

func TestRedditListingSlotTitleFallback(t *testing.T) {
	t.Parallel()

	page := `<!DOCTYPE html><html><head><title>r/examplesub</title></head><body><main>` +
		`<shreddit-post permalink="/r/examplesub/comments/b1/from_anchor/" subreddit-prefixed-name="r/examplesub" author="otter" score="5" comment-count="2" created-timestamp="2026-03-06T00:00:00Z">` +
		`<a slot="title" href="/r/examplesub/comments/b1/from_anchor/">  Title from anchor slot  </a></shreddit-post>` +
		`<shreddit-post permalink="/r/examplesub/comments/b2/from_heading/" subreddit-prefixed-name="r/examplesub" author="beaver" score="1" comment-count="0">` +
		`<h1 slot="title">Title from heading slot</h1></shreddit-post>` +
		`</main></body></html>`

	res := extractFixture(t, "https://www.reddit.com/r/examplesub/", page, Options{OnlyMainContent: true})
	for _, want := range []string{
		"[**Title from anchor slot**](https://www.reddit.com/r/examplesub/comments/b1/from_anchor/)",
		"[**Title from heading slot**](https://www.reddit.com/r/examplesub/comments/b2/from_heading/)",
		"r/examplesub · u/otter · 5 points · 2 comments · 2026-03-06",
		"r/examplesub · u/beaver · 1 point · 0 comments",
	} {
		if !strings.Contains(res.Markdown, want) {
			t.Errorf("Markdown lacks %q:\n%s", want, res.Markdown)
		}
	}
}
