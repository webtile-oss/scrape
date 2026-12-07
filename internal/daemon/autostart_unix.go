//go:build unix

package daemon

// usableSocketPath returns socketPath, because this system serves the daemon on a Unix socket at that path.
func usableSocketPath(socketPath string) string {
	return socketPath
}
