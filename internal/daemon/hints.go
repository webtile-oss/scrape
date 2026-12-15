package daemon

import "github.com/webtile-oss/scrape/internal/brand"

// StopHint returns how to stop an explicitly started daemon on goos, for a message that says "stop it (<hint>)". The
// systemd user unit exists on Linux only, so other systems get the stop command instead of a systemctl line.
func StopHint(goos string) string {
	if goos == "linux" {
		return "systemctl --user stop " + brand.BinaryName + ", or kill the serve process"
	}
	return `run "` + brand.BinaryName + ` daemon stop", or kill the serve process`
}

// restartHint returns how to restart an explicitly started daemon on goos, for a message that says "restart it (<hint>)".
func restartHint(goos string) string {
	if goos == "linux" {
		return "systemctl --user restart " + brand.BinaryName + ", or restart the serve process"
	}
	return "restart the serve process"
}
