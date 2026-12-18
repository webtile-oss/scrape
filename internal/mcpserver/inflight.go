package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stdinDrainTimeout bounds how long RunStdio waits, once the input has ended, for the requests that it read to be answered
// and written. It is a variable so that a test can shorten it.
var stdinDrainTimeout = 30 * time.Second

// methodCancelled is the notification with which the peer cancels one of its requests.
const methodCancelled = "notifications/cancelled"

// methodInitialize is the request that negotiates the protocol version of the session.
const methodInitialize = "initialize"

// wireMessage holds the fields of a JSON-RPC message that RunStdio needs to track its requests.
type wireMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
}

// negotiation records the protocol version of the session from the server's own initialize result, so that the line checks
// know whether the SDK accepts a batch array. The SDK sets its own copy of the version on another goroutine when initialize
// completes, so a batch that reaches it before that point can still end the session on a version that refuses batches.
type negotiation struct {
	mu      sync.Mutex
	initIDs map[string]bool // the IDs of the initialize requests passed to the SDK
	version string          // result.protocolVersion of the first initialize result written, or ""
}

// newNegotiation returns a negotiation with no version known.
func newNegotiation() *negotiation {
	return &negotiation{initIDs: make(map[string]bool)}
}

// observeRead records the IDs of the initialize requests in one line of input.
func (n *negotiation) observeRead(line []byte) {
	for _, msg := range messagesIn(line) {
		if msg.Method != methodInitialize {
			continue
		}
		if key, ok := idKey(msg.ID); ok {
			n.mu.Lock()
			n.initIDs[key] = true
			n.mu.Unlock()
		}
	}
}

// observeWrite records result.protocolVersion of the first successful response to an initialize request in one frame of
// output. It runs before the frame is written, so a client that has read the result never finds the version unknown.
func (n *negotiation) observeWrite(frame []byte) {
	if !bytes.Contains(frame, []byte(`"protocolVersion"`)) {
		return
	}
	for _, msg := range messagesIn(frame) {
		key, ok := idKey(msg.ID)
		if !ok || msg.Method != "" || len(msg.Result) == 0 {
			continue
		}
		var result struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(msg.Result, &result) != nil || result.ProtocolVersion == "" {
			continue
		}
		n.mu.Lock()
		if n.initIDs[key] && n.version == "" {
			n.version = result.ProtocolVersion
		}
		n.mu.Unlock()
	}
}

// batchesAllowed reports whether the negotiated protocol version is known and accepts JSON-RPC batches. Only 2024-11-05
// and 2025-03-26 do; before the initialize result is written, no version is known.
func (n *negotiation) batchesAllowed() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch n.version {
	case "2024-11-05", "2025-03-26":
		return true
	default:
		return false
	}
}

// pendingRequests holds the IDs of the requests that RunStdio has read and not answered yet. A request leaves the set when
// its response is written, or when the peer cancels it. A cancelled request is not waited for, although the SDK still writes
// its isError response. The set lets the end of input wait for the other answers instead of cancelling the calls that are
// still running.
type pendingRequests struct {
	mu      sync.Mutex
	ids     map[string]bool
	settled chan struct{} // signalled without blocking whenever a request leaves the set
}

// newPendingRequests returns an empty set.
func newPendingRequests() *pendingRequests {
	return &pendingRequests{ids: make(map[string]bool), settled: make(chan struct{}, 1)}
}

// observeRead records the requests and cancellations in one line of input.
func (p *pendingRequests) observeRead(line []byte) {
	for _, msg := range messagesIn(line) {
		key, hasID := idKey(msg.ID)
		switch {
		case msg.Method == methodCancelled:
			var params struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(msg.Params, &params) == nil {
				if cancelled, ok := idKey(params.RequestID); ok {
					p.remove(cancelled)
				}
			}
		case msg.Method != "" && hasID:
			p.mu.Lock()
			p.ids[key] = true
			p.mu.Unlock()
		}
	}
}

// observeWrite removes the responses in one written frame from the set.
func (p *pendingRequests) observeWrite(frame []byte) {
	for _, msg := range messagesIn(frame) {
		if key, hasID := idKey(msg.ID); msg.Method == "" && hasID {
			p.remove(key)
		}
	}
}

// has reports whether the request with the canonical ID key is still waiting for its answer.
func (p *pendingRequests) has(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ids[key]
}

// remove deletes key from the set and signals a waiter.
func (p *pendingRequests) remove(key string) {
	p.mu.Lock()
	delete(p.ids, key)
	p.mu.Unlock()
	select {
	case p.settled <- struct{}{}:
	default:
	}
}

