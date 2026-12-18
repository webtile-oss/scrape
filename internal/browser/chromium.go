package browser

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// profilePrefix starts the name of every temporary profile directory the pool creates.
const profilePrefix = brand.BinaryName + "-browser-"

// profileRemoveLimit and profileRemovePause bound the retries of a profile directory removal. The values match
// chromedp's own retries for its profile directories.
const (
	profileRemoveLimit = 5 * time.Second
	profileRemovePause = 20 * time.Millisecond
)

// chromiumFlag is one Chromium command-line switch. An empty value is a boolean switch.
type chromiumFlag struct {
	name  string
	value string
}

// chromiumFlags returns the switches of every browser the pool launches, in launch order. --no-sandbox appears
// only when noSandbox is set. The proxy bypass list is empty, so Chromium sends loopback targets through the
// proxy, where the SSRF-pinned dialer refuses them.
func chromiumFlags(profileDir, proxyAddr string, noSandbox bool) []chromiumFlag {
	flags := []chromiumFlag{
		{"headless", "new"},
		{"disable-gpu", ""},
		{"disk-cache-size", "1"},
		{"media-cache-size", "1"},
		{"disable-background-networking", ""},
		{"disable-dev-shm-usage", ""},
		{"mute-audio", ""},
		{"no-first-run", ""},
		{"disable-sync", ""},
		{"disable-extensions", ""},
		{"disable-blink-features", "AutomationControlled"},
		{"force-webrtc-ip-handling-policy", "disable_non_proxied_udp"},
		{"proxy-server", "http://" + proxyAddr},
		{"proxy-bypass-list", "<-loopback>"},
		{"host-resolver-rules", "MAP * ~NOTFOUND , EXCLUDE 127.0.0.1"},
		{"user-data-dir", profileDir},
		{"crash-dumps-dir", crashDumpDir(profileDir)},
	}
	if noSandbox {
		flags = append(flags, chromiumFlag{"no-sandbox", ""})
	}
	return flags
}

// crashDumpDir returns the directory of the crash dumps and the crashpad database of one browser launch. It lies inside
// the profile directory, so it is removed with the profile.
func crashDumpDir(profileDir string) string {
	return filepath.Join(profileDir, "crash-dumps")
}

// parseChromeMajor returns the major version of a Browser.getVersion product such as
// "HeadlessChrome/131.0.6778.85", "Chrome/142.0.7444.59", or "Edg/159.0.4402.55" for Microsoft Edge.
func parseChromeMajor(product string) (int, error) {
	name, version, ok := strings.Cut(product, "/")
	if !ok {
		return 0, fmt.Errorf("parse browser product %q: missing version", product)
	}
	switch name {
	case "HeadlessChrome", "Chrome", "Chromium", "Edg":
	default:
		return 0, fmt.Errorf("parse browser product %q: unknown product %q", product, name)
	}
	majorText, _, _ := strings.Cut(version, ".")
	major, err := strconv.Atoi(majorText)
	if err != nil || major <= 0 {
		return 0, fmt.Errorf("parse browser product %q: invalid major version %q", product, majorText)
	}
	return major, nil
}

// platformToken returns the platform part of the user agent for the host operating system goos. Unknown systems
// get the Linux token.
func platformToken(goos string) string {
	switch goos {
	case "darwin":
		return "Macintosh; Intel Mac OS X 10_15_7"
	case "windows":
		return "Windows NT 10.0; Win64; x64"
	default:
		return "X11; Linux x86_64"
	}
}

// userAgent returns the Chrome user agent for the host operating system goos and a major version. It never names
// HeadlessChrome, so it always matches the engine that renders the page.
func userAgent(goos string, major int) string {
	return fmt.Sprintf("Mozilla/5.0 (%s) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", platformToken(goos), major)
}

// greaseBrand is the placeholder brand that Chromium adds to client hints, with its major version.
const greaseBrand, greaseMajor = "Not-A-Brand", "24"

// platformName returns the client-hint platform of the host operating system goos. It matches platformToken, and
// unknown systems get Linux.
func platformName(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	default:
		return "Linux"
	}
}

// architectureName returns the client-hint architecture of goarch: "arm" for ARM, "x86" otherwise.
func architectureName(goarch string) string {
	switch goarch {
	case "arm", "arm64":
		return "arm"
	default:
		return "x86"
	}
}

