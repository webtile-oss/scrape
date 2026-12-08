package escalate

import (
	"net/http"
	"strings"
	"testing"
)

// longParagraph is visible text with 400 non-whitespace runes, enough to keep a page out of the short-text checks.
var longParagraph = "<p>" + strings.Repeat("lorem ipsum ", 40) + "</p>"

// bigScript returns an inline script whose text is n bytes long.
func bigScript(n int) string {
	return "<script>" + strings.Repeat("a", n) + "</script>"
}

// waitInterstitial is the shape of a bot-check interstitial that a script replaces: the only body text is a wait
// message, next to a configuration block and non-analytics scripts.
const waitInterstitial = `<!DOCTYPE html><html lang="en"><head><link rel="icon" href="data:;base64,=" />
<script id="waf-config" type="application/json">{"client":"waf","sdk":"https://static.example/sdk.js"}</script>
<script src="https://static.example/sdk/browser.js" crossorigin="anonymous"></script></head>
<body>Please wait... <p id="wci" class="_wafchallengeid"></p><p id="cs" class="eyJ2IjoxfQ"></p>
<script src="https://static.example/waf/check.js"></script></body></html>`

func TestClassify(t *testing.T) {
	t.Parallel()
	cloudflareHeader := http.Header{"Cf-Mitigated": {"challenge"}}
	tests := []struct {
		name string
		in   Input
		want Action
		tag  string
	}{
		{
			name: "forced http beats challenge page",
			in:   Input{Render: "http", StatusCode: 403, Header: http.Header{"X-Datadome": {"1"}}, Body: "<title>Just a moment...</title>"},
			want: AcceptHTTP, tag: "forced_http",
		},
		{
			name: "forced http beats browser option",
			in:   Input{Render: "http", WaitFor: 5, Body: "<p>x</p>"},
			want: AcceptHTTP, tag: "forced_http",
		},
		{
			name: "render browser",
			in:   Input{Render: "browser", StatusCode: 200, Body: longParagraph},
			want: UseBrowser, tag: "browser_option_required",
		},
		{
			name: "wait for",
			in:   Input{WaitFor: 1, StatusCode: 200, Body: longParagraph},
			want: UseBrowser, tag: "browser_option_required",
		},
		{
			name: "screenshot",
			in:   Input{Screenshot: true, StatusCode: 200, Body: longParagraph},
			want: UseBrowser, tag: "browser_option_required",
		},
		{
			name: "mobile",
			in:   Input{Mobile: true, StatusCode: 200, Body: longParagraph},
			want: UseBrowser, tag: "browser_option_required",
		},
		{
			name: "actions",
			in:   Input{Actions: true, StatusCode: 200, Body: longParagraph},
			want: UseBrowser, tag: "browser_option_required",
		},
		{
			name: "browser option beats non html content",
			in:   Input{Render: "browser", ContentType: "application/json", StatusCode: 200, Body: "{}"},
			want: UseBrowser, tag: "browser_option_required",
		},
		{
			name: "json is non html",
			in:   Input{ContentType: "application/json", StatusCode: 200, Body: ""},
			want: AcceptHTTP, tag: "non_html_content",
		},
		{
			name: "rss is non html",
			in:   Input{ContentType: "application/rss+xml", StatusCode: 200, Body: ""},
			want: AcceptHTTP, tag: "non_html_content",
		},
		{
			name: "text plain is non html",
			in:   Input{ContentType: "text/plain; charset=utf-8", StatusCode: 200, Body: ""},
			want: AcceptHTTP, tag: "non_html_content",
		},
		{
			name: "pdf is non html",
			in:   Input{ContentType: "application/pdf", StatusCode: 200, Body: ""},
			want: AcceptHTTP, tag: "non_html_content",
		},
		{
			name: "unparseable content type is non html",
			in:   Input{ContentType: "text", StatusCode: 200, Body: ""},
			want: AcceptHTTP, tag: "non_html_content",
		},
		{
			name: "non html ignores challenge",
			in:   Input{ContentType: "application/json", StatusCode: 403, Header: cloudflareHeader, Body: "{}"},
			want: AcceptHTTP, tag: "non_html_content",
		},
		{
			name: "xhtml is html",
			in:   Input{ContentType: "application/xhtml+xml", StatusCode: 200, Body: ""},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "empty content type is html",
			in:   Input{StatusCode: 200, Body: ""},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "cloudflare header on 200",
			in:   Input{StatusCode: 200, Header: cloudflareHeader, Body: longParagraph},
			want: UseBrowser, tag: "challenge_detected",
		},
		{
			name: "datadome on 403",
			in:   Input{StatusCode: 403, Body: "<script src='https://ct.captcha-delivery.com/c.js'></script>"},
			want: UseBrowser, tag: "challenge_detected",
		},
		{
			name: "wait interstitial with an external script",
			in:   Input{StatusCode: 200, ContentType: "text/html", Body: waitInterstitial},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "wait interstitial with inline script only",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Please wait...</p><script>document.cookie="ok=1";location.reload();</script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "wait message with only json-ld script stays static",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Please wait...</p><script type="application/ld+json">{"@type":"WebPage"}</script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "wait interstitial with nbsp entity",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Please&nbsp;wait...</p><script src="/app.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "wait interstitial with inline comment",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Please<!-- x --> wait...</p><script src="/app.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "wait interstitial split across inline elements",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p><span>Please</span> wait...</p><script src="/app.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "wait interstitial with block element before loading",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><h1>App</h1><p>Loading...</p><script src="/app.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "wait interstitial on 302 escalates",
			in: Input{StatusCode: 302, ContentType: "text/html",
				Body: `<body><p>Please wait...</p><script src="/app.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "wait message on 404 stub does not escalate",
			in: Input{StatusCode: 404, ContentType: "text/html",
				Body: `<body><p>Error loading page</p><script src="/app.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "wait message on 500 stub does not escalate",
			in: Input{StatusCode: 500, ContentType: "text/html",
				Body: `<body><p>Please wait while we recover.</p><script src="/app.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "downloading does not match loading",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Downloading file...</p><script src="/app.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "uploading does not match loading",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Uploading file...</p><script src="/app.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "overloading does not match loading",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Overloading basics</p><script src="/app.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "reloading does not match loading",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Reloading notes</p><script src="/app.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "downloading split across inline span does not match loading",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Down<span>loading</span>...</p><script src="/app.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "loading after downloading still matches at word boundary",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Downloading... Loading...</p><script src="/app.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "loading message with an external script",
			in:   Input{StatusCode: 200, ContentType: "text/html", Body: `<body><p>Loading…</p><script src="/app.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "wait message without a script is static",
			in:   Input{StatusCode: 200, ContentType: "text/html", Body: `<body><p>Please wait for the next train.</p></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "wait message only from an analytics script is static",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Please wait.</p><script src="https://www.googletagmanager.com/gtag/js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "loading inside a long article is static",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><p>Loading the dishwasher is easy.</p>` + longParagraph + `<script src="/app.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "wait message in page chrome does not count",
			in: Input{StatusCode: 200, ContentType: "text/html",
				Body: `<body><nav>Loading menu</nav><p>Short note.</p><script src="/app.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "reddit script check on 200",
			in:   Input{StatusCode: 200, ContentType: "text/html", Body: redditScriptCheck},
			want: UseBrowser, tag: "challenge_detected",
		},
		{
			name: "challenge beats meta refresh",
			in:   Input{StatusCode: 200, Body: `<meta http-equiv="refresh" content="0;url=/x"><title>Just a moment...</title>`},
			want: UseBrowser, tag: "challenge_detected",
		},
		{
			name: "meta refresh with url",
			in:   Input{StatusCode: 200, ContentType: "text/html", Body: `<meta HTTP-EQUIV="REFRESH" content="0; URL=/next">` + longParagraph},
			want: UseBrowser, tag: "meta_refresh",
		},
		{
			name: "meta refresh without url",
			in:   Input{StatusCode: 200, Body: `<meta http-equiv="refresh" content="5">` + longParagraph},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "meta content without refresh",
			in:   Input{StatusCode: 200, Body: `<meta name="description" content="url=/x">` + longParagraph},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "spa shell via noscript message",
			in:   Input{StatusCode: 200, Body: `<body><noscript>Please enable JavaScript to view this site.</noscript></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "spa shell via noscript requires javascript",
			in:   Input{StatusCode: 200, Body: `<noscript>This app REQUIRES JAVASCRIPT.</noscript>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "spa shell via empty root and big inline script",
			in:   Input{StatusCode: 200, Body: `<body><div id="root"></div>` + bigScript(10241) + `</body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "short page built from an inline data script is script data",
			in: Input{StatusCode: 200, Body: `<body><h1><a href="/">Sayings</a></h1><a href="/login">Login</a>` +
				`<script>var data = [` + strings.Repeat(`{"text":"a saying","author":{"name":"someone"},"tags":["x"]},`, 40) +
				`]; for (var i in data) { document.write("<div class='quote'>" + data[i].text + "</div>"); }</script>` +
				`<a href="/page/2/">Next</a></body>`},
			want: UseBrowser, tag: "script_data",
		},
		{
			name: "data script at the byte threshold is script data",
			in:   Input{StatusCode: 200, Body: `<body><p>Sayings</p>` + bigScript(2048) + `</body>`},
			want: UseBrowser, tag: "script_data",
		},
		{
			name: "data script just under the byte threshold is static",
			in:   Input{StatusCode: 200, Body: `<body><p>Sayings</p>` + bigScript(2047) + `</body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "large json-ld block on a short page is static",
			in: Input{StatusCode: 200, Body: `<head><script type="Application/LD+JSON; charset=utf-8">` + strings.Repeat("a", 8000) +
				`</script></head><body><p>Contact us at the harbour office.</p></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "server-rendered article with a big analytics snippet is static",
			in:   Input{StatusCode: 200, Body: `<body><article><p>` + strings.Repeat("The keeper wrote the weather twice a day. ", 10) + `</p></article>` + bigScript(20000) + `</body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "docs page with an inline search index is static",
			in: Input{StatusCode: 200, Body: `<body><main><h1>Configuring retries</h1><p>` + strings.Repeat("Set the attempt limit before the first request. ", 8) +
				`</p></main><script>window.searchIndex = {` + strings.Repeat(`"page":"guide",`, 4000) + `};</script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "empty root and script weight at threshold is not spa",
			in:   Input{StatusCode: 200, Body: `<body><div id="root"></div>` + bigScript(10240) + `</body>`},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "spa shell via empty next with three external scripts",
			in: Input{StatusCode: 200, Body: `<body><div id="__next"></div>` +
				`<script src="/a.js"></script><script src="/b.js"></script><script src="/c.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "one external script on empty next is spa shell",
			in: Input{StatusCode: 200, Body: `<body><div id="__next"></div>` +
				`<script src="/a.js"></script>Loading</body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "create react app shell",
			in: Input{StatusCode: 200, Body: `<!DOCTYPE html><html><head><title>App</title></head><body>` +
				`<noscript>You need to enable JavaScript to run this app.</noscript><div id="root"></div>` +
				`<script src="/static/js/main.chunk.js"></script></body></html>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "next client rendered shell",
			in: Input{StatusCode: 200, Body: `<body><div id="__next"></div>` +
				`<script src="/_next/static/chunks/main.js" async></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "vite shell with one module script",
			in: Input{StatusCode: 200, Body: `<body><div id="app"></div>` +
				`<script type="module" src="/src/main.ts"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "nuxt shell with one module script",
			in: Input{StatusCode: 200, Body: `<body><div id="__nuxt"></div>` +
				`<script type="module" src="/_nuxt/entry.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "nuxt shell with two module scripts",
			in: Input{StatusCode: 200, Body: `<body><div id="__nuxt"></div>` +
				`<script type="module" src="/_nuxt/entry.js"></script><script src="/_nuxt/chunk.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "angular shell with app-root and external scripts",
			in: Input{StatusCode: 200, Body: `<body><app-root></app-root>` +
				`<script src="runtime.js"></script><script src="main.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "empty app div without scripts and with little text is static",
			in:   Input{StatusCode: 200, Body: `<body><div id="app"></div><p>Short note.</p></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "upper case ROOT id is not a spa root",
			in: Input{StatusCode: 200, Body: `<body><div id="ROOT"></div><p>Short page.</p>` +
				`<script src="/a.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "noscript message on short blog post is static",
			in: Input{StatusCode: 200, Body: `<body><p>` + strings.Repeat("a", 60) + `</p>` +
				`<noscript>Please enable JavaScript to view the comments.</noscript></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "noscript message with 40 visible runes is static",
			in: Input{StatusCode: 200, Body: `<body><p>` + strings.Repeat("a", 40) + `</p>` +
				`<noscript>Please enable JavaScript.</noscript></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "noscript message with 39 visible runes is spa shell",
			in: Input{StatusCode: 200, Body: `<body><p>` + strings.Repeat("a", 39) + `</p>` +
				`<noscript>Please enable JavaScript.</noscript></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "meta refresh spec form",
			in:   Input{StatusCode: 200, Body: `<meta http-equiv="refresh" content="0; /next">` + longParagraph},
			want: UseBrowser, tag: "meta_refresh",
		},
		{
			name: "meta refresh with empty url is static",
			in:   Input{StatusCode: 200, Body: `<meta http-equiv="refresh" content="0; url=">` + longParagraph},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "meta refresh with repeated delay is static",
			in:   Input{StatusCode: 200, Body: `<meta http-equiv="refresh" content="5; 5">` + longParagraph},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "ordinary 200 page with cloudflare JSD loader is static",
			in: Input{StatusCode: 200, Body: `<script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script>` +
				longParagraph},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "403 page with cloudflare JSD loader is challenge",
			in:   Input{StatusCode: 403, Body: `<script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script>`},
			want: UseBrowser, tag: "challenge_detected",
		},
		{
			name: "malformed html content type with challenge body escalates",
			in:   Input{StatusCode: 200, ContentType: "text/html, text/html", Body: `<title>Just a moment...</title>`},
			want: UseBrowser, tag: "challenge_detected",
		},
		{
			name: "malformed html content type counts as html",
			in:   Input{StatusCode: 200, ContentType: "text/html, text/html", Body: ""},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "malformed content type with non html leading token",
			in:   Input{StatusCode: 200, ContentType: "application/json, text/html", Body: ""},
			want: AcceptHTTP, tag: "non_html_content",
		},
		{
			name: "non empty root is not spa",
			in: Input{StatusCode: 200, Body: `<body><div id="app">Hello</div>` +
				`<script src="/a.js"></script><script src="/b.js"></script><script src="/c.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "empty root with long visible text is not spa",
			in:   Input{StatusCode: 200, Body: `<body><div id="root"></div>` + bigScript(20000) + longParagraph + `</body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "short real static page",
			in:   Input{StatusCode: 200, Body: `<html><head><title>Hi</title></head><body><h1>Hello</h1><p>A short real page.</p></body></html>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "long static page",
			in:   Input{StatusCode: 200, Body: `<html><body>` + longParagraph + `</body></html>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "empty body on 200",
			in:   Input{StatusCode: 200, Body: ""},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "whitespace and entities only on 200",
			in:   Input{StatusCode: 200, Body: "<body><p>&nbsp; &#160;\n\t</p></body>"},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "empty body on 404 is static",
			in:   Input{StatusCode: 404, Body: ""},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "empty body on 503 is static",
			in:   Input{StatusCode: 503, Body: ""},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "title and style text are not visible",
			in: Input{StatusCode: 200, Body: `<html><head><title>` + strings.Repeat("title words ", 40) +
				`</title><style>` + strings.Repeat("a{}", 100) + `</style></head><body><template>` +
				strings.Repeat("tpl ", 100) + `</template></body></html>`},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "head text without body counts as visible",
			in:   Input{StatusCode: 200, Body: `<html><head><title>T</title></head>Plain text outside body</html>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "malformed markup with visible text",
			in:   Input{StatusCode: 200, Body: `<<<>>> </div></p>text <div id="root`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "malformed markup with no text",
			in:   Input{StatusCode: 200, Body: `</><!-- open <div`},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "oversized comment before visible text is static",
			in: Input{StatusCode: 200, Body: `<!--` + strings.Repeat("c", 300<<10) + `-->` +
				strings.Repeat("lorem ipsum ", 84)},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "oversized script comment before visible text is static",
			in: Input{StatusCode: 200, Body: `<script>/*` + strings.Repeat("c", 300<<10) + `*/</script>` +
				strings.Repeat("lorem ipsum ", 84)},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "root open at truncation is not empty",
			in:   Input{StatusCode: 200, Body: `<div id="root"><!--` + strings.Repeat("c", 300<<10) + `-->`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "empty closed root and external script before oversized token is spa",
			in: Input{StatusCode: 200, Body: `<body><div id="root"></div><script src="/app.js"></script>` +
				`<!--` + strings.Repeat("c", 300<<10) + `-->`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "void element with root id is not spa root",
			in: Input{StatusCode: 200, Body: `<p><img id=root src=x.png></p>Short text` +
				`<script src="/a.js"></script>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "template with root and script is not spa",
			in:   Input{StatusCode: 200, Body: `<template><div id=app></div></template><script src="/a.js"></script>`},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "gtag script on 34 character contact page is static",
			in: Input{StatusCode: 200, Body: `<body><p>Write to info@example.com for help now!</p>` +
				`<div id="app"></div><script src="https://www.googletagmanager.com/gtag/js?id=G-X"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "non-analytics script on 34 character contact page is spa shell",
			in: Input{StatusCode: 200, Body: `<body><p>Write to info@example.com for help now!</p>` +
				`<div id="app"></div><script src="/static/app.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "text html with parameter and no semicolon is html",
			in:   Input{StatusCode: 403, ContentType: "text/html charset=utf-8", Body: `<title>Just a moment...</title>`},
			want: UseBrowser, tag: "challenge_detected",
		},
		{
			name: "empty main with large header and nav chrome escalates as spa shell",
			in: Input{StatusCode: 200, Body: `<body><header><nav>` + strings.Repeat(`<a href="/doc">Reference Section</a> `, 25) +
				`</nav></header><main role="main"></main><script type="module" src="/assets/app.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "noscript js message with large nav chrome but empty content escalates",
			in: Input{StatusCode: 200, Body: `<body><noscript>This application requires JavaScript to run.</noscript>` +
				`<header><nav>` + strings.Repeat(`<a href="/sec">Navigation Item</a> `, 10) + `</nav></header>` +
				`<div class="workspace"></div></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
		{
			name: "chrome-only 200 page with external app script escalates as empty content",
			in: Input{StatusCode: 200, Body: `<body><header><nav>` + strings.Repeat(`<a href="/ex">Example Link</a> `, 25) +
				`</nav></header><div id="gallery"></div><script src="/index.js"></script></body>`},
			want: UseBrowser, tag: "empty_content",
		},
		{
			name: "chrome-only 200 page without scripts stays static",
			in: Input{StatusCode: 200, Body: `<body><header><nav>` + strings.Repeat(`<a href="/ex">Example Link</a> `, 25) +
				`</nav></header></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "chrome-only 404 page with scripts stays static",
			in: Input{StatusCode: 404, Body: `<body><header><nav>` + strings.Repeat(`<a href="/ex">Example Link</a> `, 25) +
				`</nav></header><script src="/index.js"></script></body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "short content shell with footer chrome, external script, and inline loader escalates as script data",
			in: Input{StatusCode: 200, Body: `<body><h1>Listings</h1><a href="/login">Login</a><div class="items"></div><div>Loading...</div>` +
				`<script src="/static/lib.js"></script>` + bigScript(700) +
				`<footer>` + strings.Repeat("Footer colophon text and copyright notice. ", 6) + `</footer></body>`},
			want: UseBrowser, tag: "script_data",
		},
		{
			name: "page with 40 non-chrome runes, external script, and 700-byte inline script stays static",
			in: Input{StatusCode: 200, Body: `<body><p>` + strings.Repeat("a", 40) + `</p>` +
				`<script src="/static/lib.js"></script>` + bigScript(700) + `</body>`},
			want: AcceptHTTP, tag: "static_sufficient",
		},
		{
			name: "hidden menu and select options do not mask an empty spa root",
			in: Input{StatusCode: 200, Body: `<body><div hidden>` + strings.Repeat("Hidden menu entry ", 30) + `</div>` +
				`<select>` + strings.Repeat("<option>Region Option</option>", 30) + `</select>` +
				`<div id="root"></div><script src="/bundle.js"></script></body>`},
			want: UseBrowser, tag: "spa_shell",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Classify(tt.in)
			if got.Action != tt.want || got.Reason != tt.tag {
				t.Fatalf("Classify() = {%d %q}, want {%d %q}", got.Action, got.Reason, tt.want, tt.tag)
			}
		})
	}
}

func TestLeadingMediaType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, want string
	}{
		{"", ""},
		{"   ", ""},
		{"text/html", "text/html"},
		{"TEXT/HTML; charset=utf-8", "text/html"},
		{"  text/html charset=utf-8", "text/html"},
		{"text/html, text/html", "text/html"},
		{"text/plain\tcharset=utf-8", "text/plain"},
		{"Application/XHTML+XML;charset=UTF-8", "application/xhtml+xml"},
	}
	for _, tt := range tests {
		if got := LeadingMediaType(tt.in); got != tt.want {
			t.Errorf("LeadingMediaType(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// FuzzClassify feeds arbitrary Tier 1 responses to Classify and DetectChallenge. Every body comes from an untrusted
// site: the classifier must not panic, must give one of the documented reasons, and must give the same answer twice.
func FuzzClassify(f *testing.F) {
	f.Add(200, "text/html", longParagraph)
	f.Add(200, "text/html; charset=utf-8", `<div id="root"></div><script src="/app.js"></script>`)
	f.Add(403, "text/html", `<script src="https://ct.captcha-delivery.com/c.js"></script>`)
	f.Add(200, "", redditScriptCheck)
	f.Add(200, "text/html", redditCaptchaPage)
	f.Add(200, "text/html", `<meta http-equiv="refresh" content="0;url=/x"><title>Just a moment...</title>`)
	f.Add(200, "text/html", "<title"+strings.Repeat("<", 300000))
	f.Add(503, "application/json", `{"a":1}`)
	f.Add(200, "text/html", `<noscript>Please enable JavaScript</noscript><main hidden></main><script>`+strings.Repeat("x", 600)+`</script>`)
	known := map[string]bool{
		reasonForcedHTTP: true, reasonBrowserOptionRequired: true, reasonNonHTMLContent: true, reasonChallengeDetected: true,
		reasonMetaRefresh: true, reasonSPAShell: true, reasonScriptData: true, reasonEmptyContent: true,
		reasonStaticSufficient: true,
	}
	f.Fuzz(func(t *testing.T, status int, contentType, body string) {
		in := Input{StatusCode: status, ContentType: contentType, Body: body}
		got := Classify(in)
		if !known[got.Reason] {
			t.Fatalf("Classify reason %q is not a documented tag", got.Reason)
		}
		if again := Classify(in); again != got {
			t.Fatalf("Classify is not deterministic: %+v then %+v", got, again)
		}
		blocked, vendor := DetectChallenge(status, nil, body)
		if blocked != (vendor != "") {
			t.Fatalf("DetectChallenge = %t, %q: a vendor is set exactly when blocked", blocked, vendor)
		}
		strongBlocked, strongVendor := DetectStrongChallenge(status, nil, body)
		if strongBlocked != (strongVendor != "") {
			t.Fatalf("DetectStrongChallenge = %t, %q: a vendor is set exactly when blocked", strongBlocked, strongVendor)
		}
		if strongBlocked && (!blocked || vendor != strongVendor) {
			t.Fatalf("DetectStrongChallenge = (%t, %q) but DetectChallenge = (%t, %q)", strongBlocked, strongVendor, blocked, vendor)
		}
	})
}
