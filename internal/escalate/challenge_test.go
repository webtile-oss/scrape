package escalate

import (
	"net/http"
	"strings"
	"testing"
)

// redditScriptCheck is the shape of Reddit's script check interstitial: a page titled "Reddit" whose script fills a
// hidden form with a solution and submits it.
const redditScriptCheck = `<!DOCTYPE html><html lang="en"><head><title>Reddit</title>
<script>document.addEventListener("DOMContentLoaded",function(){document.forms[0].requestSubmit()});</script></head>
<body><main><div class="logo"><svg viewBox="0 0 1 1"></svg></div></main>
<form hidden method="GET" action="/r/examplesub/comments/abc123/thread/">
<input type="hidden" name="solution" /><input type="hidden" name="js_challenge" value="1"/>
<input type="hidden" name="jsc_token" value="0123abcd"/></form></body></html>`

// redditCaptchaPage is the shape of Reddit's CAPTCHA page.
const redditCaptchaPage = `<!DOCTYPE html><html><head><title>Reddit - Prove your humanity</title>
<script src="https://www.google.com/recaptcha/api.js"></script></head>
<body><h1>Prove your humanity</h1><p>Complete the challenge below and let us know you are a real person.</p>
<form method="POST"><div class="g-recaptcha"></div><textarea name="g-recaptcha-response"></textarea></form></body></html>`

