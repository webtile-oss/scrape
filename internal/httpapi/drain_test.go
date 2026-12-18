package httpapi

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRefusedRequestIsAnsweredBeforeClose sends a request that is refused before its body is read, with Connection: close and
// a body of a few KiB, over a raw TCP connection. The client must read the whole status line and then see the end of the
// stream, not a connection reset, which is what Windows reports when the server closes with unread request bytes.
func TestRefusedRequestIsAnsweredBeforeClose(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{Handler: NewHandler(Config{Service: newFakeService()}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}

	body := strings.Repeat("x", 4<<10)
	request := "POST /v1/scrape HTTP/1.1\r\n" +
		"Host: 127.0.0.1\r\n" +
		"Content-Type: text/plain\r\n" +
		"Connection: close\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write request: %v", err)
	}

	var received []byte
	chunk := make([]byte, 4096)
	var readErr error
	for {
		n, err := conn.Read(chunk)
		received = append(received, chunk[:n]...)
		if err != nil {
			readErr = err
			break
		}
	}
	if !strings.HasPrefix(string(received), "HTTP/1.1 415 ") {
		t.Fatalf("response = %q, want the 415 status line before the close", received)
	}
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("read after the response ended with %v, want io.EOF (a reset loses the response on Windows)", readErr)
	}
}

// TestRefusedRequestIsAnsweredWhenBodyArrivesLate sends the same refused request, but the body follows the headers after 100
// ms, inside the drain window. The client must still read the status line and then see io.EOF.
func TestRefusedRequestIsAnsweredWhenBodyArrivesLate(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{Handler: NewHandler(Config{Service: newFakeService()}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}

	body := strings.Repeat("x", 4<<10)
	head := "POST /v1/scrape HTTP/1.1\r\n" +
		"Host: 127.0.0.1\r\n" +
		"Content-Type: text/plain\r\n" +
		"Connection: close\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n"
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatalf("write headers: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := io.WriteString(conn, body); err != nil {
		t.Fatalf("write body: %v", err)
	}

	var received []byte
	chunk := make([]byte, 4096)
	var readErr error
	for {
		n, err := conn.Read(chunk)
		received = append(received, chunk[:n]...)
		if err != nil {
			readErr = err
			break
		}
	}
	if !strings.HasPrefix(string(received), "HTTP/1.1 415 ") {
		t.Fatalf("response = %q, want the 415 status line before the close", received)
	}
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("read after the response ended with %v, want io.EOF", readErr)
	}
}