// userAgentMetadata returns the client hints that match userAgent: brands of the major version, the full version list of
// fullVersion, the platform of goos, and the architecture of goarch. The platform version is unknown and left empty.
func userAgentMetadata(goos, goarch, fullVersion string, major int) *emulation.UserAgentMetadata {
	majorText := strconv.Itoa(major)
	return &emulation.UserAgentMetadata{
		Brands: []*emulation.UserAgentBrandVersion{
			{Brand: greaseBrand, Version: greaseMajor},
			{Brand: "Chromium", Version: majorText},
			{Brand: "Google Chrome", Version: majorText},
		},
		FullVersionList: []*emulation.UserAgentBrandVersion{
			{Brand: greaseBrand, Version: greaseMajor + ".0.0.0"},
			{Brand: "Chromium", Version: fullVersion},
			{Brand: "Google Chrome", Version: fullVersion},
		},
		Platform:     platformName(goos),
		Architecture: architectureName(goarch),
		Bitness:      clientHintBitness,
	}
}

// removeProfileDir removes path, the temporary profile directory that the pool created under root. It refuses any
// path that is not a direct child of root named with profilePrefix, and leaves it in place. Chromium child
// processes can still write into the directory after the main process exits, so a failed removal is retried for
// up to profileRemoveLimit, as chromedp does for its own profile directories.
func removeProfileDir(root, path string) error {
	cleanRoot := filepath.Clean(root)
	cleanPath := filepath.Clean(path)
	if filepath.Dir(cleanPath) != cleanRoot || !strings.HasPrefix(filepath.Base(cleanPath), profilePrefix) {
		return fmt.Errorf("refuse to remove %q: not a %s directory directly under %q", path, profilePrefix, root)
	}
	deadline := time.Now().Add(profileRemoveLimit)
	for {
		err := os.RemoveAll(cleanPath)
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(profileRemovePause)
	}
}

