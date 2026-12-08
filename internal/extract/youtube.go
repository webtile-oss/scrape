package extract

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// A YouTube watch page shows almost nothing in its static HTML except the footer: the title, channel and description
// are in the ytInitialPlayerResponse object of an inline script, which the page's own script renders. youTubeWatch
// reads that object instead.

const (
	// ytMaxPlayerMatches caps how many occurrences of ytInitialPlayerResponse are scanned in one watch page.
	ytMaxPlayerMatches = 8
	// ytMaxPlayerJSONBytes caps how many bytes are decoded from a player response JSON object.
	ytMaxPlayerJSONBytes = 4 << 20
)

// ytPlayerName identifies the player response assignment in a YouTube watch page.
var ytPlayerName = []byte("ytInitialPlayerResponse")

// ytPlayabilityStatus holds the playability fields used when a video is private, removed, or age-gated.
type ytPlayabilityStatus struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// ytPlayerResponse holds the fields of the player response that the article uses. Every other field is skipped.
type ytPlayerResponse struct {
	PlayabilityStatus ytPlayabilityStatus `json:"playabilityStatus"`
	VideoDetails      struct {
		VideoID          string `json:"videoId"`
		Title            string `json:"title"`
		Author           string `json:"author"`
		LengthSeconds    string `json:"lengthSeconds"`
		ViewCount        string `json:"viewCount"`
		ShortDescription string `json:"shortDescription"`
		IsLiveContent    bool   `json:"isLiveContent"`
	} `json:"videoDetails"`
	Microformat struct {
		Renderer struct {
			PublishDate     string `json:"publishDate"`
			Category        string `json:"category"`
			OwnerProfileURL string `json:"ownerProfileUrl"`
		} `json:"playerMicroformatRenderer"`
	} `json:"microformat"`
}

// isYouTubeHost reports whether host is youtube.com or one of its subdomains.
func isYouTubeHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == "youtube.com" || strings.HasSuffix(host, ".youtube.com")
}

// youTubeVideoID returns the video ID that a watch, shorts, live, or embed address names, or "" when pageURL is not one.
func youTubeVideoID(pageURL *url.URL) string {
	if pageURL == nil || !isYouTubeHost(pageURL.Hostname()) {
		return ""
	}
	switch {
	case pageURL.Path == "/watch" || pageURL.Path == "/watch/":
		return pageURL.Query().Get("v")
	case strings.HasPrefix(pageURL.Path, "/shorts/"):
		id, _, _ := strings.Cut(strings.TrimPrefix(pageURL.Path, "/shorts/"), "/")
		return id
	case strings.HasPrefix(pageURL.Path, "/live/"):
		id, _, _ := strings.Cut(strings.TrimPrefix(pageURL.Path, "/live/"), "/")
		return id
	case strings.HasPrefix(pageURL.Path, "/embed/"):
		id, _, _ := strings.Cut(strings.TrimPrefix(pageURL.Path, "/embed/"), "/")
		return id
	}
	return ""
}

// youTubeWatch returns an article and optional warning for a YouTube watch, shorts, live, or embed page built from the
// player response in body, or (nil, "") when pageURL is not such a page, the response is missing or does not parse, or
// it describes another video than the one the address names.
//
// When playabilityStatus reports an unplayable video and videoDetails.title is absent (such as private, removed, or
// age-gated videos), youTubeWatch returns a concise unavailable note and a warning instead of falling back to footer
// links. The player response is untrusted JSON: at most ytMaxPlayerMatches occurrences are scanned and each JSON
// decode is capped at ytMaxPlayerJSONBytes.
func youTubeWatch(body []byte, pageURL *url.URL) (*html.Node, string) {
	id := youTubeVideoID(pageURL)
	if id == "" {
		return nil, ""
	}
	resp, ok := parseYouTubePlayerResponse(body, id)
	if !ok {
		return nil, ""
	}
	v := resp.VideoDetails
	if v.VideoID != id || strings.TrimSpace(v.Title) == "" {
		return youTubeUnplayable(id, resp.PlayabilityStatus)
	}

	article := element(atom.Article, "article")
	article.AppendChild(textElement(atom.H1, "h1", v.Title))
	if byline := youTubeByline(resp, pageURL); byline != nil {
		article.AppendChild(byline)
	}
	article.AppendChild(youTubeVideoLink(id))
	if desc := strings.TrimSpace(v.ShortDescription); desc != "" {
		article.AppendChild(textElement(atom.H2, "h2", "Description"))
		for _, para := range strings.Split(strings.ReplaceAll(desc, "\r\n", "\n"), "\n\n") {
			if para = strings.TrimSpace(para); para != "" {
				article.AppendChild(paragraphWithBreaks(para))
			}
		}
	}
	return article, ""
}

// parseYouTubePlayerResponse scans up to ytMaxPlayerMatches occurrences of ytInitialPlayerResponse in body and decodes
// the JSON object assigned to it. A playable match for id wins immediately; otherwise the first unplayable status for
// id (or with no videoId) is returned.
func parseYouTubePlayerResponse(body []byte, id string) (ytPlayerResponse, bool) {
	var unplayable ytPlayerResponse
	var hasUnplayable bool
	offset := 0
	for range ytMaxPlayerMatches {
		idx := bytes.Index(body[offset:], ytPlayerName)
		if idx < 0 {
			break
		}
		after := offset + idx + len(ytPlayerName)
		offset = after
		raw, ok := ytPlayerJSONStart(body[after:])
		if !ok {
			continue
		}
		var cand ytPlayerResponse
		if err := json.NewDecoder(io.LimitReader(bytes.NewReader(raw), ytMaxPlayerJSONBytes)).Decode(&cand); err != nil {
			continue
		}
		if cand.VideoDetails.VideoID == id && strings.TrimSpace(cand.VideoDetails.Title) != "" {
			return cand, true
		}
		status := strings.TrimSpace(cand.PlayabilityStatus.Status)
		if !hasUnplayable && status != "" && status != "OK" &&
			strings.TrimSpace(cand.VideoDetails.Title) == "" &&
			(cand.VideoDetails.VideoID == "" || cand.VideoDetails.VideoID == id) {
			unplayable = cand
			hasUnplayable = true
		}
	}
	if hasUnplayable {
		return unplayable, true
	}
	return ytPlayerResponse{}, false
}

