// Package config resolves webtile-scrape settings from built-in defaults and WEBTILE_SCRAPE_* environment variables.
//
// Phase 1 has no config file. Command-line flags are applied by the caller on top of FromEnv, and
// Validate checks the final values.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
)

// Egress modes accepted by Config.Egress.
const (
	EgressDirect    = "direct"
	EgressWireGuard = "wireguard"
)

// Environment variable names read by FromEnv.
const (
	envMaxBodyMB        = "WEBTILE_SCRAPE_MAX_BODY_MB"
	envTLSProfile       = "WEBTILE_SCRAPE_TLS_PROFILE"
	envDNSCache         = "WEBTILE_SCRAPE_DNS_CACHE"
	envAllowPrivate     = "WEBTILE_SCRAPE_ALLOW_PRIVATE"
	envLogLevel         = "WEBTILE_SCRAPE_LOG_LEVEL"
	envMaxHTTP          = "WEBTILE_SCRAPE_MAX_HTTP"
	envMaxBrowser       = "WEBTILE_SCRAPE_MAX_BROWSER"
	envMaxPerHost       = "WEBTILE_SCRAPE_MAX_PER_HOST"
	envBrowserBin       = "WEBTILE_SCRAPE_BROWSER_BIN"
	envBrowserIdle      = "WEBTILE_SCRAPE_BROWSER_IDLE"
	envBrowserNoSandbox = "WEBTILE_SCRAPE_BROWSER_NO_SANDBOX"
	envGoMemLimit       = "WEBTILE_SCRAPE_GO_MEM_LIMIT"
	envMinFreeRAMMB     = "WEBTILE_SCRAPE_MIN_FREE_RAM_MB"
	envBodyBudgetMB     = "WEBTILE_SCRAPE_BODY_BUDGET_MB"
	envMaxExtract       = "WEBTILE_SCRAPE_MAX_EXTRACT"
	envEgress           = "WEBTILE_SCRAPE_EGRESS"
	envWGConfig         = "WEBTILE_SCRAPE_WG_CONFIG"
	envUpdateCheck      = "WEBTILE_SCRAPE_UPDATE_CHECK"
)

// minGoMemLimit is the smallest accepted Go heap limit in bytes (32 MiB).
const minGoMemLimit = 32 << 20

// minBodyBudgetMB and maxBodyBudgetMB bound the resident-body budget in MiB.
const (
	minBodyBudgetMB = 16
	maxBodyBudgetMB = 4096
)

// maxMaxExtract is the largest accepted number of concurrent extractions.
const maxMaxExtract = 64

// maxBodyMBLimit is the largest accepted response body cap in MiB (1 GiB).
const maxBodyMBLimit = 1024

// maxDNSCacheEntries is the largest accepted DNS cache entry count.
const maxDNSCacheEntries = 65536

// minBrowserIdle is the shortest accepted browser idle timeout.
const minBrowserIdle = 5 * time.Second