// launchChromium starts Chromium with the pool's flags, the in-process proxy, and a fresh profile directory. ctx
// bounds the start: when it ends first, the start is abandoned and the browser is killed. The browser itself lives
// until Stop, so it does not end with ctx after a successful start. On failure it releases everything it created.
func (p *Pool) launchChromium(ctx context.Context) (browserSession, error) {
	bin, err := FindBinary(p.cfg.BinPath, p.cfg.Env)
	if err != nil {
		return nil, err
	}
	sweepStaleProfileDirs(p.cfg.ProfileRoot)
	profileDir, err := os.MkdirTemp(p.cfg.ProfileRoot, profilePrefix)
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeBrowserUnavailable, "create browser profile directory", err)
	}
	unlockProfile := lockProfileDir(profileDir)
	stateEnv, err := prepareBrowserDirs(profileDir, os.Getenv)
	if err != nil {
		unlockProfile()
		p.removeProfile(profileDir, "")
		return nil, rcerr.Wrap(rcerr.CodeBrowserUnavailable, "create browser state directories", err)
	}
	launchTmp, err := p.launchTempDir()
	if err != nil {
		unlockProfile()
		p.removeProfile(profileDir, "")
		return nil, err
	}
	blocks := &blockLog{}
	// StartProxy takes no context: the proxy outlives the render that launched the browser by design, and Stop closes it.
	proxy, err := StartProxy(ProxyConfig{ //nolint:contextcheck // the proxy is owned by the browser session, not the caller.
		Dialer:              p.cfg.Dialer,
		BlockedHostSuffixes: DefaultBlockedHostSuffixes(),
		OnBlock:             blocks.record,
	})
	if err != nil {
		unlockProfile()
		p.removeProfile(profileDir, launchTmp)
		return nil, rcerr.Wrap(rcerr.CodeBrowserUnavailable, "start browser proxy", err)
	}

	// The allocator context owns the browser process: cancelling it kills Chromium. It must outlive the render
	// that launched the browser, so it derives from the pool context and not from the caller's.
	sessCtx, sessCancel := context.WithCancel(context.WithoutCancel(ctx))
	opts := []chromedp.ExecAllocatorOption{
		chromedp.ExecPath(bin),
		// Without this flag, chromedp adds --no-sandbox itself when the process runs as root.
		chromedp.Flag("no-sandbox", false),
		// The browser gets its own process group, which Stop kills with all its children.
		chromedp.ModifyCmdFunc(isolateBrowserProcess),
	}
	flags := append(chromiumFlags(profileDir, proxy.Addr(), p.cfg.NoSandbox), p.cfg.extraChromiumFlags...)
	opts = append(opts, flagOptions(flags)...)
	opts = append(opts, browserEnvOptions(launchTmp, stateEnv)...)
	allocCtx, allocStop := chromedp.NewExecAllocator(sessCtx, opts...)
	rootCtx, rootCancel := chromedp.NewContext(allocCtx)

	// fail releases everything after a failed launch. pgid is the process group of the browser when it is known,
	// and zero otherwise.
	fail := func(pgid int, err error) (browserSession, error) {
		sessCancel()
		allocStop()
		rootCancel()
		if gerr := stopProcessGroup(pgid); gerr != nil {
			p.logger.Warn("stop browser process group after failed launch", "err", gerr)
		}
		if cerr := proxy.Close(); cerr != nil {
			p.logger.Warn("close browser proxy after failed launch", "err", cerr)
		}
		unlockProfile()
		p.removeProfile(profileDir, launchTmp)
		return nil, err
	}

	// The start runs in its own goroutine so that ctx can end it. The buffered channel lets the goroutine finish
	// after an abandoned start, once fail has cancelled rootCtx.
	var product string
	started := make(chan error, 1)
	go func() {
		started <- chromedp.Do(rootCtx, chromedp.Func(func(ctx context.Context, _ *chromedp.Target) error {
			// Browser.getVersion is a browser-level command, so it goes through the browser session, not a tab.
			version, err := cdp.Call(ctx, chromedp.FromContext(ctx).Browser, browser.GetVersion, cdp.Empty{})
			product = version.Product
			return err
		}))
	}()
	// The process group is read only after started delivers: until then the start goroutine may still write the
	// browser. A start that ends by ctx is abandoned without a process group.
	var pgid int
	select {
	case err := <-started:
		pgid = processGroupOf(rootCtx)
		trackBrowserProcess(pgid)
		if err != nil {
			return fail(pgid, rcerr.Wrap(rcerr.CodeBrowserUnavailable, startFailureMessage(bin, err), err))
		}
	case <-ctx.Done():
		return fail(0, rcerr.Wrap(rcerr.CodeBrowserUnavailable, "start browser", ctx.Err()))
	}
	major, err := parseChromeMajor(product)
	if err != nil {
		return fail(pgid, rcerr.Wrap(rcerr.CodeBrowserUnavailable, "read browser version", err))
	}
	// parseChromeMajor accepted the product, so it holds a version after the slash.
	_, fullVersion, _ := strings.Cut(product, "/")

	c := chromedp.FromContext(rootCtx)
	// The allocator's Wait returns once the browser process has exited. Child processes can keep the DevTools
	// pipe open after the main process dies, so the connection's loss is not a reliable exit signal.
	exited := make(chan struct{})
	go func() {
		c.Allocator.Wait()
		close(exited)
	}()
	return &chromeBrowser{
		logger:            p.logger,
		rootCtx:           rootCtx,
		sessCancel:        sessCancel,
		allocStop:         allocStop,
		rootCancel:        rootCancel,
		browser:           c.Browser,
		pgid:              pgid,
		exited:            exited,
		proxy:             proxy,
		blocks:            blocks,
		profileDir:        profileDir,
		launchTmp:         launchTmp,
		userAgent:         userAgent(runtime.GOOS, major),
		userAgentMetadata: userAgentMetadata(runtime.GOOS, runtime.GOARCH, fullVersion, major),
		maxBodyBytes:      p.cfg.MaxBodyBytes,
		unlockProfile:     unlockProfile,
		remove:            p.removeProfile,
	}, nil
}

// sandboxRefusals are the launch errors that Chromium prints when its sandbox cannot start, as for root or in a container.
var sandboxRefusals = []string{
	"Running as root without --no-sandbox",
	"No usable sandbox",
	"Failed to move to new namespace",
	"setuid sandbox",
}

// startFailureMessage says what to do about a browser that failed to start: the sandbox hint when the launch error names
// the sandbox, and otherwise the binary that is installed and the doctor command.
func startFailureMessage(bin string, cause error) string {
	for _, marker := range sandboxRefusals {
		if strings.Contains(cause.Error(), marker) {
			return "Chromium's sandbox cannot start here (root user or container); when the host is already isolated, " +
				"--browser-no-sandbox or WEBTILE_SCRAPE_BROWSER_NO_SANDBOX=1 starts it"
		}
	}
	return bin + " is installed but failed to start; run webtile-scrape doctor"
}

