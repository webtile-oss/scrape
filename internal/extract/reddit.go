package extract

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Reddit comment pages are built from custom elements: the post is a <shreddit-post> and every comment a
// <shreddit-comment> whose attributes carry the author, score, date and nesting depth. The visible page around them is
// mostly controls (vote, award, report and share buttons), promoted posts and a related-posts rail, and readability
// keeps a mix of both while it drops the comment authors. redditThread therefore builds the article from those
// elements directly when the page is a single Reddit thread.

var (
	redditPostSelector    = cascadia.MustCompile(`shreddit-post[view-context="CommentsPage"]`)
	redditFeedSelector    = cascadia.MustCompile("shreddit-post")
	redditCommentSelector = cascadia.MustCompile("shreddit-comment")
	redditPostBodySel     = cascadia.MustCompile(`[property="schema:articleBody"]`)
	redditPostBodyIDSel   = cascadia.MustCompile(`[slot="text-body"] [id$="-post-rtjson-content"]`)
	redditTitleSelector   = cascadia.MustCompile(`h1[slot="title"]`)
)

// redditCommentsNote is the note added after the comments when the page holds fewer comments than the post reports.
// The first %d is the number of comments on the page, the second the post's comment count.
const redditCommentsNote = "%d of %d comments are on this page; Reddit loads the rest on demand."

// isRedditHost reports whether host is reddit.com or one of its subdomains.
func isRedditHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == "reddit.com" || strings.HasSuffix(host, ".reddit.com")
}

// redditThread returns a clean article for a Reddit comments page, or nil when root is not one.
//
// The page must come from reddit.com or a subdomain and hold exactly one <shreddit-post> with
// view-context="CommentsPage". The article holds the post title, a line with the subreddit, author, score, comment
// count and date, the link of a link post, the post text, and the comments as a nested list in page order, each
// headed by its author, score and date. Comments the page has not loaded are counted in a closing note, and Reddit's
// keyword search links are replaced by their text. Every other part of the page (controls, promoted posts, related
// posts, sidebars) is left out.
//
// The cost is two selector walks over the document plus copies of the post and comment text, which replaces the
// readability pass (about 2.3 times faster with half the allocations on a 1.36 MB thread page; see
// docs/ARCHITECTURE.md 4.5). Every other host returns after one string comparison.
func redditThread(root *html.Node, pageURL *url.URL) *html.Node {
	if pageURL == nil || !isRedditHost(pageURL.Hostname()) {
		return nil
	}
	posts := cascadia.QueryAll(root, redditPostSelector)
	if len(posts) != 1 {
		return nil
	}
	post := posts[0]

	article := element(atom.Article, "article")
	title := firstNonEmpty(attrOf(post, "post-title"), textOf(cascadia.Query(post, redditTitleSelector)))
	if title != "" {
		article.AppendChild(textElement(atom.H1, "h1", title))
	}
	if line := redditPostLine(post); line != "" {
		article.AppendChild(textElement(atom.P, "p", line))
	}
	if link := redditPostLink(post, pageURL); link != "" {
		p := element(atom.P, "p")
		p.AppendChild(&html.Node{Type: html.TextNode, Data: "Link: "})
		a := textElement(atom.A, "a", link)
		a.Attr = []html.Attribute{{Key: "href", Val: link}}
		p.AppendChild(a)
		article.AppendChild(p)
	}
	if body := firstMatch(post, redditPostBodySel, redditPostBodyIDSel); body != nil {
		appendClonedChildren(article, body)
	}

	comments := cascadia.QueryAll(root, redditCommentSelector)
	if len(comments) > 0 {
		article.AppendChild(textElement(atom.H2, "h2", "Comments"))
		article.AppendChild(redditCommentTree(comments))
	}
	if total, err := strconv.Atoi(attrOf(post, "comment-count")); err == nil && total > len(comments) {
		note := element(atom.P, "p")
		note.AppendChild(textElement(atom.Em, "em", fmt.Sprintf(redditCommentsNote, len(comments), total)))
		article.AppendChild(note)
	}
	unwrapRedditSearchLinks(article, pageURL)
	return article
}

