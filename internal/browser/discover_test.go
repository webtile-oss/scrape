package browser

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

const (
	testHome      = "/home/tester"
	testExplicit  = "/opt/browsers/chrome"
	fakeExecMode  = fs.FileMode(0o755)
	fakePlainMode = fs.FileMode(0o644)
)

// fakeFile is a minimal os.FileInfo for fakeHost.
type fakeFile struct {
	name string
	mode fs.FileMode
}

func (f fakeFile) Name() string       { return f.name }
func (f fakeFile) Size() int64        { return 0 }
func (f fakeFile) Mode() fs.FileMode  { return f.mode }
func (f fakeFile) ModTime() time.Time { return time.Time{} }
func (f fakeFile) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFile) Sys() any           { return nil }

// fakeDirEntry implements os.DirEntry for fakeHost directory listings.
type fakeDirEntry struct {
	name string
	mode fs.FileMode
}

func (e fakeDirEntry) Name() string               { return e.name }
func (e fakeDirEntry) IsDir() bool                { return e.mode.IsDir() }
func (e fakeDirEntry) Type() fs.FileMode          { return e.mode.Type() }
func (e fakeDirEntry) Info() (os.FileInfo, error) { return fakeFile(e), nil }

// fakeHost describes a fake machine: files by path, directories by path, commands on PATH and environment variables.
type fakeHost struct {
	files    map[string]fs.FileMode
	dirs     map[string][]string
	commands map[string]string
	vars     map[string]string
}

// env builds an Env over the fake machine for the given platform and home directory.
func (h fakeHost) env(goos, home string) Env {
	return Env{
		GOOS:    goos,
		HomeDir: home,
		LookPath: func(name string) (string, error) {
			if path, ok := h.commands[name]; ok {
				return path, nil
			}
			return "", exec.ErrNotFound
		},
		Stat: func(path string) (os.FileInfo, error) {
			mode, ok := h.files[path]
			if !ok {
				return nil, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
			}
			return fakeFile{name: filepath.Base(path), mode: mode}, nil
		},
		ReadDir: func(path string) ([]os.DirEntry, error) {
			names, ok := h.dirs[path]
			if !ok {
				return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
			}
			out := make([]os.DirEntry, 0, len(names))
			for _, name := range names {
				out = append(out, fakeDirEntry{name: name, mode: fs.ModeDir | 0o755})
			}
			return out, nil
		},
		Getenv: func(key string) string { return h.vars[key] },
	}
}