// Config holds the settings shared by the webtile-scrape commands.
type Config struct {
	// MaxBodyMB caps the decoded size of a response body in MiB. It must be between 1 and 1024.
	MaxBodyMB int
	// TLSProfile selects the Tier 1 TLS fingerprint: "chrome", "firefox", or "std".
	TLSProfile string
	// DNSCache bounds the in-process DNS cache entry count. Zero disables caching. It must be between 0 and 65536.
	DNSCache int
	// AllowPrivate permits scraping private, loopback, and link-local targets.
	AllowPrivate bool
	// LogLevel is the structured log level: "debug", "info", "warn", or "error".
	LogLevel string
	// MaxHTTP is the maximum number of concurrent Tier 1 HTTP scrapes. It must be between 1 and 256.
	MaxHTTP int
	// MaxBrowser is the maximum number of concurrent Tier 2 browser tabs. Zero selects the automatic value.
	// It must be between 0 and 16.
	MaxBrowser int
	// MaxPerHost is the maximum number of concurrent scrapes to one origin. It must be between 1 and 64.
	MaxPerHost int
	// BrowserBin is an explicit Chrome or Chromium binary path. Empty selects automatic detection.
	BrowserBin string
	// BrowserIdle is how long the browser may stay without active tabs before it is shut down. It must be at least 5 s.
	BrowserIdle time.Duration
	// BrowserNoSandbox passes --no-sandbox to Chromium. Use it only in unprivileged containers.
	BrowserNoSandbox bool
	// GoMemLimit is the soft Go heap limit in bytes. It must be at least 32 MiB.
	GoMemLimit int64
	// GoMemLimitExplicit reports that GoMemLimit came from the WEBTILE_SCRAPE_GO_MEM_LIMIT variable or the --go-mem-limit
	// flag. An explicit limit takes precedence over GOMEMLIMIT.
	GoMemLimitExplicit bool
	// MinFreeRAMMB is the host available-memory floor in MiB below which new browser tabs wait. It must be between 0 and 65536.
	MinFreeRAMMB int
	// BodyBudgetMB is the resident-body budget in MiB: the bytes that downloaded bodies hold from their headers until they
	// are extracted. It must be between 16 and 4096.
	BodyBudgetMB int
	// MaxExtract is the maximum number of extractions that run at once. Zero selects min(GOMAXPROCS, 4). It must be
	// between 0 and 64.
	MaxExtract int
	// Egress selects the outbound network path: "direct" or "wireguard".
	Egress string
	// WGConfig is the path to the WireGuard configuration file used when Egress is "wireguard".
	WGConfig string
	// UpdateCheck overrides the persisted daily release check setting: "on" or "off". Empty means the setting file decides,
	// and an unset setting file means off. Validate accepts only "", "on", and "off".
	UpdateCheck string
}

// DefaultWGConfigPath returns the default WireGuard configuration file path
// (<user config dir>/webtile/scrape/wg.conf), or "" when the user config directory cannot be resolved.
func DefaultWGConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return brand.DirPath(dir, "wg.conf")
}

// Defaults returns the built-in configuration used when neither flags nor environment variables set a value.
func Defaults() Config {
	return Config{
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
}

// FromEnv returns base with every WEBTILE_SCRAPE_* variable that getenv reports as set applied.
//
// An empty value counts as unset. It returns an error only when a variable does not parse. It does not call
// Validate: the caller applies command-line flags on top and validates the final values, so an invalid environment
// value that a flag overrides is not an error.
func FromEnv(base Config, getenv func(string) string) (Config, error) {
	cfg := base

	if v := getenv(envMaxBodyMB); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envMaxBodyMB, err)
		}
		cfg.MaxBodyMB = n
	}
	if v := getenv(envTLSProfile); v != "" {
		cfg.TLSProfile = v
	}
	if v := getenv(envDNSCache); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envDNSCache, err)
		}
		cfg.DNSCache = n
	}
	if v := getenv(envAllowPrivate); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envAllowPrivate, err)
		}
		cfg.AllowPrivate = b
	}
	if v := getenv(envLogLevel); v != "" {
		cfg.LogLevel = v
	}
	if v := getenv(envMaxHTTP); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envMaxHTTP, err)
		}
		cfg.MaxHTTP = n
	}
	if v := getenv(envMaxBrowser); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envMaxBrowser, err)
		}
		cfg.MaxBrowser = n
	}
	if v := getenv(envMaxPerHost); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envMaxPerHost, err)
		}
		cfg.MaxPerHost = n
	}
	if v := getenv(envBrowserBin); v != "" {
		cfg.BrowserBin = v
	}
	if v := getenv(envBrowserIdle); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envBrowserIdle, err)
		}
		cfg.BrowserIdle = d
	}
	if v := getenv(envBrowserNoSandbox); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envBrowserNoSandbox, err)
		}
		cfg.BrowserNoSandbox = b
	}
	if v := getenv(envGoMemLimit); v != "" {
		n, err := ParseByteSize(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envGoMemLimit, err)
		}
		cfg.GoMemLimit = n
		cfg.GoMemLimitExplicit = true
	}
	if v := getenv(envMinFreeRAMMB); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envMinFreeRAMMB, err)
		}
		cfg.MinFreeRAMMB = n
	}
	if v := getenv(envBodyBudgetMB); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envBodyBudgetMB, err)
		}
		cfg.BodyBudgetMB = n
	}
	if v := getenv(envMaxExtract); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", envMaxExtract, err)
		}
		cfg.MaxExtract = n
	}
	if v := getenv(envEgress); v != "" {
		cfg.Egress = v
	}
	if v := getenv(envWGConfig); v != "" {
		cfg.WGConfig = v
	}
	if v := getenv(envUpdateCheck); v != "" {
		cfg.UpdateCheck = v
	}

	return cfg, nil
}

