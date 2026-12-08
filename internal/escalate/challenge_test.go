package escalate

import (
	"net/http"
	"net/url"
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

// dataDome401 is the shape of a DataDome block that answers with 401: a one-line message and the DataDome loader.
const dataDome401 = `<html lang="en"><head><title>news.example</title></head><body style="margin:0">
<p id="cmsg">Please enable JS and disable any ad blocker</p><script data-cfasync="false">var dd={'rt':'i','cid':'AHrl',
'host':'geo.captcha-delivery.com'}</script><script data-cfasync="false" src="https://ct.captcha-delivery.com/i.js"></script>
</body></html>`

// akamaiReference403 is the shape of an Akamai bot block that shows only an apology and the reference ID.
const akamaiReference403 = `<!DOCTYPE html><html lang="en"><head><title>Error Page | Shop</title></head><body><main>
<p class="error-header__headline">SORRY</p><div id="error-info"><p>Something went wrong on our end</p><hr>
<p class="reference-id">0.b797d817.1796735743.8527e56d</p><hr><p>Please go back and try again.</p></div></main>
<script src="/6Cjy-7/rn8JCt/DAuHiu/xIsgNAw-/A/cp9wmXaz3rYr?v=1" defer></script></body></html>`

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
			name:        "datadome block on 401",
			status:      401,
			body:        dataDome401,
			wantBlocked: true, wantVendor: "datadome",
		},
		{
			name:        "akamai reference id on 403",
			status:      403,
			body:        akamaiReference403,
			wantBlocked: true, wantVendor: "akamai",
		},
		{
			name:        "akamai uppercase reference id on 403",
			status:      403,
			body:        `<p>0.B797D817.1796735743.8527E56D</p>`,
			wantBlocked: true, wantVendor: "akamai",
		},
		{
			name:        "akamai short hex suffix on 403",
			status:      403,
			body:        `<p>0.b797d817.1796735743.1a2</p>`,
			wantBlocked: true, wantVendor: "akamai",
		},
		{
			name:        "akamai single hex char suffix on 403",
			status:      403,
			body:        `<p>0.b797d817.1796735743.f</p>`,
			wantBlocked: true, wantVendor: "akamai",
		},
		{
			name:        "akamai epoch starting with 2 on 403",
			status:      403,
			body:        `<p>18.4f2a1102.2000000000.5d2a7b1c</p>`,
			wantBlocked: true, wantVendor: "akamai",
		},
		{
			name:        "akamai unrealistic zero epoch is not a challenge",
			status:      403,
			body:        `<p>0.b797d817.0000000000.8527e56d</p>`,
			wantBlocked: false,
		},
		{
			name:        "akamai suffix longer than 16 hex chars is not a challenge",
			status:      403,
			body:        `<p>0.b797d817.1796735743.0123456789abcdef0</p>`,
			wantBlocked: false,
		},
		{
			name:        "akamai reference id on 200 is not a challenge",
			status:      200,
			body:        akamaiReference403,
			wantBlocked: false,
		},
		{
			name:        "ordinary 401 login page is not a challenge",
			status:      401,
			body:        `<html><head><title>Sign in</title></head><body><h1>Sign in required</h1><form><input name="user"></form></body></html>`,
			wantBlocked: false,
		},
		{
			name:        "ordinary 403 forbidden page is not a challenge",
			status:      403,
			body:        `<html><head><title>403 Forbidden</title></head><body><h1>Forbidden</h1><p>nginx/1.25.3 build 1.2.12345678.1700000000</p></body></html>`,
			wantBlocked: false,
		},
		{
			name:        "version number shaped like a reference id inside a longer token is not a challenge",
			status:      403,
			body:        `<p>build v2.1.0.deadbeef.1700000000.abcd1234.x</p><p>id a18.4f2a1102.1700000000.5d2a7b1c</p>`,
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

func TestDetectStrongChallenge(t *testing.T) {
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
			name:        "cf-mitigated challenge on 429",
			status:      429,
			header:      http.Header{"Cf-Mitigated": {"challenge"}},
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "just a moment title on 429",
			status:      429,
			body:        `<title>Just a moment...</title>`,
			wantBlocked: true, wantVendor: "cloudflare",
		},
		{
			name:        "reddit script check on 200",
			status:      200,
			body:        redditScriptCheck,
			wantBlocked: true, wantVendor: "reddit",
		},
		{
			name:        "reddit captcha on 429",
			status:      429,
			body:        redditCaptchaPage,
			wantBlocked: true, wantVendor: "reddit",
		},
		{
			name:        "cloudflare challenge platform on 429 is weak",
			status:      429,
			body:        `<script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script>`,
			wantBlocked: false,
		},
		{
			name:        "datadome header on 429 is weak",
			status:      429,
			header:      http.Header{"X-Datadome": {"protected"}},
			wantBlocked: false,
		},
		{
			name:        "datadome body on 401 is weak",
			status:      401,
			body:        dataDome401,
			wantBlocked: false,
		},
		{
			name:        "perimeterx on 403 is weak",
			status:      403,
			body:        `<div id="px-captcha"></div>`,
			wantBlocked: false,
		},
		{
			name:        "akamai on 403 is weak",
			status:      403,
			body:        akamaiReference403,
			wantBlocked: false,
		},
		{
			name:        "status outside 200..599 is ignored",
			status:      199,
			header:      http.Header{"Cf-Mitigated": {"challenge"}},
			wantBlocked: false,
		},
		{
			name:        "status 600 is ignored",
			status:      600,
			body:        `<title>Just a moment...</title>`,
			wantBlocked: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			blocked, vendor := DetectStrongChallenge(tt.status, tt.header, tt.body)
			if blocked != tt.wantBlocked || vendor != tt.wantVendor {
				t.Fatalf("DetectStrongChallenge() = (%t, %q), want (%t, %q)", blocked, vendor, tt.wantBlocked, tt.wantVendor)
			}
		})
	}
}

