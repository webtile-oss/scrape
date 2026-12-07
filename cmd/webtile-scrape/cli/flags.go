package cli

import (
	"flag"
	"fmt"
	"time"

	"github.com/webtile-oss/scrape/internal/config"
)

// Names of the global flags that the map and doctor commands share. Each one overrides the WEBTILE_SCRAPE_* variable listed
// in globalFlagEnvNames.
const (
	flagGoMemLimit = "go-mem-limit"
	envGoMemLimit  = "WEBTILE_SCRAPE_GO_MEM_LIMIT"
	flagEgress     = "egress"
	envEgress      = "WEBTILE_SCRAPE_EGRESS"
	flagWGConfig   = "wg-config"
	envWGConfig    = "WEBTILE_SCRAPE_WG_CONFIG"
)

// globalFlagEnvNames maps each shared flag name to the WEBTILE_SCRAPE_* variable that it overrides.
var globalFlagEnvNames = map[string]string{
	"tls-profile":        "WEBTILE_SCRAPE_TLS_PROFILE",
	"allow-private":      "WEBTILE_SCRAPE_ALLOW_PRIVATE",
	"max-body-mb":        "WEBTILE_SCRAPE_MAX_BODY_MB",
	"dns-cache":          "WEBTILE_SCRAPE_DNS_CACHE",
	"log-level":          "WEBTILE_SCRAPE_LOG_LEVEL",
	"max-http":           "WEBTILE_SCRAPE_MAX_HTTP",
	"max-browser":        "WEBTILE_SCRAPE_MAX_BROWSER",
	"max-per-host":       "WEBTILE_SCRAPE_MAX_PER_HOST",
	"browser-bin":        "WEBTILE_SCRAPE_BROWSER_BIN",
	"browser-idle":       "WEBTILE_SCRAPE_BROWSER_IDLE",
	"browser-no-sandbox": "WEBTILE_SCRAPE_BROWSER_NO_SANDBOX",
	"min-free-ram-mb":    "WEBTILE_SCRAPE_MIN_FREE_RAM_MB",
	"body-budget-mb":     "WEBTILE_SCRAPE_BODY_BUDGET_MB",
	"max-extract":        "WEBTILE_SCRAPE_MAX_EXTRACT",
	flagGoMemLimit:       envGoMemLimit,
	flagEgress:           envEgress,
	flagWGConfig:         envWGConfig,
}

// globalFlags holds the values of the shared global flags, bound to a flag.FlagSet by bindGlobalFlags.
type globalFlags struct {
	tlsProfile       string
	allowPrivate     bool
	maxBodyMB        int
	dnsCache         int
	logLevel         string
	maxHTTP          int
	maxBrowser       int
	maxPerHost       int
	browserBin       string
	browserIdle      time.Duration
	browserNoSandbox bool
	minFreeRAMMB     int
	bodyBudgetMB     int
	maxExtract       int
	goMemLimit       string
	egress           string
	wgConfig         string
}