// wait returns when the set is empty, when limit has passed, or when ctx is done.
func (p *pendingRequests) wait(ctx context.Context, limit time.Duration) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		p.mu.Lock()
		empty := len(p.ids) == 0
		p.mu.Unlock()
		if empty {
			return
		}
		select {
		case <-p.settled:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// messagesIn returns the JSON-RPC messages of one line of input or output: a single message, or a batch array. A line
// that is neither is ignored.
func messagesIn(line []byte) []wireMessage {
	var single wireMessage
	if err := json.Unmarshal(line, &single); err == nil {
		return []wireMessage{single}
	}
	var batch []wireMessage
	if err := json.Unmarshal(line, &batch); err == nil {
		return batch
	}
	return nil
}

// idKey returns a canonical key for the JSON-RPC ID raw, so that the same ID written in different ways matches. It reports
// false when raw is absent or null.
func idKey(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", false
	}
	return string(canonical), true
}

// readChunkBytes is the largest read from the input at a time.
const readChunkBytes = 32 << 10

// errLineTooLarge ends the input when one line is longer than the SDK accepts in one frame. It has the text of the SDK's
// own error for that case, so the session fails as it did before lines were checked here.
var errLineTooLarge = errors.New("inbound JSON-RPC frame exceeded the configured maximum line length")

// requestReader reads the input one line at a time. It passes a line to the SDK when the SDK can take it, records the
// requests of that line in pending, and answers any other line through frames without passing it on. When the input
// ends, it waits for the pending requests to be answered, up to stdinDrainTimeout, before it reports the end.
type requestReader struct {
	ctx     context.Context
	in      io.Reader
	pending *pendingRequests
	session *negotiation
	frames  *responseWriter
	partial []byte // the start of a line that has not ended yet
	ready   []byte // the accepted lines that the SDK has not read yet
	readErr error  // the error that ends the input, reported once ready is empty
}

// Read returns accepted lines. Once the input has ended and every accepted line is read, it waits for the pending requests
// and reports the end.
func (r *requestReader) Read(p []byte) (int, error) {
	for len(r.ready) == 0 && r.readErr == nil {
		r.fill()
	}
	if len(r.ready) > 0 {
		n := copy(p, r.ready)
		r.ready = r.ready[n:]
		return n, nil
	}
	r.pending.wait(r.ctx, stdinDrainTimeout)
	return 0, r.readErr
}

// fill reads one chunk of input and sorts the complete lines in it. It sets readErr when the input ends or a line is
// longer than errLineTooLarge allows.
func (r *requestReader) fill() {
	var chunk [readChunkBytes]byte
	n, err := r.in.Read(chunk[:])
	r.partial = append(r.partial, chunk[:n]...)
	for {
		end := bytes.IndexByte(r.partial, '\n')
		if end < 0 {
			break
		}
		if end > mcp.DefaultMaxLineLength {
			r.readErr = errLineTooLarge
			r.partial = nil
			return
		}
		r.accept(r.partial[:end])
		r.partial = r.partial[end+1:]
	}
	if len(r.partial) > mcp.DefaultMaxLineLength {
		r.readErr = errLineTooLarge
		r.partial = nil
		return
	}
	if err != nil {
		if len(r.partial) > 0 {
			r.accept(r.partial)
			r.partial = nil
		}
		r.readErr = err
	}
}

// accept handles one line of input. An empty line is skipped, and a line that the SDK cannot take is answered through
// frames. Any other line is recorded as pending and queued for the SDK.
func (r *requestReader) accept(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	if frame := lineRejection(line, r.session.batchesAllowed, r.pending.has); frame != nil {
		r.frames.reject(frame)
		return
	}
	r.session.observeRead(line)
	r.pending.observeRead(line)
	r.ready = append(r.ready, line...)
	r.ready = append(r.ready, '\n')
}

// responseWriter passes the output through and removes from pending the requests that each written frame answers. Its
// lock keeps each frame whole when the SDK and the line checks write at the same time.
type responseWriter struct {
	mu      sync.Mutex
	out     io.Writer
	pending *pendingRequests
	session *negotiation
}

// Write writes p and then removes the requests that the frames in p answer. A response is recorded only after it is
// written, so that the end of input never overtakes a response that is still being written. The negotiated protocol
// version is recorded before the write, so that a batch sent after the client read the initialize result is judged by it.
func (w *responseWriter) Write(p []byte) (int, error) {
	for _, frame := range bytes.Split(p, []byte{'\n'}) {
		w.session.observeWrite(frame)
	}
	n, err := w.write(p)
	for _, frame := range bytes.Split(p, []byte{'\n'}) {
		w.pending.observeWrite(frame)
	}
	return n, err
}

// reject writes one error response frame. It does not change pending, because the request it answers was never recorded.
func (w *responseWriter) reject(frame []byte) {
	_, _ = w.write(frame)
}

// write writes p to the output while it holds the lock.
func (w *responseWriter) write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}
