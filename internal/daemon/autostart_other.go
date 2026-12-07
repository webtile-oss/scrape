//go:build !unix

package daemon

// usableSocketPath returns "", because this system serves the daemon over TCP only. A socket path is then never probed
// or spawned.
func usableSocketPath(string) string {
	return ""
}