// bindGlobalFlags registers the shared global flags on fs with the built-in defaults and returns the holder that
// resolve reads after fs is parsed.
func bindGlobalFlags(fs *flag.FlagSet) *globalFlags {
	defaults := config.Defaults()
	g := &globalFlags{}
	fs.StringVar(&g.tlsProfile, "tls-profile", defaults.TLSProfile, "TLS fingerprint: chrome, firefox, or std")
	fs.BoolVar(&g.allowPrivate, "allow-private", defaults.AllowPrivate, "allow private, loopback, and link-local targets")
	fs.IntVar(&g.maxBodyMB, "max-body-mb", defaults.MaxBodyMB, "maximum decoded response body in MiB, 1 to 1024")
	fs.IntVar(&g.dnsCache, "dns-cache", defaults.DNSCache, "DNS cache entry cap, 0 to 65536; 0 disables caching")
	fs.StringVar(&g.logLevel, "log-level", defaults.LogLevel, "log level: debug, info, warn, or error")
	fs.IntVar(&g.maxHTTP, "max-http", defaults.MaxHTTP, "maximum concurrent Tier 1 HTTP scrapes, 1 to 256")
	fs.IntVar(&g.maxBrowser, "max-browser", defaults.MaxBrowser, "maximum concurrent browser tabs, 0 to 16; 0 selects the automatic value")
	fs.IntVar(&g.maxPerHost, "max-per-host", defaults.MaxPerHost, "maximum concurrent scrapes to one origin, 1 to 64")
	fs.StringVar(&g.browserBin, "browser-bin", defaults.BrowserBin, "explicit Chrome or Chromium binary; empty selects automatic detection")
	fs.DurationVar(&g.browserIdle, "browser-idle", defaults.BrowserIdle, "idle time before the browser is shut down, at least 5s")
	fs.BoolVar(&g.browserNoSandbox, "browser-no-sandbox", defaults.BrowserNoSandbox, "pass --no-sandbox to Chromium (unprivileged containers only)")
	fs.IntVar(&g.minFreeRAMMB, "min-free-ram-mb", defaults.MinFreeRAMMB, "minimum host available memory in MiB before new browser tabs wait, 0 to 65536")
	fs.IntVar(&g.bodyBudgetMB, "body-budget-mb", defaults.BodyBudgetMB, "resident-body budget in MiB, 16 to 4096")
	fs.IntVar(&g.maxExtract, "max-extract", defaults.MaxExtract, "maximum concurrent extractions, 0 to 64; 0 selects the automatic value")
	fs.StringVar(&g.goMemLimit, flagGoMemLimit, fmt.Sprintf("%dMiB", defaults.GoMemLimit>>20), "soft Go heap limit: bytes, or a whole number with KiB, MiB, or GiB; at least 32MiB")
	fs.StringVar(&g.egress, flagEgress, defaults.Egress, "outbound egress mode: direct or wireguard")
	fs.StringVar(&g.wgConfig, flagWGConfig, defaults.WGConfig, "WireGuard configuration file path")
	return g
}

// resolve returns the configuration for the shared flags of fs and validates it. Each WEBTILE_SCRAPE_* variable that getenv
// reports is applied over the built-in defaults, except for a variable whose flag was set explicitly; an explicit flag
// then replaces the value. It returns an error for an unparseable variable or an invalid final value.
func (g *globalFlags) resolve(fs *flag.FlagSet, getenv func(string) string) (config.Config, error) {
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	cfg, err := config.FromEnv(config.Defaults(), func(key string) string {
		for name, env := range globalFlagEnvNames {
			if env == key && explicit[name] {
				return ""
			}
		}
		return getenv(key)
	})
	if err != nil {
		return config.Config{}, err
	}

	if explicit["tls-profile"] {
		cfg.TLSProfile = g.tlsProfile
	}
	if explicit["allow-private"] {
		cfg.AllowPrivate = g.allowPrivate
	}
	if explicit["max-body-mb"] {
		cfg.MaxBodyMB = g.maxBodyMB
	}
	if explicit["dns-cache"] {
		cfg.DNSCache = g.dnsCache
	}
	if explicit["log-level"] {
		cfg.LogLevel = g.logLevel
	}
	if explicit["max-http"] {
		cfg.MaxHTTP = g.maxHTTP
	}
	if explicit["max-browser"] {
		cfg.MaxBrowser = g.maxBrowser
	}
	if explicit["max-per-host"] {
		cfg.MaxPerHost = g.maxPerHost
	}
	if explicit["browser-bin"] {
		cfg.BrowserBin = g.browserBin
	}
	if explicit["browser-idle"] {
		cfg.BrowserIdle = g.browserIdle
	}
	if explicit["browser-no-sandbox"] {
		cfg.BrowserNoSandbox = g.browserNoSandbox
	}
	if explicit["min-free-ram-mb"] {
		cfg.MinFreeRAMMB = g.minFreeRAMMB
	}
	if explicit["body-budget-mb"] {
		cfg.BodyBudgetMB = g.bodyBudgetMB
	}
	if explicit["max-extract"] {
		cfg.MaxExtract = g.maxExtract
	}
	if explicit[flagGoMemLimit] {
		// The flag value takes the environment variable's syntax, and its errors name the flag.
		limit, err := config.ParseByteSize(g.goMemLimit)
		if err != nil {
			return config.Config{}, fmt.Errorf("--%s: %w", flagGoMemLimit, err)
		}
		cfg.GoMemLimit = limit
		cfg.GoMemLimitExplicit = true
	}
	if explicit[flagEgress] {
		cfg.Egress = g.egress
	}
	if explicit[flagWGConfig] {
		cfg.WGConfig = g.wgConfig
	}

	if err := cfg.Validate(); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}