// redditListing returns a clean list of the posts of a Reddit listing page (a subreddit, the front page, a search),
// or nil when root is not one: the page must come from reddit.com or a subdomain and hold at least one <shreddit-post>
// and no comments page post. The list keeps the page order; each item links the post title to its thread and carries
// a line with subreddit, author, score, comment count and date, and the link of a link post. Promoted posts are
// <shreddit-ad-post> elements and are left out with the rest of the page.
func redditListing(root *html.Node, pageURL *url.URL, title string) *html.Node {
	if pageURL == nil || !isRedditHost(pageURL.Hostname()) || cascadia.Query(root, redditPostSelector) != nil {
		return nil
	}
	posts := cascadia.QueryAll(root, redditFeedSelector)
	if len(posts) == 0 {
		return nil
	}
	article := element(atom.Article, "article")
	if title != "" {
		article.AppendChild(textElement(atom.H1, "h1", title))
	}
	list := element(atom.Ol, "ol")
	for _, post := range posts {
		postTitle := strings.TrimSpace(attrOf(post, "post-title"))
		if postTitle == "" {
			continue
		}
		li := element(atom.Li, "li")
		head := element(atom.P, "p")
		if thread, ok := resolveHTTP(pageURL, attrOf(post, "permalink")); ok {
			a := textElement(atom.A, "a", postTitle)
			a.Attr = []html.Attribute{{Key: "href", Val: thread}}
			strong := element(atom.Strong, "strong")
			strong.AppendChild(a)
			head.AppendChild(strong)
		} else {
			head.AppendChild(textElement(atom.Strong, "strong", postTitle))
		}
		li.AppendChild(head)
		if line := redditPostLine(post); line != "" {
			li.AppendChild(textElement(atom.P, "p", line))
		}
		if link := redditPostLink(post, pageURL); link != "" {
			p := element(atom.P, "p")
			p.AppendChild(&html.Node{Type: html.TextNode, Data: "Link: "})
			a := textElement(atom.A, "a", link)
			a.Attr = []html.Attribute{{Key: "href", Val: link}}
			p.AppendChild(a)
			li.AppendChild(p)
		}
		list.AppendChild(li)
	}
	if list.FirstChild == nil {
		return nil
	}
	article.AppendChild(list)
	return article
}

// redditPostLine returns the post's byline: subreddit, author, score, comment count and date, joined with " · ".
// Missing parts are left out.
func redditPostLine(post *html.Node) string {
	var parts []string
	if sub := attrOf(post, "subreddit-prefixed-name"); sub != "" {
		parts = append(parts, sub)
	}
	if author := attrOf(post, "author"); author != "" {
		parts = append(parts, redditUser(author))
	}
	if score := attrOf(post, "score"); score != "" {
		parts = append(parts, plural(score, "point"))
	}
	if count := attrOf(post, "comment-count"); count != "" {
		parts = append(parts, plural(count, "comment"))
	}
	if date := redditDate(attrOf(post, "created-timestamp")); date != "" {
		parts = append(parts, date)
	}
	return strings.Join(parts, " · ")
}

// redditPostLink returns the absolute address a link post points to, or "" when the post is not a link post: when
// content-href is missing, is not http or https, or points back to the thread itself.
func redditPostLink(post *html.Node, pageURL *url.URL) string {
	href, ok := resolveHTTP(pageURL, attrOf(post, "content-href"))
	if !ok {
		return ""
	}
	if permalink, ok := resolveHTTP(pageURL, attrOf(post, "permalink")); ok && sameThread(href, permalink) {
		return ""
	}
	return href
}

// sameThread reports whether a and b name the same Reddit thread: same path ignoring a trailing slash, on reddit.com
// or one of its subdomains.
func sameThread(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || !isRedditHost(ua.Hostname()) || !isRedditHost(ub.Hostname()) {
		return false
	}
	return strings.TrimSuffix(ua.Path, "/") == strings.TrimSuffix(ub.Path, "/")
}

// redditCommentTree returns the comments as nested <ul> lists. Each comment's depth attribute places it: a comment at
// depth d becomes an item of the list at level d, nested in the last item of level d-1. A depth that skips levels
// (its parent is not on the page) is attached to the deepest level that exists, and a missing or invalid depth is 0.
func redditCommentTree(comments []*html.Node) *html.Node {
	lists := []*html.Node{element(atom.Ul, "ul")}
	items := []*html.Node{nil}
	for _, c := range comments {
		depth, err := strconv.Atoi(attrOf(c, "depth"))
		if err != nil || depth < 0 {
			depth = 0
		}
		depth = min(depth, len(lists))
		for depth > 0 && depth == len(lists) && items[depth-1] == nil {
			depth--
		}
		if depth == len(lists) {
			ul := element(atom.Ul, "ul")
			items[depth-1].AppendChild(ul)
			lists = append(lists, ul)
			items = append(items, nil)
		}
		lists, items = lists[:depth+1], items[:depth+1]

		li := element(atom.Li, "li")
		li.AppendChild(redditCommentHeader(c))
		if body := redditCommentBody(c); body != nil {
			appendClonedChildren(li, body)
		} else if attrOf(c, "author") == "[deleted]" {
			li.AppendChild(textElement(atom.P, "p", "[deleted]"))
		}
		lists[depth].AppendChild(li)
		items[depth] = li
	}
	return lists[0]
}

