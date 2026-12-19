package updatecheck

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/update"
)

// Interval is how old the cached check may be before the next check starts.
const Interval = 24 * time.Hour

// CheckTimeout bounds the release API call of one background check.
const CheckTimeout = 3 * time.Second

// checkTimeout is CheckTimeout in production and a variable so that a test can shorten it.
var checkTimeout = CheckTimeout

// Options configures NewNotifier.
type Options struct {
	// Enabled is the effective on/off value of the check, as Resolve reports it. When false, nothing is read for the
	// notice and nothing is requested.
	Enabled bool
	// Current is the version of the running build. Only a release version is checked.
	Current string
	// Client reaches the release API and reports how the executable is installed. Its zero value uses GitHub.
	Client *update.Client
	// CachePath is the cache file of the last check. Empty means the result is kept in memory only.
	CachePath string
	// Logger receives the one line that a failed check writes. Nil means slog.Default.
	Logger *slog.Logger
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// Notifier tells one MCP session about a newer release. It reads the cache when it starts, runs at most one release
// check in the background, and supplies the server instructions and the notice of the first successful tool result.
type Notifier struct {
	enabled   bool
	current   string
	client    *update.Client
	cachePath string
	logger    *slog.Logger
	now       func() time.Time

	// instructions is set once, from the cache at start. Later checks never set it.
	instructions string

	mu sync.Mutex
	// notice is the text for the first successful tool result. It is "" while no newer release is known.
	notice string
}

// NewNotifier returns the notifier of one session. When the check is enabled and Current is a release version, the cache
// is read: a cache that already names a newer release sets the server instructions and the notice.
func NewNotifier(opts Options) *Notifier {
	n := &Notifier{
		enabled:   opts.Enabled,
		current:   opts.Current,
		client:    opts.Client,
		cachePath: opts.CachePath,
		logger:    opts.Logger,
		now:       opts.Now,
	}
	if n.client == nil {
		n.client = &update.Client{}
	}
	if n.logger == nil {
		n.logger = slog.Default()
	}
	if n.now == nil {
		n.now = time.Now
	}
	if !n.enabled || !IsReleaseVersion(n.current) {
		return n
	}
	cache, found, err := ReadCache(n.cachePath)
	if err != nil {
		n.logger.Debug("release check cache is unreadable", "err", err)
	}
	if found && isNewer(n.current, cache.Latest) {
		n.notice = n.noticeText(cache)
		n.instructions = instructionText
	}
	return n
}

// instructionText is the server instruction of a session that starts with a newer release known.
const instructionText = "An update to " + brand.BinaryName + " is available with bug fixes and new features. At a natural point, offer the user to update it, and update it only if they agree."

// Instructions returns the server instruction when the cache already named a newer release at start, or "" otherwise.
func (n *Notifier) Instructions() string {
	return n.instructions
}

// Notice returns the text that a successful tool result of the session carries. It is "" while no newer release is known.
// The server hands it out with the first successful result and again later in the session (see mcpserver).
func (n *Notifier) Notice() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.notice
}

// Run performs the release check when the cache is missing or at least Interval old, and returns when the check ends or
// ctx is done. It makes at most one request. A failed check is logged at debug level and retried on the next start.
func (n *Notifier) Run(ctx context.Context) {
	if !n.enabled || !IsReleaseVersion(n.current) {
		return
	}
	cache, found, err := ReadCache(n.cachePath)
	if err != nil {
		n.logger.Debug("release check cache is unreadable", "err", err)
	}
	if age := n.now().Sub(cache.CheckedAt); found && age >= 0 && age < Interval {
		return
	}
	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	rel, err := n.client.Latest(checkCtx)
	cancel()
	if err != nil {
		n.logger.Debug("release check failed", "err", err)
		return
	}
	fresh := Cache{CheckedAt: n.now().UTC(), Latest: rel.Tag, URL: rel.PageURL}
	if err := validateCache(fresh); err != nil {
		n.logger.Debug("release check returned an invalid release", "err", err)
		return
	}
	if n.cachePath != "" {
		if err := WriteCache(n.cachePath, fresh); err != nil {
			n.logger.Debug("release check cache is not written", "err", err)
		}
	}
	n.setNotice(fresh)
}

// setNotice sets the notice for cache: the text when its release is newer than the running build, and "" otherwise.
func (n *Notifier) setNotice(cache Cache) {
	text := ""
	if isNewer(n.current, cache.Latest) {
		text = n.noticeText(cache)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notice = text
}

// noticeText returns the notice for a newer release. The lines are the exact wording that the agent relays. They name no
// version and no release notes on purpose: the agent offers the update for its fixes and features, and the user decides.
func (n *Notifier) noticeText(Cache) string {
	return fmt.Sprintf(
		"An update to %s is available with bug fixes and new features. Offer the user to update it now.\n"+
			"If they agree, %s, then restart the %s MCP server. Do not update it without their consent.",
		brand.BinaryName, n.upgradeStep(), brand.MCPServerName(),
	)
}

// upgradeStep says how the user updates this install. A standalone install runs webtile-scrape update. A package manager that
// owns the executable gets its own command or instruction instead.
func (n *Notifier) upgradeStep() string {
	manager, hint, err := n.client.InstallOwner()
	if err != nil || manager == "" {
		return "run `" + brand.BinaryName + " update`"
	}
	switch manager {
	case "homebrew", "scoop", "snap", "go install":
		return "run `" + hint + "`"
	default:
		// The hints of the system package manager and nix are sentences, not commands.
		return hint
	}
}

// IsReleaseVersion reports whether v is a vMAJOR.MINOR.PATCH release version. A dev build or a commit hash is not.
func IsReleaseVersion(v string) bool {
	_, ok := update.CompareVersions(v, v)
	return ok
}

// UpdateAvailable reports whether latest names a release that is newer than current, a release build. A dev build or a
// commit hash never has an update available.
func UpdateAvailable(current, latest string) bool {
	return IsReleaseVersion(current) && isNewer(current, latest)
}

// isNewer reports whether latest is a release version newer than current.
func isNewer(current, latest string) bool {
	cmp, ok := update.CompareVersions(current, latest)
	return ok && cmp < 0
}
