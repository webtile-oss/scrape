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

// TestExpectContinueRequestIsAnsweredAtOnce sends requests with Expect: 100-continue and keeps their bodies back, as a client
// does until it reads 100 Continue. One is refused before its body is read, and one reaches a handler that neither reads
// the body nor writes anything. Both must be answered at once with their final status, without 100 Continue and without
// waiting for the body: a drain of such a body would invite the upload.
func TestExpectContinueRequestIsAnsweredAtOnce(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	silent := Route{Path: "/x/silent", Method: http.MethodPost, Handler: func(http.ResponseWriter, *http.Request) {}}
	handler := NewHandler(Config{Service: newFakeService(), ExtraRoutes: []Route{silent}})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	tests := []struct {
		name, path, contentType, connection, wantStatus string
	}{
		{name: "refused with close", path: "/v1/scrape", contentType: "text/plain", connection: "close", wantStatus: "HTTP/1.1 415 "},
		{name: "refused with keep-alive", path: "/v1/scrape", contentType: "text/plain", connection: "keep-alive", wantStatus: "HTTP/1.1 415 "},
		{name: "silent handler", path: "/x/silent", contentType: "application/json", connection: "keep-alive", wantStatus: "HTTP/1.1 200 "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", listener.Addr().String())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			request := "POST " + tt.path + " HTTP/1.1\r\n" +
				"Host: 127.0.0.1\r\n" +
				"Content-Type: " + tt.contentType + "\r\n" +
				"Expect: 100-continue\r\n" +
				"Connection: " + tt.connection + "\r\n" +
				"Content-Length: 4096\r\n\r\n"
			start := time.Now()
			if _, err := io.WriteString(conn, request); err != nil {
				t.Fatalf("write request: %v", err)
			}
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatalf("set deadline: %v", err)
			}
			status := make([]byte, len(tt.wantStatus))
			if _, err := io.ReadFull(conn, status); err != nil {
				t.Fatalf("read status line: %v", err)
			}
			elapsed := time.Since(start)
			if string(status) != tt.wantStatus {
				t.Fatalf("first status line = %q, want %q and no 100 Continue", status, tt.wantStatus)
			}
			if elapsed >= drainBodyTimeout {
				t.Fatalf("answer took %v, want it before the %v drain window", elapsed, drainBodyTimeout)
			}
		})
	}
}
