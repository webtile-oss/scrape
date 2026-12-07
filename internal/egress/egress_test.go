package egress

import (
	"context"
	"net"
	"testing"
)

func TestDirectDialContext(t *testing.T) {
	t.Parallel()

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = listener.Close() }()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			accepted <- conn
		}
	}()

	var dialer Dialer = DirectDialer{}
	conn, err := dialer.DialContext(context.Background(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer func() { _ = conn.Close() }()

	serverConn := <-accepted
	defer func() { _ = serverConn.Close() }()
	if got, want := conn.RemoteAddr().String(), listener.Addr().String(); got != want {
		t.Errorf("remote address = %q, want %q", got, want)
	}
}