func TestStripChallengeQuery(t *testing.T) {
	t.Parallel()

	tests := []struct{ in, want string }{
		{
			"https://www.reddit.com/r/golang/?solution=d5e5&js_challenge=1&jsc_token=2824&jsc_orig_r=",
			"https://www.reddit.com/r/golang/",
		},
		{
			"https://www.reddit.com/r/golang/?sort=top&solution=1&js_challenge=1&jsc_token=2&t=week",
			"https://www.reddit.com/r/golang/?sort=top&t=week",
		},
		{"https://www.reddit.com/r/golang/?solution=1&sort=top", "https://www.reddit.com/r/golang/?solution=1&sort=top"},
		{
			"https://www.reddit.com/r/golang/?a=1;2&solution=1&js_challenge=1&jsc_token=2&jsc_orig_r=&b=3",
			"https://www.reddit.com/r/golang/?a=1;2&b=3",
		},
		{
			"https://www.reddit.com/r/golang/?bad=%ZZ&js_challenge=1&jsc_token=2&sort=top",
			"https://www.reddit.com/r/golang/?bad=%ZZ&sort=top",
		},
		{
			"https://www.reddit.com/r/golang/?%ZZ=1&solution=x&js_challenge=1&jsc_token=2&q=hello%20world",
			"https://www.reddit.com/r/golang/?%ZZ=1&q=hello%20world",
		},
		{"https://example.com/?js_challenge=1&jsc_token=2", "https://example.com/?js_challenge=1&jsc_token=2"},
		{"https://notreddit.com/?js_challenge=1&jsc_token=2", "https://notreddit.com/?js_challenge=1&jsc_token=2"},
		{"https://www.reddit.com/r/golang/#top", "https://www.reddit.com/r/golang/#top"},
	}
	for _, tt := range tests {
		u, err := url.Parse(tt.in)
		if err != nil {
			t.Fatal(err)
		}
		if got := StripChallengeQuery(u).String(); got != tt.want {
			t.Errorf("StripChallengeQuery(%q) = %q, want %q", tt.in, got, tt.want)
		}
		if u.String() != tt.in {
			t.Errorf("StripChallengeQuery changed its argument to %q", u.String())
		}
	}
	if StripChallengeQuery(nil) != nil {
		t.Error("StripChallengeQuery(nil) != nil")
	}
}
