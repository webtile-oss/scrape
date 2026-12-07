package update

import "testing"

func TestManaged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		exePath     string
		wantManager string
	}{
		{name: "homebrew cellar", exePath: "/opt/homebrew/Cellar/webtile-scrape/1.2.3/bin/webtile-scrape", wantManager: "homebrew"},
		{name: "linuxbrew", exePath: "/home/linuxbrew/.linuxbrew/bin/webtile-scrape", wantManager: "homebrew"},
		{name: "homebrew caskroom under usr local", exePath: "/usr/local/Caskroom/webtile-scrape/1.2.3/webtile-scrape", wantManager: "homebrew"},
		{name: "homebrew caskroom under opt homebrew", exePath: "/opt/homebrew/Caskroom/webtile-scrape/1.2.3/webtile-scrape", wantManager: "homebrew"},
		{name: "scoop windows backslashes", exePath: `C:\Users\me\scoop\apps\webtile-scrape\current\webtile-scrape.exe`, wantManager: "scoop"},
		{name: "scoop forward slashes", exePath: "/home/me/scoop/apps/webtile-scrape/current/webtile-scrape.exe", wantManager: "scoop"},
		{name: "scoop mixed case backslashes", exePath: `C:\Users\me\Scoop\apps\webtile-scrape\current\webtile-scrape.exe`, wantManager: "scoop"},
		{name: "scoop mixed case forward slashes", exePath: "/home/me/Scoop/apps/webtile-scrape/current/webtile-scrape.exe", wantManager: "scoop"},
		{name: "system bin", exePath: "/usr/bin/webtile-scrape", wantManager: "system package manager"},
		{name: "root bin", exePath: "/bin/webtile-scrape", wantManager: "system package manager"},
		{name: "usr sbin", exePath: "/usr/sbin/webtile-scrape", wantManager: "system package manager"},
		{name: "usr lib", exePath: "/usr/lib/webtile-scrape/webtile-scrape", wantManager: "system package manager"},
		{name: "nix store", exePath: "/nix/store/abc-webtile-scrape/bin/webtile-scrape", wantManager: "nix"},
		{name: "snap", exePath: "/snap/webtile-scrape/current/bin/webtile-scrape", wantManager: "snap"},
		{name: "go install", exePath: "/home/me/go/bin/webtile-scrape", wantManager: "go install"},
		{name: "usr local bin is standalone", exePath: "/usr/local/bin/webtile-scrape", wantManager: ""},
		{name: "home directory is standalone", exePath: "/home/me/.local/bin/webtile-scrape", wantManager: ""},
		{name: "home bin is standalone", exePath: "/home/me/bin/webtile-scrape", wantManager: ""},
		{name: "usr bin prefix only", exePath: "/home/me/usr/bin/webtile-scrape", wantManager: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			manager, hint := Managed(tt.exePath, "linux")
			if manager != tt.wantManager {
				t.Fatalf("manager = %q, want %q", manager, tt.wantManager)
			}
			if (manager == "") != (hint == "") {
				t.Fatalf("manager %q and hint %q must both be set or both empty", manager, hint)
			}
		})
	}
}
