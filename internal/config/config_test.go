package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeEnv returns a getenv function backed by vars.
func fakeEnv(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

// withDefaults returns Defaults with mutate applied.
func withDefaults(mutate func(*Config)) Config {
	c := Defaults()
	mutate(&c)
	return c
}

func TestDefaults(t *testing.T) {
	t.Parallel()

	want := Config{
		MaxBodyMB:        15,
		TLSProfile:       "chrome",
		DNSCache:         512,
		AllowPrivate:     false,
		LogLevel:         "info",
		MaxHTTP:          32,
		MaxBrowser:       0,
		MaxPerHost:       4,
		BrowserBin:       "",
		BrowserIdle:      90 * time.Second,
		BrowserNoSandbox: false,
		GoMemLimit:       512 << 20,
		MinFreeRAMMB:     512,
		BodyBudgetMB:     128,
		MaxExtract:       0,
		Egress:           EgressDirect,
		WGConfig:         DefaultWGConfigPath(),
	}
	if got := Defaults(); got != want {
		t.Fatalf("Defaults() = %+v, want %+v", got, want)
	}
	if err := Defaults().Validate(); err != nil {
		t.Fatalf("Defaults().Validate() = %v, want nil", err)
	}
	if wantDir, err := os.UserConfigDir(); err == nil {
		wantPath := filepath.Join(wantDir, "webtile", "scrape", "wg.conf")
		if got := DefaultWGConfigPath(); got != wantPath {
			t.Fatalf("DefaultWGConfigPath() = %q, want %q", got, wantPath)
		}
	}
}

func TestFromEnv(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		env     map[string]string
		want    Config
		wantErr bool
	}{
		{
			name: "no variables keeps defaults",
			env:  nil,
			want: Defaults(),
		},
		{
			name: "empty values count as unset",
			env: map[string]string{
				envMaxBodyMB:        "",
				envTLSProfile:       "",
				envDNSCache:         "",
				envAllowPrivate:     "",
				envLogLevel:         "",
				envMaxHTTP:          "",
				envMaxBrowser:       "",
				envMaxPerHost:       "",
				envBrowserBin:       "",
				envBrowserIdle:      "",
				envBrowserNoSandbox: "",
				envGoMemLimit:       "",
				envMinFreeRAMMB:     "",
				envEgress:           "",
				envWGConfig:         "",
				envUpdateCheck:      "",
			},
			want: Defaults(),
		},
		{
			name: "every original variable overrides its default",
			env: map[string]string{
				envMaxBodyMB:    "32",
				envTLSProfile:   "firefox",
				envDNSCache:     "0",
				envAllowPrivate: "true",
				envLogLevel:     "debug",
			},
			want: withDefaults(func(c *Config) {
				c.MaxBodyMB = 32
				c.TLSProfile = "firefox"
				c.DNSCache = 0
				c.AllowPrivate = true
				c.LogLevel = "debug"
			}),
		},
		{
			name: "every new variable overrides its default",
			env: map[string]string{
				envMaxHTTP:          "64",
				envMaxBrowser:       "3",
				envMaxPerHost:       "8",
				envBrowserBin:       "/opt/chrome/chrome",
				envBrowserIdle:      "2m30s",
				envBrowserNoSandbox: "1",
				envGoMemLimit:       "256MiB",
				envMinFreeRAMMB:     "1024",
				envEgress:           "wireguard",
				envWGConfig:         "/etc/webtile/scrape/wg.conf",
				envUpdateCheck:      "on",
			},
			want: withDefaults(func(c *Config) {
				c.MaxHTTP = 64
				c.MaxBrowser = 3
				c.MaxPerHost = 8
				c.BrowserBin = "/opt/chrome/chrome"
				c.BrowserIdle = 150 * time.Second
				c.BrowserNoSandbox = true
				c.GoMemLimit = 256 << 20
				c.GoMemLimitExplicit = true
				c.MinFreeRAMMB = 1024
				c.Egress = "wireguard"
				c.WGConfig = "/etc/webtile/scrape/wg.conf"
				c.UpdateCheck = "on"
			}),
		},
		{
			name: "update check off overrides the setting file",
			env:  map[string]string{envUpdateCheck: "off"},
			want: withDefaults(func(c *Config) { c.UpdateCheck = "off" }),
		},
		{
			name: "memory limit variable alone is explicit",
			env:  map[string]string{envGoMemLimit: "64MiB"},
			want: withDefaults(func(c *Config) {
				c.GoMemLimit = 64 << 20
				c.GoMemLimitExplicit = true
			}),
		},
		{
			name: "std TLS profile is accepted",
			env:  map[string]string{envTLSProfile: "std"},
			want: withDefaults(func(c *Config) { c.TLSProfile = "std" }),
		},
		{name: "non-numeric max body is rejected", env: map[string]string{envMaxBodyMB: "big"}, wantErr: true},
		{name: "unparseable allow private is rejected", env: map[string]string{envAllowPrivate: "maybe"}, wantErr: true},
		{name: "non-numeric max HTTP is rejected", env: map[string]string{envMaxHTTP: "many"}, wantErr: true},
		{name: "non-numeric max browser is rejected", env: map[string]string{envMaxBrowser: "auto"}, wantErr: true},
		{name: "non-numeric max per host is rejected", env: map[string]string{envMaxPerHost: "x"}, wantErr: true},
		{name: "unparseable browser idle is rejected", env: map[string]string{envBrowserIdle: "90"}, wantErr: true},
		{name: "unparseable browser no sandbox is rejected", env: map[string]string{envBrowserNoSandbox: "sometimes"}, wantErr: true},
		{name: "unparseable go mem limit is rejected", env: map[string]string{envGoMemLimit: "lots"}, wantErr: true},
		{name: "non-numeric min free RAM is rejected", env: map[string]string{envMinFreeRAMMB: "half"}, wantErr: true},
		{
			name: "out-of-range values parse and are left for Validate",
			env: map[string]string{
				envMaxBodyMB:    "0",
				envTLSProfile:   "opera",
				envDNSCache:     "-1",
				envLogLevel:     "trace",
				envMaxHTTP:      "0",
				envMaxBrowser:   "99",
				envMaxPerHost:   "-2",
				envBrowserIdle:  "1s",
				envGoMemLimit:   "1KiB",
				envMinFreeRAMMB: "70000",
			},
			want: withDefaults(func(c *Config) {
				c.MaxBodyMB = 0
				c.TLSProfile = "opera"
				c.DNSCache = -1
				c.LogLevel = "trace"
				c.MaxHTTP = 0
				c.MaxBrowser = 99
				c.MaxPerHost = -2
				c.BrowserIdle = time.Second
				c.GoMemLimit = 1 << 10
				c.GoMemLimitExplicit = true
				c.MinFreeRAMMB = 70000
			}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := FromEnv(Defaults(), fakeEnv(tt.env))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("FromEnv() = %+v, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("FromEnv() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("FromEnv() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestFromEnvInvalidValueOverriddenByFlag(t *testing.T) {
	t.Parallel()

	got, err := FromEnv(Defaults(), fakeEnv(map[string]string{envLogLevel: "bogus", envMaxBodyMB: "0", envMaxHTTP: "0"}))
	if err != nil {
		t.Fatalf("FromEnv() error = %v, want nil so flags can override invalid values", err)
	}
	got.LogLevel = "info"
	got.MaxBodyMB = 5
	got.MaxHTTP = 32
	if err := got.Validate(); err != nil {
		t.Fatalf("Validate() after flag overrides = %v, want nil", err)
	}
}

func TestFromEnvKeepsBase(t *testing.T) {
	t.Parallel()

	base := Defaults()
	base.MaxBodyMB = 7
	base.MaxPerHost = 9
	got, err := FromEnv(base, fakeEnv(map[string]string{envLogLevel: "warn"}))
	if err != nil {
		t.Fatalf("FromEnv() error = %v", err)
	}
	if got.MaxBodyMB != 7 || got.LogLevel != "warn" || got.MaxPerHost != 9 {
		t.Fatalf("FromEnv() = %+v, want base MaxBodyMB 7, base MaxPerHost 9, and env LogLevel warn", got)
	}
}

func TestParseByteSize(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    int64
		wantErr bool
	}{
		{name: "plain byte count", input: "134217728", want: 134217728},
		{name: "zero is a plain count", input: "0", want: 0},
		{name: "KiB suffix", input: "64KiB", want: 64 << 10},
		{name: "MiB suffix", input: "128MiB", want: 128 << 20},
		{name: "GiB suffix", input: "2GiB", want: 2 << 30},
		{name: "suffix is case-insensitive", input: "512mib", want: 512 << 20},
		{name: "upper-case GiB suffix", input: "1GIB", want: 1 << 30},
		{name: "mixed-case KiB suffix", input: "4kIb", want: 4 << 10},
		{name: "suffix without digits is rejected", input: "MiB", wantErr: true},
		{name: "decimal number is rejected", input: "1.5GiB", wantErr: true},
		{name: "negative number is rejected", input: "-64MiB", wantErr: true},
		{name: "explicit plus sign is rejected", input: "+64MiB", wantErr: true},
		{name: "unsupported unit MB is rejected", input: "128MB", wantErr: true},
		{name: "bare B suffix is rejected", input: "128B", wantErr: true},
		{name: "whitespace is rejected", input: " 128MiB", wantErr: true},
		{name: "empty string is rejected", input: "", wantErr: true},
		{name: "overflowing GiB count is rejected", input: "9999999999999999999GiB", wantErr: true},
		{name: "count above int64 is rejected", input: "9223372036854775808", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseByteSize(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseByteSize(%q) = %d, want error", tt.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseByteSize(%q) error = %v", tt.input, err)
			}
			if got != tt.want {
				t.Fatalf("ParseByteSize(%q) = %d, want %d", tt.input, got, tt.want)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr bool
	}{
		{name: "defaults are valid", mutate: func(*Config) {}},
		{name: "one MiB is the smallest body cap", mutate: func(c *Config) { c.MaxBodyMB = 1 }},
		{name: "1024 MiB is the largest body cap", mutate: func(c *Config) { c.MaxBodyMB = 1024 }},
		{name: "zero body cap is invalid", mutate: func(c *Config) { c.MaxBodyMB = 0 }, wantErr: true},
		{name: "negative body cap is invalid", mutate: func(c *Config) { c.MaxBodyMB = -4 }, wantErr: true},
		{name: "1025 MiB body cap is invalid", mutate: func(c *Config) { c.MaxBodyMB = 1025 }, wantErr: true},
		{name: "a body cap that overflows when shifted is invalid", mutate: func(c *Config) { c.MaxBodyMB = 1 << 43 }, wantErr: true},
		{name: "empty TLS profile is invalid", mutate: func(c *Config) { c.TLSProfile = "" }, wantErr: true},
		{name: "chrome TLS profile is valid", mutate: func(c *Config) { c.TLSProfile = "chrome" }},
		{name: "firefox TLS profile is valid", mutate: func(c *Config) { c.TLSProfile = "firefox" }},
		{name: "std TLS profile is valid", mutate: func(c *Config) { c.TLSProfile = "std" }},
		{name: "uppercase TLS profile is invalid", mutate: func(c *Config) { c.TLSProfile = "Chrome" }, wantErr: true},
		{name: "zero DNS cache is valid", mutate: func(c *Config) { c.DNSCache = 0 }},
		{name: "65536 DNS cache entries is the largest cache", mutate: func(c *Config) { c.DNSCache = 65536 }},
		{name: "negative DNS cache is invalid", mutate: func(c *Config) { c.DNSCache = -1 }, wantErr: true},
		{name: "65537 DNS cache entries is invalid", mutate: func(c *Config) { c.DNSCache = 65537 }, wantErr: true},
		{name: "1e8 DNS cache entries is invalid", mutate: func(c *Config) { c.DNSCache = 100_000_000 }, wantErr: true},
		{name: "warn log level is valid", mutate: func(c *Config) { c.LogLevel = "warn" }},
		{name: "error log level is valid", mutate: func(c *Config) { c.LogLevel = "error" }},
		{name: "empty log level is invalid", mutate: func(c *Config) { c.LogLevel = "" }, wantErr: true},
		{name: "one HTTP slot is the smallest pool", mutate: func(c *Config) { c.MaxHTTP = 1 }},
		{name: "256 HTTP slots is the largest pool", mutate: func(c *Config) { c.MaxHTTP = 256 }},
		{name: "zero HTTP slots is invalid", mutate: func(c *Config) { c.MaxHTTP = 0 }, wantErr: true},
		{name: "257 HTTP slots is invalid", mutate: func(c *Config) { c.MaxHTTP = 257 }, wantErr: true},
		{name: "zero browser tabs means auto and is valid", mutate: func(c *Config) { c.MaxBrowser = 0 }},
		{name: "16 browser tabs is valid", mutate: func(c *Config) { c.MaxBrowser = 16 }},
		{name: "negative browser tabs is invalid", mutate: func(c *Config) { c.MaxBrowser = -1 }, wantErr: true},
		{name: "17 browser tabs is invalid", mutate: func(c *Config) { c.MaxBrowser = 17 }, wantErr: true},
		{name: "one scrape per host is the smallest limit", mutate: func(c *Config) { c.MaxPerHost = 1 }},
		{name: "64 scrapes per host is the largest limit", mutate: func(c *Config) { c.MaxPerHost = 64 }},
		{name: "zero scrapes per host is invalid", mutate: func(c *Config) { c.MaxPerHost = 0 }, wantErr: true},
		{name: "65 scrapes per host is invalid", mutate: func(c *Config) { c.MaxPerHost = 65 }, wantErr: true},
		{name: "empty browser binary means auto and is valid", mutate: func(c *Config) { c.BrowserBin = "" }},
		{name: "explicit browser binary is valid", mutate: func(c *Config) { c.BrowserBin = "/usr/bin/chromium" }},
		{name: "5 s browser idle is the smallest timeout", mutate: func(c *Config) { c.BrowserIdle = 5 * time.Second }},
		{name: "4.9 s browser idle is invalid", mutate: func(c *Config) { c.BrowserIdle = 4900 * time.Millisecond }, wantErr: true},
		{name: "zero browser idle is invalid", mutate: func(c *Config) { c.BrowserIdle = 0 }, wantErr: true},
		{name: "browser no sandbox is valid", mutate: func(c *Config) { c.BrowserNoSandbox = true }},
		{name: "32 MiB is the smallest Go memory limit", mutate: func(c *Config) { c.GoMemLimit = 32 << 20 }},
		{name: "32 MiB minus one byte is an invalid Go memory limit", mutate: func(c *Config) { c.GoMemLimit = 32<<20 - 1 }, wantErr: true},
		{name: "31 MiB Go memory limit is invalid", mutate: func(c *Config) { c.GoMemLimit = 31 << 20 }, wantErr: true},
		{name: "zero Go memory limit is invalid", mutate: func(c *Config) { c.GoMemLimit = 0 }, wantErr: true},
		{name: "16 MB body budget is the smallest", mutate: func(c *Config) { c.BodyBudgetMB = 16 }},
		{name: "15 MB body budget is invalid", mutate: func(c *Config) { c.BodyBudgetMB = 15 }, wantErr: true},
		{name: "4096 MB body budget is the largest", mutate: func(c *Config) { c.BodyBudgetMB = 4096 }},
		{name: "4097 MB body budget is invalid", mutate: func(c *Config) { c.BodyBudgetMB = 4097 }, wantErr: true},
		{name: "zero max extract means automatic and is valid", mutate: func(c *Config) { c.MaxExtract = 0 }},
		{name: "64 concurrent extractions is the largest", mutate: func(c *Config) { c.MaxExtract = 64 }},
		{name: "65 concurrent extractions is invalid", mutate: func(c *Config) { c.MaxExtract = 65 }, wantErr: true},
		{name: "negative max extract is invalid", mutate: func(c *Config) { c.MaxExtract = -1 }, wantErr: true},
		{name: "zero min free RAM is valid", mutate: func(c *Config) { c.MinFreeRAMMB = 0 }},
		{name: "65536 MB min free RAM is valid", mutate: func(c *Config) { c.MinFreeRAMMB = 65536 }},
		{name: "negative min free RAM is invalid", mutate: func(c *Config) { c.MinFreeRAMMB = -1 }, wantErr: true},
		{name: "65537 MB min free RAM is invalid", mutate: func(c *Config) { c.MinFreeRAMMB = 65537 }, wantErr: true},
		{name: "direct egress is valid", mutate: func(c *Config) { c.Egress = EgressDirect }},
		{name: "direct egress allows empty wg config", mutate: func(c *Config) { c.Egress = EgressDirect; c.WGConfig = "" }},
		{name: "wireguard egress with config path is valid", mutate: func(c *Config) { c.Egress = EgressWireGuard; c.WGConfig = "/path/wg.conf" }},
		{name: "wireguard egress with empty config path is invalid", mutate: func(c *Config) { c.Egress = EgressWireGuard; c.WGConfig = "" }, wantErr: true},
		{name: "wireguard egress with whitespace config path is invalid", mutate: func(c *Config) { c.Egress = EgressWireGuard; c.WGConfig = "   " }, wantErr: true},
		{name: "empty egress is invalid", mutate: func(c *Config) { c.Egress = "" }, wantErr: true},
		{name: "unknown egress is invalid", mutate: func(c *Config) { c.Egress = "socks5" }, wantErr: true},
		{name: "uppercase egress is invalid", mutate: func(c *Config) { c.Egress = "WireGuard" }, wantErr: true},
		{name: "empty update check follows the setting file and is valid", mutate: func(c *Config) { c.UpdateCheck = "" }},
		{name: "update check on is valid", mutate: func(c *Config) { c.UpdateCheck = "on" }},
		{name: "update check off is valid", mutate: func(c *Config) { c.UpdateCheck = "off" }},
		{name: "update check yes is invalid", mutate: func(c *Config) { c.UpdateCheck = "yes" }, wantErr: true},
		{name: "update check uppercase ON is invalid", mutate: func(c *Config) { c.UpdateCheck = "ON" }, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := Defaults()
			tt.mutate(&cfg)
			err := cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

// TestFromEnvBodyBudgetAndMaxExtract checks the variables of the resident-body budget and the extraction cap, and that
// an unparseable value is an error.
func TestFromEnvBodyBudgetAndMaxExtract(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		env     map[string]string
		want    Config
		wantErr bool
	}{
		{
			name: "both variables applied",
			env:  map[string]string{envBodyBudgetMB: "256", envMaxExtract: "3"},
			want: func() Config {
				c := Defaults()
				c.BodyBudgetMB, c.MaxExtract = 256, 3
				return c
			}(),
		},
		{name: "unparseable body budget is rejected", env: map[string]string{envBodyBudgetMB: "big"}, wantErr: true},
		{name: "unparseable max extract is rejected", env: map[string]string{envMaxExtract: "many"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := FromEnv(Defaults(), func(key string) string { return tt.env[key] })
			if tt.wantErr {
				if err == nil {
					t.Fatalf("FromEnv() error = nil, want error (cfg %+v)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("FromEnv() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("FromEnv() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