// processGroupOf returns the process group of the browser of rootCtx, which is the process ID of the browser's
// process, or zero when no process is known. Call it only after the start that set up rootCtx has returned.
func processGroupOf(rootCtx context.Context) int {
	c := chromedp.FromContext(rootCtx)
	if c == nil || c.Browser == nil || c.Browser.Process() == nil {
		return 0
	}
	return c.Browser.Process().Pid
}

// flagOptions converts chromiumFlags to allocator options.
func flagOptions(flags []chromiumFlag) []chromedp.ExecAllocatorOption {
	opts := make([]chromedp.ExecAllocatorOption, 0, len(flags))
	for _, f := range flags {
		if f.value == "" {
			opts = append(opts, chromedp.Flag(f.name, true))
		} else {
			opts = append(opts, chromedp.Flag(f.name, f.value))
		}
	}
	return opts
}

// launchTempDir returns the temporary directory of one browser launch, or "" when the launch keeps the temporary directory
// that it inherits. A new directory is made only when the inherited one is too long for Chromium's singleton socket. The
// caller removes it with the profile.
func (p *Pool) launchTempDir() (string, error) {
	tempDir := os.TempDir()
	base, err := chooseBrowserTmpBase(tempDir, p.cfg.RuntimeDir)
	if err != nil {
		return "", err
	}
	if base == tempDir {
		return "", nil
	}
	return createBrowserTmpDir(base)
}

// tmpEnvNames are the environment variables that name the temporary directory of a process.
var tmpEnvNames = []string{"TMPDIR", "TMP", "TEMP"}

// webtileEnvPrefix is the environment variable prefix scrubbed from Chromium child processes so credentials for
// Webtile Scrape and any sibling Webtile tools never leak into a browser renderer.
var webtileEnvPrefix = brand.ScrubEnvPrefix()

// isTmpEnvName reports whether name matches a temporary directory environment variable case-insensitively.
func isTmpEnvName(name string) bool {
	return slices.ContainsFunc(tmpEnvNames, func(tmpName string) bool {
		return strings.EqualFold(name, tmpName)
	})
}

// isWebtileEnvName reports whether name starts with webtileEnvPrefix case-insensitively.
func isWebtileEnvName(name string) bool {
	return len(name) >= len(webtileEnvPrefix) && strings.EqualFold(name[:len(webtileEnvPrefix)], webtileEnvPrefix)
}

// prepareBrowserDirs makes the directories that Chromium writes into during one launch, inside profileDir, and returns
// the environment entries that point the XDG configuration and cache directories at them. A variable that is set to a
// writable directory keeps that directory and gets no entry. An unset or unwritable variable gets an entry, so the
// browser never starts with a directory it cannot write: Alpine's chromium wrapper stats $XDG_CONFIG_HOME and crashpad
// needs a database directory. The crash dump directory is always made, because crashDumpDir passes it to Chromium.
func prepareBrowserDirs(profileDir string, getenv func(string) string) ([]string, error) {
	var env []string
	for _, dir := range []struct{ name, sub string }{{"XDG_CONFIG_HOME", "config"}, {"XDG_CACHE_HOME", "cache"}} {
		if dirWritable(getenv(dir.name)) {
			continue
		}
		path := filepath.Join(profileDir, dir.sub)
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		env = append(env, dir.name+"="+path)
	}
	if err := os.MkdirAll(crashDumpDir(profileDir), 0o700); err != nil {
		return nil, err
	}
	return env, nil
}

// dirWritable reports whether dir is an existing directory that the process can write to. It asks the system and writes
// nothing, so a launch never leaves a file in the user's directory, even when it is cancelled or the process dies, and a
// symbolic link in dir leads nowhere. An empty dir is not writable.
func dirWritable(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	return dirAccessWritable(dir)
}

// browserEnvOptions returns the allocator options that scrub WEBTILE_* variables from Chromium's environment and,
// when dir is non-empty, set TMPDIR, TMP, and TEMP to dir, each exactly once. The entries of state, each NAME=value, then
// replace the variables of the same names.
func browserEnvOptions(dir string, state []string) []chromedp.ExecAllocatorOption {
	env := browserEnv(os.Environ(), dir)
	env = withEnvEntries(env, state)
	return []chromedp.ExecAllocatorOption{chromedp.NoInheritEnv, chromedp.Env(env...)}
}

