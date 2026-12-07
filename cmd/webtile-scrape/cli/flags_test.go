package cli

import (
	"flag"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/config"
)

// resolveFlags parses args with the shared flags bound to a fresh FlagSet and resolves them against env.
func resolveFlags(t *testing.T, args []string, env map[string]string) (config.Config, error) {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	g := bindGlobalFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("Parse(%q) error = %v", args, err)
	}
	return g.resolve(fs, func(key string) string { return env[key] })
}

func TestResolveGlobalFlagsDefaults(t *testing.T) {
	t.Parallel()

	got, err := resolveFlags(t, nil, nil)
	if err != nil {
		t.Fatalf("resolve() error = %v", err)
	}
	if got != config.Defaults() {
		t.Fatalf("resolve() = %+v, want Defaults() %+v", got, config.Defaults())
	}
}

func TestResolveGlobalFlagsEnvOverDefaults(t *testing.T) {
	t.Parallel()

	env := map[string]string{
		"WEBTILE_SCRAPE_TLS_PROFILE":        "firefox",
		"WEBTILE_SCRAPE_ALLOW_PRIVATE":      "true",
		"WEBTILE_SCRAPE_MAX_BODY_MB":        "20",
		"WEBTILE_SCRAPE_DNS_CACHE":          "64",
		"WEBTILE_SCRAPE_LOG_LEVEL":          "warn",
		"WEBTILE_SCRAPE_MAX_HTTP":           "16",
		"WEBTILE_SCRAPE_MAX_BROWSER":        "2",
		"WEBTILE_SCRAPE_MAX_PER_HOST":       "6",
		"WEBTILE_SCRAPE_BROWSER_BIN":        "/opt/chromium",
		"WEBTILE_SCRAPE_BROWSER_IDLE":       "2m",
		"WEBTILE_SCRAPE_BROWSER_NO_SANDBOX": "true",
		"WEBTILE_SCRAPE_MIN_FREE_RAM_MB":    "1024",
		"WEBTILE_SCRAPE_GO_MEM_LIMIT":       "256MiB",
		"WEBTILE_SCRAPE_BODY_BUDGET_MB":     "64",
		"WEBTILE_SCRAPE_MAX_EXTRACT":        "2",
		"WEBTILE_SCRAPE_EGRESS":             "wireguard",
		"WEBTILE_SCRAPE_WG_CONFIG":          "/etc/webtile/scrape/wg.conf",
	}
	got, err := resolveFlags(t, nil, env)
	if err != nil {
		t.Fatalf("resolve() error = %v", err)
	}
	want := config.Config{
		MaxBodyMB:        20,
		TLSProfile:       "firefox",
		DNSCache:         64,
		AllowPrivate:     true,
		LogLevel:         "warn",
		MaxHTTP:          16,
		MaxBrowser:       2,
		MaxPerHost:       6,
		BrowserBin:       "/opt/chromium",
		BrowserIdle:      2 * time.Minute,
		BrowserNoSandbox: true,
		GoMemLimit:       256 << 20,
		// WEBTILE_SCRAPE_GO_MEM_LIMIT is set, so the limit is explicit.
		GoMemLimitExplicit: true,
		MinFreeRAMMB:       1024,
		BodyBudgetMB:       64,
		MaxExtract:         2,
		Egress:             "wireguard",
		WGConfig:           "/etc/webtile/scrape/wg.conf",
	}
	if got != want {
		t.Fatalf("resolve() = %+v, want %+v", got, want)
	}
}

func TestResolveGlobalFlagsFlagsOverEnv(t *testing.T) {
	t.Parallel()

	env := map[string]string{
		"WEBTILE_SCRAPE_TLS_PROFILE":     "firefox",
		"WEBTILE_SCRAPE_MAX_HTTP":        "16",
		"WEBTILE_SCRAPE_BROWSER_IDLE":    "2m",
		"WEBTILE_SCRAPE_GO_MEM_LIMIT":    "256MiB",
		"WEBTILE_SCRAPE_MIN_FREE_RAM_MB": "1024",
		"WEBTILE_SCRAPE_EGRESS":          "wireguard",
		"WEBTILE_SCRAPE_WG_CONFIG":       "/env/wg.conf",
	}
	args := []string{
		"--tls-profile", "std",
		"--max-http", "8",
		"--browser-idle", "10s",
		"--go-mem-limit", "64mib",
		"--min-free-ram-mb", "0",
		"--egress", "direct",
		"--wg-config", "/flag/wg.conf",
	}
	got, err := resolveFlags(t, args, env)
	if err != nil {
		t.Fatalf("resolve() error = %v", err)
	}
	if got.TLSProfile != "std" || got.MaxHTTP != 8 || got.BrowserIdle != 10*time.Second || got.GoMemLimit != 64<<20 || got.MinFreeRAMMB != 0 || got.Egress != "direct" || got.WGConfig != "/flag/wg.conf" {
		t.Fatalf("resolve() = %+v, want flag values to win over env", got)
	}
}