// ParseByteSize parses a non-negative whole number of bytes, optionally followed by the suffix KiB, MiB, or GiB
// (case-insensitive). It returns an error when the number is missing, has a sign or a fraction, or overflows int64.
func ParseByteSize(v string) (int64, error) {
	digits, multiplier := v, uint64(1)
	lower := strings.ToLower(v)
	for _, unit := range []struct {
		suffix string
		factor uint64
	}{{"kib", 1 << 10}, {"mib", 1 << 20}, {"gib", 1 << 30}} {
		if strings.HasSuffix(lower, unit.suffix) {
			digits = v[:len(v)-len(unit.suffix)]
			multiplier = unit.factor
			break
		}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("byte size %q: %w", v, err)
	}
	if n > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("byte size %q overflows", v)
	}
	return int64(n * multiplier), nil //nolint:gosec // G115: the overflow check above keeps the product within int64.
}

// Validate reports the first field whose value is outside its allowed range.
func (c Config) Validate() error {
	if c.MaxBodyMB < 1 || c.MaxBodyMB > maxBodyMBLimit {
		return fmt.Errorf("config: max body MB must be between 1 and %d, got %d", maxBodyMBLimit, c.MaxBodyMB)
	}
	switch c.TLSProfile {
	case "chrome", "firefox", "std":
	default:
		return fmt.Errorf("config: TLS profile must be chrome, firefox, or std, got %q", c.TLSProfile)
	}
	if c.DNSCache < 0 || c.DNSCache > maxDNSCacheEntries {
		return fmt.Errorf("config: DNS cache must be between 0 and %d entries, got %d", maxDNSCacheEntries, c.DNSCache)
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: log level must be debug, info, warn, or error, got %q", c.LogLevel)
	}
	if c.MaxHTTP < 1 || c.MaxHTTP > 256 {
		return fmt.Errorf("config: max HTTP must be between 1 and 256, got %d", c.MaxHTTP)
	}
	if c.MaxBrowser < 0 || c.MaxBrowser > 16 {
		return fmt.Errorf("config: max browser must be between 0 and 16, got %d", c.MaxBrowser)
	}
	if c.MaxPerHost < 1 || c.MaxPerHost > 64 {
		return fmt.Errorf("config: max per host must be between 1 and 64, got %d", c.MaxPerHost)
	}
	if c.BrowserIdle < minBrowserIdle {
		return fmt.Errorf("config: browser idle must be at least %s, got %s", minBrowserIdle, c.BrowserIdle)
	}
	if c.GoMemLimit < minGoMemLimit {
		return fmt.Errorf("config: Go memory limit must be at least %d bytes, got %d", minGoMemLimit, c.GoMemLimit)
	}
	if c.MinFreeRAMMB < 0 || c.MinFreeRAMMB > 65536 {
		return fmt.Errorf("config: min free RAM must be between 0 and 65536 MB, got %d", c.MinFreeRAMMB)
	}
	if c.BodyBudgetMB < minBodyBudgetMB || c.BodyBudgetMB > maxBodyBudgetMB {
		return fmt.Errorf("config: body budget must be between %d and %d MB, got %d", minBodyBudgetMB, maxBodyBudgetMB, c.BodyBudgetMB)
	}
	if c.MaxExtract < 0 || c.MaxExtract > maxMaxExtract {
		return fmt.Errorf("config: max extract must be between 0 and %d, got %d", maxMaxExtract, c.MaxExtract)
	}
	switch c.Egress {
	case EgressDirect, EgressWireGuard:
	default:
		return fmt.Errorf("config: egress must be %s or %s, got %q", EgressDirect, EgressWireGuard, c.Egress)
	}
	if c.Egress == EgressWireGuard && strings.TrimSpace(c.WGConfig) == "" {
		return errors.New("config: wg config path is required in wireguard mode")
	}
	switch c.UpdateCheck {
	case "", "on", "off":
	default:
		return fmt.Errorf("config: %s must be on or off, got %q", envUpdateCheck, c.UpdateCheck)
	}
	return nil
}
