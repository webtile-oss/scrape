package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"
)

// stdinDrainTimeout bounds how long RunStdio waits, once the input has ended, for the requests that it read to be answered
// and written. It is a variable so that a test can shorten it.
var stdinDrainTimeout = 30 * time.Second

// methodCancelled is the notification with which the peer cancels one of its requests.
const methodCancelled = "notifications/cancelled"

// wireMessage holds the fields of a JSON-RPC message that RunStdio needs to track its requests.
type wireMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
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

// requestReader passes the input through and records the requests it carries in pending. When the input ends, it waits for
// the pending requests to be answered, up to stdinDrainTimeout, before it reports the end.
type requestReader struct {
	ctx     context.Context
	in      io.Reader
	pending *pendingRequests
	partial []byte // the start of a line that has not ended yet
}

// Read reads from the input and records every complete line. A partial line is recorded at the end of the input.
func (r *requestReader) Read(p []byte) (int, error) {
	n, err := r.in.Read(p)
	r.partial = append(r.partial, p[:n]...)
	for {
		end := bytes.IndexByte(r.partial, '\n')
		if end < 0 {
			break
		}
		r.pending.observeRead(r.partial[:end])
		r.partial = r.partial[end+1:]
	}
	if err != nil {
		if len(r.partial) > 0 {
			r.pending.observeRead(r.partial)
			r.partial = nil
		}
		r.pending.wait(r.ctx, stdinDrainTimeout)
	}
	return n, err
}

// responseWriter passes the output through and removes from pending the requests that each written frame answers.
type responseWriter struct {
	out     io.Writer
	pending *pendingRequests
}

// Write writes p and then removes the requests that the frames in p answer. A response is recorded only after it is
// written, so that the end of input never overtakes a response that is still being written.
func (w *responseWriter) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	for _, frame := range bytes.Split(p, []byte{'\n'}) {
		w.pending.observeWrite(frame)
	}
	return n, err
}