// redditCommentHeader returns the paragraph that heads a comment: the bold author, then score and date when known.
func redditCommentHeader(c *html.Node) *html.Node {
	p := element(atom.P, "p")
	p.AppendChild(textElement(atom.Strong, "strong", redditUser(attrOf(c, "author"))))
	var rest []string
	if score := attrOf(c, "score"); score != "" {
		rest = append(rest, plural(score, "point"))
	}
	if date := redditDate(attrOf(c, "created")); date != "" {
		rest = append(rest, date)
	}
	if len(rest) > 0 {
		p.AppendChild(&html.Node{Type: html.TextNode, Data: " · " + strings.Join(rest, " · ")})
	}
	return p
}

// redditCommentBody returns the element with slot="comment" that belongs to comment c itself, not to a reply nested
// inside it, or nil when there is none.
func redditCommentBody(c *html.Node) *html.Node {
	var found *html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for child := n.FirstChild; child != nil && found == nil; child = child.NextSibling {
			if child.Type != html.ElementNode {
				continue
			}
			if child.Data == "shreddit-comment" {
				continue
			}
			if attrOf(child, "slot") == "comment" {
				found = child
				return
			}
			walk(child)
		}
	}
	walk(c)
	return found
}

// redditUser returns the display name of a Reddit account: u/name, or the name unchanged for the placeholders that
// Reddit shows in brackets, such as [deleted]. An empty name is [unknown].
func redditUser(name string) string {
	switch {
	case name == "":
		return "[unknown]"
	case strings.HasPrefix(name, "["):
		return name
	}
	return "u/" + name
}

// unwrapRedditSearchLinks replaces every link under n that points to a Reddit search with a cId parameter by its
// text. Reddit turns keywords of posts and comments into such links to its own search; they are not part of what
// the author wrote.
func unwrapRedditSearchLinks(n *html.Node, pageURL *url.URL) {
	for _, a := range cascadia.QueryAll(n, anchorSelector) {
		href, ok := resolveHTTP(pageURL, attrOf(a, "href"))
		if !ok || a.Parent == nil {
			continue
		}
		u, err := url.Parse(href)
		if err != nil || !isRedditHost(u.Hostname()) || strings.TrimSuffix(u.Path, "/") != "/search" || !u.Query().Has("cId") {
			continue
		}
		for child := a.FirstChild; child != nil; {
			next := child.NextSibling
			a.RemoveChild(child)
			a.Parent.InsertBefore(child, a)
			child = next
		}
		a.Parent.RemoveChild(a)
	}
}

// redditDate returns the date part (YYYY-MM-DD) of a Reddit timestamp such as 2026-08-28T22:17:00.483000+0000, or
// "" when ts does not start with one.
func redditDate(ts string) string {
	if len(ts) < len("2006-01-02") {
		return ""
	}
	date := ts[:len("2006-01-02")]
	for i, r := range date {
		switch i {
		case 4, 7:
			if r != '-' {
				return ""
			}
		default:
			if r < '0' || r > '9' {
				return ""
			}
		}
	}
	return date
}

// plural returns "<n> <noun>" with an "s" added to noun unless n is "1" or "-1".
func plural(n, noun string) string {
	if n == "1" || n == "-1" {
		return n + " " + noun
	}
	return n + " " + noun + "s"
}

// firstMatch returns the first node under n that matches the first selector with a match, or nil.
func firstMatch(n *html.Node, selectors ...cascadia.Selector) *html.Node {
	for _, sel := range selectors {
		if found := cascadia.Query(n, sel); found != nil {
			return found
		}
	}
	return nil
}

// appendClonedChildren appends a deep copy of every child of src to dst.
func appendClonedChildren(dst, src *html.Node) {
	for child := src.FirstChild; child != nil; child = child.NextSibling {
		dst.AppendChild(cloneTree(child))
	}
}

// cloneTree returns a deep copy of n without parent or siblings.
func cloneTree(n *html.Node) *html.Node {
	c := &html.Node{Type: n.Type, DataAtom: n.DataAtom, Data: n.Data, Namespace: n.Namespace, Attr: append([]html.Attribute(nil), n.Attr...)}
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		c.AppendChild(cloneTree(child))
	}
	return c
}

// element returns a new element node.
func element(a atom.Atom, tag string) *html.Node {
	return &html.Node{Type: html.ElementNode, DataAtom: a, Data: tag}
}

// textElement returns a new element node holding one text node.
func textElement(a atom.Atom, tag, text string) *html.Node {
	n := element(a, tag)
	n.AppendChild(&html.Node{Type: html.TextNode, Data: text})
	return n
}