func TestFindBinary(t *testing.T) {
	linuxCache := filepath.Join(testHome, ".cache", "webtile", "scrape", "browser", "chrome-headless-shell")
	windowsCache := linuxCache + ".exe"
	linuxChromiumCache := filepath.Join(testHome, ".cache", "webtile", "scrape", "browser", "chromium-headless-shell")
	windowsChromiumCache := linuxChromiumCache + ".exe"
	winPrograms := map[string]string{"ProgramFiles": `C:\Program Files`, "ProgramFiles(x86)": `C:\Program Files (x86)`}
	winLocal := map[string]string{"ProgramFiles": `C:\Program Files`, "ProgramFiles(x86)": `C:\Program Files (x86)`, "LOCALAPPDATA": `C:\Users\tester\AppData\Local`}

	tests := []struct {
		name     string
		goos     string
		home     string
		explicit string
		host     fakeHost
		want     string
		wantErr  string // substring of the error message; empty means success
	}{
		{
			name:     "explicit executable wins over PATH",
			goos:     "linux",
			home:     testHome,
			explicit: testExplicit,
			host: fakeHost{
				files:    map[string]fs.FileMode{testExplicit: fakeExecMode},
				commands: map[string]string{"chromium": "/usr/bin/chromium"},
			},
			want: testExplicit,
		},
		{
			name:     "explicit path missing",
			goos:     "linux",
			home:     testHome,
			explicit: testExplicit,
			host:     fakeHost{commands: map[string]string{"chromium": "/usr/bin/chromium"}},
			wantErr:  testExplicit,
		},
		{
			name:     "explicit path is a directory",
			goos:     "linux",
			home:     testHome,
			explicit: testExplicit,
			host:     fakeHost{files: map[string]fs.FileMode{testExplicit: fs.ModeDir | fakeExecMode}},
			wantErr:  testExplicit,
		},
		{
			name:     "explicit regular file without exec bit on linux",
			goos:     "linux",
			home:     testHome,
			explicit: testExplicit,
			host:     fakeHost{files: map[string]fs.FileMode{testExplicit: fakePlainMode}},
			wantErr:  testExplicit,
		},
		{
			name:     "explicit regular file on windows needs no exec bit",
			goos:     "windows",
			home:     testHome,
			explicit: testExplicit,
			host:     fakeHost{files: map[string]fs.FileMode{testExplicit: fakePlainMode}},
			want:     testExplicit,
		},
		{
			name: "empty explicit falls through to discovery",
			goos: "linux",
			home: testHome,
			host: fakeHost{commands: map[string]string{"chrome-headless-shell": "/usr/bin/chrome-headless-shell"}},
			want: "/usr/bin/chrome-headless-shell",
		},
		{
			name: "chrome-headless-shell on PATH",
			goos: "linux",
			home: testHome,
			host: fakeHost{commands: map[string]string{"chrome-headless-shell": "/usr/bin/chrome-headless-shell"}},
			want: "/usr/bin/chrome-headless-shell",
		},
		{
			name: "chromium-headless-shell on PATH",
			goos: "linux",
			home: testHome,
			host: fakeHost{commands: map[string]string{"chromium-headless-shell": "/usr/bin/chromium-headless-shell"}},
			want: "/usr/bin/chromium-headless-shell",
		},
		{
			name: "chrome-headless-shell on PATH beats chromium-headless-shell",
			goos: "linux",
			home: testHome,
			host: fakeHost{commands: map[string]string{
				"chromium-headless-shell": "/usr/bin/chromium-headless-shell",
				"chrome-headless-shell":   "/usr/bin/chrome-headless-shell",
			}},
			want: "/usr/bin/chrome-headless-shell",
		},
		{
			name: "headless shell on PATH beats webtile-scrape cache",
			goos: "linux",
			home: testHome,
			host: fakeHost{
				files:    map[string]fs.FileMode{linuxCache: fakeExecMode},
				commands: map[string]string{"chrome-headless-shell": "/usr/bin/chrome-headless-shell"},
			},
			want: "/usr/bin/chrome-headless-shell",
		},
		{
			name: "webtile-scrape cache file",
			goos: "linux",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{linuxCache: fakeExecMode}},
			want: linuxCache,
		},
		{
			name: "chromium-headless-shell cache file",
			goos: "linux",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{linuxChromiumCache: fakeExecMode}},
			want: linuxChromiumCache,
		},
		{
			name: "chrome-headless-shell cache beats chromium-headless-shell cache",
			goos: "linux",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				linuxCache:         fakeExecMode,
				linuxChromiumCache: fakeExecMode,
			}},
			want: linuxCache,
		},
		{
			name: "webtile-scrape cache beats system chromium",
			goos: "linux",
			home: testHome,
			host: fakeHost{
				files:    map[string]fs.FileMode{linuxCache: fakeExecMode},
				commands: map[string]string{"chromium": "/usr/bin/chromium"},
			},
			want: linuxCache,
		},
		{
			name: "non-executable webtile-scrape cache file is skipped",
			goos: "linux",
			home: testHome,
			host: fakeHost{
				files:    map[string]fs.FileMode{linuxCache: fakePlainMode},
				commands: map[string]string{"chromium": "/usr/bin/chromium"},
			},
			want: "/usr/bin/chromium",
		},
		{
			name: "empty home skips the webtile-scrape cache",
			goos: "linux",
			home: "",
			host: fakeHost{files: map[string]fs.FileMode{
				filepath.Join(".cache", "webtile", "scrape", "browser", "chrome-headless-shell"): fakeExecMode,
			}},
			wantErr: notFoundMessage,
		},
		{
			name: "windows cache file uses exe suffix",
			goos: "windows",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{windowsCache: fakePlainMode}},
			want: windowsCache,
		},
		{
			name: "windows chromium-headless-shell cache file uses exe suffix",
			goos: "windows",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{windowsChromiumCache: fakePlainMode}},
			want: windowsChromiumCache,
		},
		{
			name: "windows chrome-headless-shell cache beats chromium-headless-shell cache",
			goos: "windows",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				windowsCache:         fakePlainMode,
				windowsChromiumCache: fakePlainMode,
			}},
			want: windowsCache,
		},
		{
			name:    "windows cache without exe suffix is not found",
			goos:    "windows",
			home:    testHome,
			host:    fakeHost{files: map[string]fs.FileMode{linuxCache: fakeExecMode}},
			wantErr: notFoundMessage,
		},
		{
			name: "darwin Chromium app",
			goos: "darwin",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				"/Applications/Chromium.app/Contents/MacOS/Chromium": fakeExecMode,
			}},
			want: "/Applications/Chromium.app/Contents/MacOS/Chromium",
		},
		{
			name: "darwin Google Chrome app",
			goos: "darwin",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome": fakeExecMode,
			}},
			want: "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		},
		{
			name: "darwin Brave app is not auto-discovered",
			goos: "darwin",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser": fakeExecMode,
			}},
			wantErr: notFoundMessage,
		},
		{
			name: "darwin Edge app",
			goos: "darwin",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge": fakeExecMode,
			}},
			want: "/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
		},
		{
			name: "darwin list order picks Chromium before Chrome",
			goos: "darwin",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome": fakeExecMode,
				"/Applications/Chromium.app/Contents/MacOS/Chromium":           fakeExecMode,
			}},
			want: "/Applications/Chromium.app/Contents/MacOS/Chromium",
		},
		{
			name: "darwin app without exec bit is skipped",
			goos: "darwin",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				"/Applications/Chromium.app/Contents/MacOS/Chromium": fakePlainMode,
			}},
			wantErr: notFoundMessage,
		},
		{
			name: "darwin app paths are ignored on linux",
			goos: "linux",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				"/Applications/Chromium.app/Contents/MacOS/Chromium": fakeExecMode,
			}},
			wantErr: notFoundMessage,
		},
		{
			name: "windows Chrome under ProgramFiles",
			goos: "windows",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Program Files\Google\Chrome\Application\chrome.exe`: fakePlainMode,
				},
				vars: winPrograms,
			},
			want: `C:\Program Files\Google\Chrome\Application\chrome.exe`,
		},
		{
			name: "windows Edge under ProgramFiles(x86)",
			goos: "windows",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`: fakePlainMode,
				},
				vars: winPrograms,
			},
			want: `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		},
		{
			name: "windows Brave under ProgramFiles is not auto-discovered",
			goos: "windows",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Program Files\BraveSoftware\Brave-Browser\Application\brave.exe`: fakePlainMode,
				},
				vars: winPrograms,
			},
			wantErr: notFoundMessage,
		},
		{
			name: "windows Chrome in ProgramFiles(x86) beats Edge in ProgramFiles",
			goos: "windows",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`: fakePlainMode,
					`C:\Program Files\Microsoft\Edge\Application\msedge.exe`:      fakePlainMode,
				},
				vars: winPrograms,
			},
			want: `C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		},
		{
			name: "windows Chrome under LOCALAPPDATA",
			goos: "windows",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Users\tester\AppData\Local\Google\Chrome\Application\chrome.exe`: fakePlainMode,
				},
				vars: winLocal,
			},
			want: `C:\Users\tester\AppData\Local\Google\Chrome\Application\chrome.exe`,
		},
		{
			name: "windows Chrome under LOCALAPPDATA beats Edge in ProgramFiles",
			goos: "windows",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Users\tester\AppData\Local\Google\Chrome\Application\chrome.exe`: fakePlainMode,
					`C:\Program Files\Microsoft\Edge\Application\msedge.exe`:             fakePlainMode,
				},
				vars: winLocal,
			},
			want: `C:\Users\tester\AppData\Local\Google\Chrome\Application\chrome.exe`,
		},
		{
			name: "windows Chrome in ProgramFiles beats Chrome under LOCALAPPDATA",
			goos: "windows",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Program Files\Google\Chrome\Application\chrome.exe`:              fakePlainMode,
					`C:\Users\tester\AppData\Local\Google\Chrome\Application\chrome.exe`: fakePlainMode,
				},
				vars: winLocal,
			},
			want: `C:\Program Files\Google\Chrome\Application\chrome.exe`,
		},
		{
			name: "playwright headless shell beats system chromium and picks highest revision",
			goos: "linux",
			home: testHome,
			host: fakeHost{
				dirs: map[string][]string{
					filepath.Join(testHome, ".cache", "ms-playwright"): {
						"chromium-1255",
						"chromium_headless_shell-1248",
						"chromium_headless_shell-1255",
					},
				},
				files: map[string]fs.FileMode{
					filepath.Join(testHome, ".cache", "ms-playwright", "chromium_headless_shell-1248", "chrome-headless-shell-linux64", "chrome-headless-shell"): fakeExecMode,
					filepath.Join(testHome, ".cache", "ms-playwright", "chromium_headless_shell-1255", "chrome-headless-shell-linux64", "chrome-headless-shell"): fakeExecMode,
				},
				commands: map[string]string{"chromium": "/usr/bin/chromium"},
			},
			want: filepath.Join(testHome, ".cache", "ms-playwright", "chromium_headless_shell-1255", "chrome-headless-shell-linux64", "chrome-headless-shell"),
		},
		{
			name: "windows Edge in ProgramFiles(x86) beats Brave in ProgramFiles",
			goos: "windows",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`:       fakePlainMode,
					`C:\Program Files\BraveSoftware\Brave-Browser\Application\brave.exe`: fakePlainMode,
				},
				vars: winPrograms,
			},
			want: `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		},
		{
			name: "windows LOCALAPPDATA unset is not searched",
			goos: "windows",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Users\tester\AppData\Local\Google\Chrome\Application\chrome.exe`: fakePlainMode,
				},
				vars: winPrograms,
			},
			wantErr: notFoundMessage,
		},
		{
			name: "windows Program Files paths unset",
			goos: "windows",
			home: testHome,
			host: fakeHost{files: map[string]fs.FileMode{
				`C:\Program Files\Google\Chrome\Application\chrome.exe`: fakePlainMode,
			}},
			wantErr: notFoundMessage,
		},
		{
			name: "windows Program Files paths are ignored on linux",
			goos: "linux",
			home: testHome,
			host: fakeHost{
				files: map[string]fs.FileMode{
					`C:\Program Files\Google\Chrome\Application\chrome.exe`: fakePlainMode,
				},
				vars: winPrograms,
			},
			wantErr: notFoundMessage,
		},
		{
			name:    "nothing found on linux",
			goos:    "linux",
			home:    testHome,
			host:    fakeHost{},
			wantErr: notFoundMessage,
		},
		{
			name:    "nothing found on darwin",
			goos:    "darwin",
			home:    testHome,
			host:    fakeHost{},
			wantErr: notFoundMessage,
		},
		{
			name:    "nothing found on windows",
			goos:    "windows",
			home:    testHome,
			host:    fakeHost{vars: winPrograms},
			wantErr: notFoundMessage,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FindBinary(tt.explicit, tt.host.env(tt.goos, tt.home))
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("FindBinary() = %q, want error containing %q", got, tt.wantErr)
				}
				if code, _ := rcerr.CodeOf(err); code != rcerr.CodeBrowserUnavailable {
					t.Fatalf("code = %q, want %q", code, rcerr.CodeBrowserUnavailable)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %q does not contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("FindBinary() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("FindBinary() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFindBinarySystemCommandOrder(t *testing.T) {
	tests := []struct {
		name     string
		commands map[string]string
		want     string
	}{
		{name: "chromium", commands: map[string]string{"chromium": "/p/chromium"}, want: "/p/chromium"},
		{name: "chromium-browser", commands: map[string]string{"chromium-browser": "/p/chromium-browser"}, want: "/p/chromium-browser"},
		{name: "google-chrome", commands: map[string]string{"google-chrome": "/p/google-chrome"}, want: "/p/google-chrome"},
		{name: "google-chrome-stable", commands: map[string]string{"google-chrome-stable": "/p/google-chrome-stable"}, want: "/p/google-chrome-stable"},
		{name: "microsoft-edge", commands: map[string]string{"microsoft-edge": "/p/microsoft-edge"}, want: "/p/microsoft-edge"},
		{
			name:     "chromium-browser before google-chrome",
			commands: map[string]string{"google-chrome": "/p/google-chrome", "chromium-browser": "/p/chromium-browser"},
			want:     "/p/chromium-browser",
		},
		{
			name:     "microsoft-edge last",
			commands: map[string]string{"microsoft-edge": "/p/microsoft-edge", "google-chrome-stable": "/p/google-chrome-stable"},
			want:     "/p/google-chrome-stable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := fakeHost{commands: tt.commands}.env("linux", testHome)
			got, err := FindBinary("", env)
			if err != nil {
				t.Fatalf("FindBinary() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("FindBinary() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDefaultEnvWiresHostFunctions(t *testing.T) {
	env := DefaultEnv()
	if env.GOOS != runtime.GOOS {
		t.Fatalf("GOOS = %q, want %q", env.GOOS, runtime.GOOS)
	}
	if env.LookPath == nil || env.Stat == nil || env.ReadDir == nil || env.Getenv == nil {
		t.Fatal("DefaultEnv left a host function nil")
	}
}

func TestBraveRequiresExplicitOptIn(t *testing.T) {
	env := fakeHost{
		commands: map[string]string{"brave-browser": "/usr/bin/brave-browser"},
		files:    map[string]fs.FileMode{"/usr/bin/brave-browser": fakeExecMode},
	}.env("linux", testHome)
	if got, err := FindBinary("", env); err == nil {
		t.Fatalf("FindBinary('') = %q, want brave-browser not auto-discovered", got)
	}
	got, err := FindBinary("/usr/bin/brave-browser", env)
	if err != nil || got != "/usr/bin/brave-browser" {
		t.Fatalf("explicit FindBinary('/usr/bin/brave-browser') = (%q, %v), want explicit opt-in to succeed", got, err)
	}
}

func TestIsHeadlessShell(t *testing.T) {
	for _, p := range []string{
		"/usr/bin/chrome-headless-shell",
		"/home/tester/.cache/ms-playwright/chromium_headless_shell-1255/chrome-headless-shell-linux64/chrome-headless-shell",
		"/opt/chromium-headless-shell",
		"/opt/headless_shell",
		`C:\tools\chrome-headless-shell.exe`,
	} {
		if !IsHeadlessShell(p) {
			t.Errorf("IsHeadlessShell(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"/usr/bin/chromium", "/usr/bin/google-chrome", "/usr/bin/brave-browser"} {
		if IsHeadlessShell(p) {
			t.Errorf("IsHeadlessShell(%q) = true, want false", p)
		}
	}
}

// TestFindBinaryUsesUserCacheDir checks that the webtile-scrape browser cache is read from the user cache directory, which
// is ~/Library/Caches on macOS, and that the older <home>/.cache location still works.
func TestFindBinaryUsesUserCacheDir(t *testing.T) {
	macCache := filepath.Join(testHome, "Library", "Caches")
	macShell := filepath.Join(macCache, "webtile", "scrape", "browser", "chrome-headless-shell")
	legacyShell := filepath.Join(testHome, ".cache", "webtile", "scrape", "browser", "chrome-headless-shell")
	xdgCache := filepath.Join(testHome, "xdg-cache")
	xdgShell := filepath.Join(xdgCache, "webtile", "scrape", "browser", "chromium-headless-shell")

	tests := []struct {
		name     string
		goos     string
		cacheDir string
		files    map[string]fs.FileMode
		want     string
		wantErr  string
	}{
		{name: "macOS finds the shell in Library/Caches", goos: "darwin", cacheDir: macCache, files: map[string]fs.FileMode{macShell: fakeExecMode}, want: macShell},
		{name: "macOS still finds a shell in the older .cache folder", goos: "darwin", cacheDir: macCache, files: map[string]fs.FileMode{legacyShell: fakeExecMode}, want: legacyShell},
		{name: "the user cache directory beats the older .cache folder", goos: "darwin", cacheDir: macCache, files: map[string]fs.FileMode{macShell: fakeExecMode, legacyShell: fakeExecMode}, want: macShell},
		{name: "XDG_CACHE_HOME style cache directory is read", goos: "linux", cacheDir: xdgCache, files: map[string]fs.FileMode{xdgShell: fakeExecMode}, want: xdgShell},
		{name: "a cache directory equal to <home>/.cache is read once", goos: "linux", cacheDir: filepath.Join(testHome, ".cache"), files: map[string]fs.FileMode{legacyShell: fakeExecMode}, want: legacyShell},
		{name: "a non-executable cached shell is skipped", goos: "darwin", cacheDir: macCache, files: map[string]fs.FileMode{macShell: fakePlainMode}, wantErr: notFoundMessage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := fakeHost{files: tt.files}.env(tt.goos, testHome)
			env.CacheDir = tt.cacheDir
			got, err := FindBinary("", env)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("FindBinary() error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("FindBinary() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