func TestDetectChallenge(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		status      int
		header      http.Header
		body        string
		wantBlocked bool
		wantVendor  string
	}{
		{
			name:        "cloudflare mitigated header on 200",
			status:      200,
			header:      http.Header{"Cf-Mitigated": {"challenge"}},
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "cloudflare header with non canonical key and value case",
			status:      200,
			header:      http.Header{"cf-mitigated": {"CHALLENGE"}},
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "cloudflare header with other value",
			status:      200,
			header:      http.Header{"Cf-Mitigated": {"managed"}},
			wantBlocked: false,
		},
		{
			name:        "cloudflare JSD loader on ordinary 200 is not a challenge",
			status:      200,
			body:        `<script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script>`,
			wantBlocked: false,
		},
		{
			name:        "cloudflare JSD loader on 403 is a challenge",
			status:      403,
			body:        `<script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script>`,
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "cloudflare challenge platform on 403",
			status:      403,
			body:        `<script src="/CDN-CGI/challenge-platform/x.js"></script>`,
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "cloudflare challenge platform on 429",
			status:      429,
			body:        `/cdn-cgi/challenge-platform`,
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "cloudflare challenge platform on 503",
			status:      503,
			body:        `/cdn-cgi/challenge-platform`,
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "cloudflare challenge platform on 404 is not a challenge",
			status:      404,
			body:        `/cdn-cgi/challenge-platform`,
			wantBlocked: false,
		},
		{
			name:        "just a moment title on 200",
			status:      200,
			body:        `<html><head><title>Just a moment...</title></head></html>`,
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "just a moment title with surrounding whitespace",
			status:      200,
			body:        "<title>\n  Just a moment...  </title>",
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "just a moment title without dots is not a challenge",
			status:      200,
			body:        `<title>Just a moment</title>`,
			wantBlocked: false,
		},
		{
			name:        "just a moment text outside title is not a challenge",
			status:      200,
			body:        `<p>Just a moment...</p>`,
			wantBlocked: false,
		},
		{
			name:        "reddit script check on 200",
			status:      200,
			body:        redditScriptCheck,
			wantBlocked: true, wantVendor: "reddit",
		},
		{
			name:        "reddit captcha page on 200",
			status:      200,
			body:        redditCaptchaPage,
			wantBlocked: true, wantVendor: "reddit",
		},
		{
			name:        "reddit title without the script check form is not a challenge",
			status:      200,
			body:        `<html><head><title>Reddit</title></head><body><p>The front page of the internet.</p></body></html>`,
			wantBlocked: false,
		},
		{
			name:   "thread that quotes the script check form is not a challenge",
			status: 200,
			body: `<html><head><title>What is jsc_token? : r/webdev</title></head><body><pre>&lt;input name="js_challenge"&gt;` +
				`&lt;input name="jsc_token"&gt;</pre></body></html>`,
			wantBlocked: false,
		},
		{
			name:        "thread titled prove your humanity is not a challenge",
			status:      200,
			body:        `<html><head><title>Prove your humanity : r/CasualConversation</title></head><body><p>A story.</p></body></html>`,
			wantBlocked: false,
		},
		{
			name:        "strong marker beats vendor marker",
			status:      403,
			header:      http.Header{"X-Datadome": {"1"}},
			body:        `/cdn-cgi/challenge-platform captcha-delivery.com`,
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "status 600 is outside range",
			status:      600,
			header:      http.Header{"Cf-Mitigated": {"challenge"}},
			wantBlocked: false,
		},
		{
			name:        "status 199 is outside range",
			status:      199,
			body:        `/cdn-cgi/challenge-platform`,
			wantBlocked: false,
		},
		{
			name:        "datadome body marker on 403",
			status:      403,
			body:        `<script src="https://ct.captcha-delivery.com/c.js">`,
			wantBlocked: true, wantVendor: "datadome",
		},
		{
			name:        "datadome header on 429",
			status:      429,
			header:      http.Header{"X-Datadome": {"protected"}},
			wantBlocked: true, wantVendor: "datadome",
		},
		{
			name:        "datadome header key lower case on 503",
			status:      503,
			header:      http.Header{"x-datadome": {"protected"}},
			wantBlocked: true, wantVendor: "datadome",
		},
		{
			name:        "datadome body marker on 200 is not a challenge",
			status:      200,
			body:        `captcha-delivery.com`,
			wantBlocked: false,
		},
		{
			name:        "datadome header on 200 is not a challenge",
			status:      200,
			header:      http.Header{"X-Datadome": {"1"}},
			wantBlocked: false,
		},
		{
			name:        "perimeterx px-captcha on 403",
			status:      403,
			body:        `<div id="px-captcha"></div>`,
			wantBlocked: true, wantVendor: "perimeterx",
		},
		{
			name:        "perimeterx name on 429",
			status:      429,
			body:        `<script src="https://client.PerimeterX.net/x.js">`,
			wantBlocked: true, wantVendor: "perimeterx",
		},
		{
			name:        "perimeterx path marker on 503",
			status:      503,
			body:        `<script src="/_px/init.js">`,
			wantBlocked: true, wantVendor: "perimeterx",
		},
		{
			name:        "perimeterx marker on 200 is not a challenge",
			status:      200,
			body:        `<div id="px-captcha"></div>`,
			wantBlocked: false,
		},
		{
			name:        "akamai edgesuite on 403",
			status:      403,
			body:        `<a href="https://errors.edgesuite.net/18.abc">`,
			wantBlocked: true, wantVendor: "akamai",
		},
		{
			name:        "akamai reference and access denied on 403",
			status:      403,
			body:        `<h1>Access Denied</h1><p>Reference #18.4f2a1 </p>`,
			wantBlocked: true, wantVendor: "akamai",
		},
		{
			name:        "akamai reference alone is not a challenge",
			status:      403,
			body:        `<p>Reference #18.4f2a1</p>`,
			wantBlocked: false,
		},
		{
			name:        "akamai marker on 200 is not a challenge",
			status:      200,
			body:        `errors.edgesuite.net Reference # Access Denied`,
			wantBlocked: false,
		},
		{
			name:        "plain 503 error page is not a challenge",
			status:      503,
			body:        `<html><body><h1>Service Unavailable</h1><p>Try again later.</p></body></html>`,
			wantBlocked: false,
		},
		{
			name:        "plain 403 page is not a challenge",
			status:      403,
			body:        `<h1>Forbidden</h1>`,
			wantBlocked: false,
		},
		{
			name:        "plain 429 page is not a challenge",
			status:      429,
			header:      http.Header{"Retry-After": {"30"}},
			body:        `Too many requests`,
			wantBlocked: false,
		},
		{
			name:        "marker after the scan limit is ignored",
			status:      200,
			body:        strings.Repeat("x", challengeScanLimit) + `/cdn-cgi/challenge-platform`,
			wantBlocked: false,
		},
		{
			name:        "marker at the end of the scan window is found",
			status:      403,
			body:        strings.Repeat("x", challengeScanLimit-len(`captcha-delivery.com`)) + `captcha-delivery.com`,
			wantBlocked: true, wantVendor: "datadome",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			blocked, vendor := DetectChallenge(tt.status, tt.header, tt.body)
			if blocked != tt.wantBlocked || vendor != tt.wantVendor {
				t.Fatalf("DetectChallenge() = (%t, %q), want (%t, %q)", blocked, vendor, tt.wantBlocked, tt.wantVendor)
			}
		})
	}
}