func TestResolveGlobalFlagsEveryFlagOverridesItsEnv(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		flag  string
		value string
		env   string
		bad   string
	}{
		{name: "tls-profile", flag: "--tls-profile", value: "std", env: "WEBTILE_SCRAPE_TLS_PROFILE", bad: "opera"},
		{name: "allow-private", flag: "--allow-private", value: "true", env: "WEBTILE_SCRAPE_ALLOW_PRIVATE", bad: "maybe"},
		{name: "max-body-mb", flag: "--max-body-mb", value: "5", env: "WEBTILE_SCRAPE_MAX_BODY_MB", bad: "big"},
		{name: "dns-cache", flag: "--dns-cache", value: "0", env: "WEBTILE_SCRAPE_DNS_CACHE", bad: "lots"},
		{name: "log-level", flag: "--log-level", value: "error", env: "WEBTILE_SCRAPE_LOG_LEVEL", bad: "trace"},
		{name: "max-http", flag: "--max-http", value: "9", env: "WEBTILE_SCRAPE_MAX_HTTP", bad: "many"},
		{name: "max-browser", flag: "--max-browser", value: "3", env: "WEBTILE_SCRAPE_MAX_BROWSER", bad: "auto"},
		{name: "max-per-host", flag: "--max-per-host", value: "7", env: "WEBTILE_SCRAPE_MAX_PER_HOST", bad: "x"},
		{name: "browser-bin", flag: "--browser-bin", value: "/bin/chromium", env: "WEBTILE_SCRAPE_BROWSER_BIN"},
		{name: "browser-idle", flag: "--browser-idle", value: "30s", env: "WEBTILE_SCRAPE_BROWSER_IDLE", bad: "90"},
		{name: "browser-no-sandbox", flag: "--browser-no-sandbox", value: "true", env: "WEBTILE_SCRAPE_BROWSER_NO_SANDBOX", bad: "sometimes"},
		{name: "min-free-ram-mb", flag: "--min-free-ram-mb", value: "256", env: "WEBTILE_SCRAPE_MIN_FREE_RAM_MB", bad: "half"},
		{name: "go-mem-limit", flag: "--go-mem-limit", value: "64MiB", env: "WEBTILE_SCRAPE_GO_MEM_LIMIT", bad: "lots"},
		{name: "body-budget-mb", flag: "--body-budget-mb", value: "32", env: "WEBTILE_SCRAPE_BODY_BUDGET_MB", bad: "big"},
		{name: "max-extract", flag: "--max-extract", value: "4", env: "WEBTILE_SCRAPE_MAX_EXTRACT", bad: "many"},
		{name: "egress", flag: "--egress", value: "direct", env: "WEBTILE_SCRAPE_EGRESS", bad: "socks5"},
		{name: "wg-config", flag: "--wg-config", value: "/custom/wg.conf", env: "WEBTILE_SCRAPE_WG_CONFIG"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// An unparseable env value is ignored when its flag is set explicitly.
			if tt.bad != "" {
				if _, err := resolveFlags(t, nil, map[string]string{tt.env: tt.bad}); err == nil {
					t.Fatalf("unparseable %s without its flag: error = nil, want error", tt.env)
				}
				if _, err := resolveFlags(t, []string{tt.flag, tt.value}, map[string]string{tt.env: tt.bad}); err != nil {
					t.Fatalf("%s with %s set: error = %v, want nil", tt.env, tt.flag, err)
				}
			}
			// A valid env value is replaced by the flag.
			if _, err := resolveFlags(t, []string{tt.flag, tt.value}, map[string]string{tt.env: tt.value}); err != nil {
				t.Fatalf("%s with %s: error = %v", tt.flag, tt.env, err)
			}
		})
	}
}

func TestResolveGlobalFlagsGoMemLimitSyntax(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   string
		want    int64
		wantErr bool
	}{
		{name: "plain byte count", value: "67108864", want: 64 << 20},
		{name: "MiB suffix", value: "64MiB", want: 64 << 20},
		{name: "lower-case GiB suffix", value: "1gib", want: 1 << 30},
		{name: "32 MiB is the smallest accepted limit", value: "32MiB", want: 32 << 20},
		{name: "32 MiB minus one byte is rejected", value: "33554431", wantErr: true},
		{name: "below the 32 MiB minimum is rejected", value: "16MiB", wantErr: true},
		{name: "decimal is rejected", value: "64.5MiB", wantErr: true},
		{name: "unknown unit is rejected", value: "64MB", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveFlags(t, []string{"--go-mem-limit", tt.value}, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("--go-mem-limit %q: error = nil, want error (cfg %+v)", tt.value, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("--go-mem-limit %q: error = %v", tt.value, err)
			}
			if got.GoMemLimit != tt.want {
				t.Fatalf("GoMemLimit = %d, want %d", got.GoMemLimit, tt.want)
			}
		})
	}
}

