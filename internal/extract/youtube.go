package extract

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// A YouTube watch page shows almost nothing in its static HTML except the footer: the title, channel and description
// are in the ytInitialPlayerResponse object of an inline script, which the page's own script renders. youTubeWatch
// reads that object instead.

// ytPlayerMarker precedes the player response object in a watch page.
var ytPlayerMarker = []byte("ytInitialPlayerResponse = ")

// ytPlayerResponse holds the fields of the player response that the article uses. Every other field is skipped.
type ytPlayerResponse struct {
	VideoDetails struct {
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

// youTubeVideoID returns the video ID that a watch or shorts address names, or "" when pageURL is not one.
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
	}
	return ""
}

// youTubeWatch returns an article for a YouTube watch or shorts page built from the player response in body, or nil
// when pageURL is not such a page, the response is missing or does not parse, or it describes another video than the
// one the address names.
//
// The article holds the title, a line with the channel (linked to its profile when the profile is an http(s)
// address), publish date, duration, view count and category, the video address, and the description with its line
// breaks. The player response is untrusted JSON: only one value is decoded, encoding/json bounds its nesting, and the
// body it is read from is already capped by the fetcher.
func youTubeWatch(body []byte, pageURL *url.URL) *html.Node {
	id := youTubeVideoID(pageURL)
	if id == "" {
		return nil
	}
	start := bytes.Index(body, ytPlayerMarker)
	if start < 0 {
		return nil
	}
	var resp ytPlayerResponse
	if err := json.NewDecoder(bytes.NewReader(body[start+len(ytPlayerMarker):])).Decode(&resp); err != nil {
		return nil
	}
	v := resp.VideoDetails
	if v.VideoID != id || strings.TrimSpace(v.Title) == "" {
		return nil
	}

	article := element(atom.Article, "article")
	article.AppendChild(textElement(atom.H1, "h1", v.Title))
	article.AppendChild(youTubeByline(resp, pageURL))
	link := "https://www.youtube.com/watch?v=" + url.QueryEscape(id)
	p := element(atom.P, "p")
	p.AppendChild(&html.Node{Type: html.TextNode, Data: "Video: "})
	a := textElement(atom.A, "a", link)
	a.Attr = []html.Attribute{{Key: "href", Val: link}}
	p.AppendChild(a)
	article.AppendChild(p)
	if desc := strings.TrimSpace(v.ShortDescription); desc != "" {
		article.AppendChild(textElement(atom.H2, "h2", "Description"))
		for _, para := range strings.Split(strings.ReplaceAll(desc, "\r\n", "\n"), "\n\n") {
			if para = strings.TrimSpace(para); para != "" {
				article.AppendChild(paragraphWithBreaks(para))
			}
		}
	}
	return article
}

// youTubeByline returns the paragraph with the channel, publish date, duration, views and category. Missing parts
// are left out.
func youTubeByline(resp ytPlayerResponse, pageURL *url.URL) *html.Node {
	v, mf := resp.VideoDetails, resp.Microformat.Renderer
	p := element(atom.P, "p")
	var rest []string
	if date := redditDate(mf.PublishDate); date != "" {
		rest = append(rest, date)
	}
	if secs, err := strconv.Atoi(v.LengthSeconds); err == nil && secs > 0 && !v.IsLiveContent {
		rest = append(rest, formatDuration(secs))
	}
	if views, err := strconv.ParseUint(v.ViewCount, 10, 64); err == nil {
		rest = append(rest, groupDigits(views)+" views")
	}
	if mf.Category != "" {
		rest = append(rest, mf.Category)
	}
	if v.Author != "" {
		if profile, ok := resolveHTTP(pageURL, mf.OwnerProfileURL); ok {
			a := textElement(atom.A, "a", v.Author)
			a.Attr = []html.Attribute{{Key: "href", Val: profile}}
			p.AppendChild(a)
		} else {
			p.AppendChild(&html.Node{Type: html.TextNode, Data: v.Author})
		}
		if len(rest) > 0 {
			p.AppendChild(&html.Node{Type: html.TextNode, Data: " · "})
		}
	}
	p.AppendChild(&html.Node{Type: html.TextNode, Data: strings.Join(rest, " · ")})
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
