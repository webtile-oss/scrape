package egress

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestWireGuardDialerCloseDuringActiveTrafficHasNoRace drives concurrent inbound packets that
// trigger gVisor's synchronous replyWithReset -> netTun.WriteNotify path while closing the
// receiving WireGuardDialer, ensuring Close tears peers down cleanly before closing netstack
// and remains idempotent without hanging.
func TestWireGuardDialerCloseDuringActiveTrafficHasNoRace(t *testing.T) {
	t.Parallel()

	const (
		iterations = 24
		senders    = 8
	)

	logger := slog.New(slog.DiscardHandler)

	for range iterations {
		keysA := newWGTestKeys(t)
		keysB := newWGTestKeys(t)

		cfgA := &WGConfig{
			PrivateKey: wgKey{b: keysA.private},
			Addresses:  []netip.Prefix{netip.MustParsePrefix("10.0.0.1/24")},
			DNS:        []netip.Addr{netip.MustParseAddr("10.0.0.2")},
			MTU:        defaultWireGuardMTU,
			Peers: []WGPeer{{
				PublicKey:  wgKey{b: keysB.public},
				Endpoint:   "127.0.0.1:9",
				AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.0.0.2/32")},
			}},
		}
		a, err := NewWireGuardDialer(context.Background(), cfgA, logger)
		if err != nil {
			t.Fatalf("NewWireGuardDialer A: %v", err)
		}

		cfgB := &WGConfig{
			PrivateKey: wgKey{b: keysB.private},
			Addresses:  []netip.Prefix{netip.MustParsePrefix("10.0.0.2/24")},
			DNS:        []netip.Addr{netip.MustParseAddr("10.0.0.2")},
			MTU:        defaultWireGuardMTU,
			Peers: []WGPeer{{
				PublicKey:  wgKey{b: keysA.public},
				Endpoint:   fmt.Sprintf("127.0.0.1:%d", wgListenPort(t, a)),
				AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32")},
			}},
		}
		b, err := NewWireGuardDialer(context.Background(), cfgB, logger)
		if err != nil {
			_ = a.Close()
			t.Fatalf("NewWireGuardDialer B: %v", err)
		}

		setEndpoint := fmt.Sprintf("public_key=%s\nendpoint=127.0.0.1:%d\n", hex.EncodeToString(keysB.public[:]), wgListenPort(t, b))
		if err := a.device.IpcSet(setEndpoint); err != nil {
			_ = b.Close()
			_ = a.Close()
			t.Fatalf("set A peer endpoint: %v", err)
		}

		// Establish handshake first via an echoed TCP connection so A's packets flow directly into B's netstack.
		ln, err := b.tnet.ListenTCPAddrPort(netip.MustParseAddrPort("10.0.0.2:7000"))
		if err != nil {
			_ = b.Close()
			_ = a.Close()
			t.Fatalf("ListenTCPAddrPort: %v", err)
		}
		acceptDone := make(chan struct{})
		go func() {
			defer close(acceptDone)
			if srvConn, acceptErr := ln.Accept(); acceptErr == nil {
				_ = srvConn.Close()
			}
		}()
		hsCtx, hsCancel := context.WithTimeout(context.Background(), 20*time.Second)
		conn, err := a.DialContext(hsCtx, "tcp", "10.0.0.2:7000")
		hsCancel()
		_ = ln.Close()
		<-acceptDone
		if err != nil {
			_ = b.Close()
			_ = a.Close()
			t.Fatalf("initial handshake dial: %v", err)
		}
		_ = conn.Close()

		// Continuously pump TCP SYNs to an unserved port on B (10.0.0.2:7999), so B's RoutineSequentialReceiver
		// synchronously invokes gVisor replyWithReset -> netTun.WriteNotify as B.Close() tears down.
		ctx, cancel := context.WithCancel(context.Background())
		var (
			wg        sync.WaitGroup
			rsts      atomic.Int32
			stormLive = make(chan struct{})
		)
		for range senders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					dialCtx, dialCancel := context.WithTimeout(ctx, 250*time.Millisecond)
					c, dialErr := a.tnet.DialContext(dialCtx, "tcp", "10.0.0.2:7999")
					dialCancel()
					if dialErr == nil {
						_ = c.Close()
					} else if rsts.Add(1) == 16 {
						close(stormLive)
					}
				}
			}()
		}

		select {
		case <-stormLive:
		case <-time.After(5 * time.Second):
		}

		closed := make(chan struct{})
		go func() {
			defer close(closed)
			if err := b.Close(); err != nil {
				t.Errorf("first b.Close(): %v", err)
			}
			if err := b.Close(); err != nil {
				t.Errorf("second b.Close(): %v", err)
			}
		}()

		select {
		case <-closed:
		case <-time.After(15 * time.Second):
			cancel()
			wg.Wait()
			_ = a.Close()
			t.Fatal("b.Close() timed out while inbound traffic was active")
		}

		cancel()
		wg.Wait()
		if err := a.Close(); err != nil {
			t.Fatalf("a.Close(): %v", err)
		}
	}
}