// withEnvEntries returns environ without the entries whose names appear in entries, followed by entries.
func withEnvEntries(environ, entries []string) []string {
	names := make([]string, 0, len(entries))
	for _, kv := range entries {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, name)
	}
	out := make([]string, 0, len(environ)+len(entries))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(names, name) {
			out = append(out, kv)
		}
	}
	return append(out, entries...)
}

// browserEnv returns environ with every WEBTILE_* entry removed (case-insensitively) and, when dir is non-empty,
// every temporary directory variable removed and replaced with one entry per name in tmpEnvNames set to dir. Other
// entries keep their order.
func browserEnv(environ []string, dir string) []string {
	extra := 0
	if dir != "" {
		extra = len(tmpEnvNames)
	}
	env := make([]string, 0, len(environ)+extra)
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if isWebtileEnvName(name) {
			continue
		}
		if dir != "" && isTmpEnvName(name) {
			continue
		}
		env = append(env, kv)
	}
	if dir != "" {
		for _, name := range tmpEnvNames {
			env = append(env, name+"="+dir)
		}
	}
	return env
}

// removeProfile deletes what one browser launch left behind and then its profile directory. It runs after the browser
// process group has exited. The temporary directory of Chromium's singleton socket is looked up in launchTmp, or in
// os.TempDir() when launchTmp is empty. A non-empty launchTmp is then removed with os.Remove, never with its contents.
// A failed removal of a temporary directory is logged at debug level. A refused or failed profile removal is logged.
func (p *Pool) removeProfile(profileDir, launchTmp string) {
	tmpDir := os.TempDir()
	if launchTmp != "" {
		tmpDir = launchTmp
	}
	if err := removeChromiumTempDir(profileDir, tmpDir); err != nil {
		p.logger.Debug("remove browser temporary directory", "err", err)
	}
	if launchTmp != "" {
		if err := os.Remove(launchTmp); err != nil {
			p.logger.Debug("remove browser launch temporary directory", "err", err)
		}
	}
	if err := removeProfileDir(p.cfg.ProfileRoot, profileDir); err != nil {
		p.logger.Warn("remove browser profile directory", "err", err)
	}
}

// chromeBrowser is one running Chromium process with its proxy and profile directory. It implements
// browserSession.
type chromeBrowser struct {
	logger *slog.Logger
	// rootCtx is the chromedp context of the browser. Its Browser holds the connection to Chromium.
	rootCtx context.Context
	// sessCancel cancels the browser lifetime; allocStop and rootCancel release the chromedp contexts.
	sessCancel context.CancelFunc
	allocStop  context.CancelFunc
	rootCancel context.CancelFunc
	browser    *chromedp.Browser
	// pgid is the process group of the browser, which Stop kills with all its children. Zero names no group.
	pgid int
	// exited closes when the browser process has exited.
	exited     chan struct{}
	proxy      *Proxy
	blocks     *blockLog
	profileDir string
	// launchTmp is the per-launch temporary directory of the browser, or empty when the browser keeps the inherited one.
	launchTmp string
	userAgent string
	// userAgentMetadata is the client hints that match userAgent.
	userAgentMetadata *emulation.UserAgentMetadata
	// maxBodyBytes caps the serialized document of one render, in UTF-8 bytes.
	maxBodyBytes  int64
	unlockProfile func()
	remove        func(profileDir, launchTmp string)
	// afterCapture is a test seam. It runs after captureHTML has read and released the captured document, with the tab
	// that rendered it and the object id that held it. Production leaves it nil.
	afterCapture func(tabCtx context.Context, objectID cdpruntime.RemoteObjectID)

	stopOnce sync.Once
	stopErr  error
}

// Done returns the channel that closes when the browser process has exited.
func (b *chromeBrowser) Done() <-chan struct{} {
	return b.exited
}

// Stop kills the browser and every process of its group, waits until the group is gone, closes the proxy, and removes
// the profile directory. The directory is removed only after the group is gone, because the children write into it.
// Stop runs once; later calls return the first result.
func (b *chromeBrowser) Stop() error {
	b.stopOnce.Do(func() {
		b.sessCancel()
		b.allocStop()
		b.rootCancel()
		var errs []error
		if err := stopProcessGroup(b.pgid); err != nil {
			errs = append(errs, err)
		}
		if err := b.proxy.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close browser proxy: %w", err))
		}
		if b.unlockProfile != nil {
			b.unlockProfile()
		}
		b.remove(b.profileDir, b.launchTmp)
		b.stopErr = errors.Join(errs...)
	})
	return b.stopErr
}