// ytPlayerJSONStart skips optional closing quote/bracket syntax (such as window["ytInitialPlayerResponse"]),
// whitespace, '=', and whitespace immediately following ytInitialPlayerResponse, returning the slice starting at '{'.
func ytPlayerJSONStart(rest []byte) ([]byte, bool) {
	i := 0
	if i < len(rest) && (rest[i] == '"' || rest[i] == '\'') {
		i++
		for i < len(rest) && isASCIIWhitespace(rest[i]) {
			i++
		}
		if i >= len(rest) || rest[i] != ']' {
			return nil, false
		}
		i++
	}
	for i < len(rest) && isASCIIWhitespace(rest[i]) {
		i++
	}
	if i >= len(rest) || rest[i] != '=' {
		return nil, false
	}
	i++
	for i < len(rest) && isASCIIWhitespace(rest[i]) {
		i++
	}
	if i >= len(rest) || rest[i] != '{' {
		return nil, false
	}
	return rest[i:], true
}

// isASCIIWhitespace reports whether b is an ASCII space, tab, carriage return, or newline.
func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// youTubeUnplayable builds a concise unavailable notice and warning from playabilityStatus.
func youTubeUnplayable(id string, status ytPlayabilityStatus) (*html.Node, string) {
	code := collapseSpace(status.Status)
	reason := collapseSpace(status.Reason)
	warning := "YouTube video unavailable (" + code + ")"
	detail := code
	if reason != "" {
		warning += ": " + reason
		detail += ": " + reason
	}
	article := element(atom.Article, "article")
	article.AppendChild(textElement(atom.H1, "h1", "Video unavailable"))
	article.AppendChild(textElement(atom.P, "p", detail))
	article.AppendChild(youTubeVideoLink(id))
	return article, warning
}

// youTubeVideoLink returns the canonical "Video: <url>" paragraph for id.
func youTubeVideoLink(id string) *html.Node {
	link := "https://www.youtube.com/watch?v=" + url.QueryEscape(id)
	p := element(atom.P, "p")
	p.AppendChild(&html.Node{Type: html.TextNode, Data: "Video: "})
	a := textElement(atom.A, "a", link)
	a.Attr = []html.Attribute{{Key: "href", Val: link}}
	p.AppendChild(a)
	return p
}

// youTubeByline returns the paragraph with the channel, publish date, duration, views and category, or nil when all
// parts are missing.
func youTubeByline(resp ytPlayerResponse, pageURL *url.URL) *html.Node {
	v, mf := resp.VideoDetails, resp.Microformat.Renderer
	var rest []string
	if date := isoDatePrefix(mf.PublishDate); date != "" {
		rest = append(rest, date)
	}
	if secs, err := strconv.Atoi(v.LengthSeconds); err == nil && secs > 0 && !v.IsLiveContent {
		rest = append(rest, formatDuration(secs))
	}
	if views, err := strconv.ParseUint(v.ViewCount, 10, 64); err == nil {
		rest = append(rest, plural(groupDigits(views), "view"))
	}
	if mf.Category != "" {
		rest = append(rest, mf.Category)
	}
	author := strings.TrimSpace(v.Author)
	if author == "" && len(rest) == 0 {
		return nil
	}
	p := element(atom.P, "p")
	if author != "" {
		if profile, ok := resolveHTTP(pageURL, mf.OwnerProfileURL); ok {
			a := textElement(atom.A, "a", author)
			a.Attr = []html.Attribute{{Key: "href", Val: profile}}
			p.AppendChild(a)
		} else {
			p.AppendChild(&html.Node{Type: html.TextNode, Data: author})
		}
		if len(rest) > 0 {
			p.AppendChild(&html.Node{Type: html.TextNode, Data: " · "})
		}
	}
	if len(rest) > 0 {
		p.AppendChild(&html.Node{Type: html.TextNode, Data: strings.Join(rest, " · ")})
	}
	return p
}

// paragraphWithBreaks returns a <p> holding text with a <br> for every line break.
func paragraphWithBreaks(text string) *html.Node {
	p := element(atom.P, "p")
	for i, line := range strings.Split(text, "\n") {
		if i > 0 {
			p.AppendChild(element(atom.Br, "br"))
		}
		p.AppendChild(&html.Node{Type: html.TextNode, Data: line})
	}
	return p
}

// formatDuration returns secs as H:MM:SS, or M:SS below an hour.
func formatDuration(secs int) string {
	h, m, s := secs/3600, secs/60%60, secs%60
	if h > 0 {
		return strconv.Itoa(h) + ":" + twoDigits(m) + ":" + twoDigits(s)
	}
	return strconv.Itoa(m) + ":" + twoDigits(s)
}

// twoDigits returns n with a leading zero below 10.
func twoDigits(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// groupDigits returns n with a comma between groups of three digits.
func groupDigits(n uint64) string {
	s := strconv.FormatUint(n, 10)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}