func TestResolveGlobalFlagsValidatesResult(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "invalid TLS profile from flag fails", args: []string{"--tls-profile", "opera"}, wantErr: true},
		{name: "browser idle below five seconds fails", args: []string{"--browser-idle", "4s"}, wantErr: true},
		{name: "max browser above sixteen fails", args: []string{"--max-browser", "17"}, wantErr: true},
		{name: "max per host of zero fails", args: []string{"--max-per-host", "0"}, wantErr: true},
		{name: "max body above 1024 MiB fails", args: []string{"--max-body-mb", "1025"}, wantErr: true},
		{name: "max body of 1024 MiB passes", args: []string{"--max-body-mb", "1024"}},
		{name: "dns cache above 65536 fails", args: []string{"--dns-cache", "65537"}, wantErr: true},
		{name: "dns cache of 65536 passes", args: []string{"--dns-cache", "65536"}},
		{name: "valid explicit values pass", args: []string{"--max-browser", "0", "--browser-idle", "5s", "--min-free-ram-mb", "65536"}},
		{name: "body budget of 15 MB fails", args: []string{"--body-budget-mb", "15"}, wantErr: true},
		{name: "body budget of 16 MB passes", args: []string{"--body-budget-mb", "16"}},
		{name: "body budget of 4096 MB passes", args: []string{"--body-budget-mb", "4096"}},
		{name: "body budget of 4097 MB fails", args: []string{"--body-budget-mb", "4097"}, wantErr: true},
		{name: "max extract of 64 passes", args: []string{"--max-extract", "64"}},
		{name: "max extract of 65 fails", args: []string{"--max-extract", "65"}, wantErr: true},
		{name: "invalid egress fails", args: []string{"--egress", "tor"}, wantErr: true},
		{name: "wireguard egress with empty wg-config fails", args: []string{"--egress", "wireguard", "--wg-config", ""}, wantErr: true},
		{name: "wireguard egress with wg-config passes", args: []string{"--egress", "wireguard", "--wg-config", "/etc/wg.conf"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := resolveFlags(t, tt.args, nil)
			if (err != nil) != tt.wantErr {
				t.Fatalf("resolve() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

// TestResolveGlobalFlagsGoMemLimitExplicit checks that GoMemLimitExplicit is set when the limit comes from the flag or
// from WEBTILE_SCRAPE_GO_MEM_LIMIT, and not otherwise.
func TestResolveGlobalFlagsGoMemLimitExplicit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		args     []string
		env      map[string]string
		wantFlag bool
	}{
		{name: "neither flag nor variable", wantFlag: false},
		{name: "variable alone", env: map[string]string{"WEBTILE_SCRAPE_GO_MEM_LIMIT": "64MiB"}, wantFlag: true},
		{name: "flag alone", args: []string{"--go-mem-limit", "64MiB"}, wantFlag: true},
		{name: "flag and variable", args: []string{"--go-mem-limit", "64MiB"}, env: map[string]string{"WEBTILE_SCRAPE_GO_MEM_LIMIT": "128MiB"}, wantFlag: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveFlags(t, tt.args, tt.env)
			if err != nil {
				t.Fatalf("resolve() error = %v", err)
			}
			if got.GoMemLimitExplicit != tt.wantFlag {
				t.Fatalf("GoMemLimitExplicit = %t, want %t", got.GoMemLimitExplicit, tt.wantFlag)
			}
		})
	}
}

// TestResolveGlobalFlagsGoMemLimitErrorNamesFlag checks that a bad --go-mem-limit value is reported under the flag's
// name, not under the environment variable's.
func TestResolveGlobalFlagsGoMemLimitErrorNamesFlag(t *testing.T) {
	t.Parallel()

	_, err := resolveFlags(t, []string{"--go-mem-limit", "lots"}, nil)
	if err == nil {
		t.Fatal("resolve() error = nil, want an error for --go-mem-limit lots")
	}
	if got := err.Error(); !strings.HasPrefix(got, "--go-mem-limit: ") {
		t.Fatalf("error = %q, want it to start with %q", got, "--go-mem-limit: ")
	}
}
