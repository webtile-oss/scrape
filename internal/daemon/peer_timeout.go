package daemon

import "time"

// peerDialTimeout bounds the dial that reads a daemon's socket peer credentials.
const peerDialTimeout = 300 * time.Millisecond
