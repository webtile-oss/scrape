package mcpserver

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// noticeText is the notice of these tests.
const noticeText = "Update available: webtile-scrape 1.0.1 (installed: 1.0.0)."

// requireNotice fails the test unless result is a success with the normal text item followed by the notice item, and
// without structured content.
func requireNotice(t *testing.T, result *mcp.CallToolResult, want string) {
	t.Helper()
	if result.IsError {
		t.Fatalf("IsError = true, want a success result")
	}
	if result.StructuredContent != nil {
		t.Errorf("StructuredContent = %v, want none", result.StructuredContent)
	}
	if len(result.Content) != 2 {
		t.Fatalf("len(Content) = %d, want 2 (the tool text and the notice)", len(result.Content))
	}
	if _, ok := result.Content[0].(*mcp.TextContent); !ok {
		t.Fatalf("Content[0] is %T, want *mcp.TextContent", result.Content[0])
	}
	notice, ok := result.Content[1].(*mcp.TextContent)
	if !ok || notice.Text != want {
		t.Fatalf("Content[1] = %#v, want the notice %q", result.Content[1], want)
	}
}

// requireNoNotice fails the test unless result is a success with only the normal text item.
func requireNoNotice(t *testing.T, result *mcp.CallToolResult) {
	t.Helper()
	if result.IsError {
		t.Fatalf("IsError = true, want a success result")
	}
	if len(result.Content) != 1 {
		t.Fatalf("len(Content) = %d, want 1 (no notice)", len(result.Content))
	}
}

func TestNoticeGoesOnFirstSuccessfulResultOnly(t *testing.T) {
	t.Parallel()

	var asked atomic.Int32
	server := NewServerWithOptions(okService(), "test", Options{Notice: func() string {
		asked.Add(1)
		return noticeText
	}})
	session := connect(t, server)

	failed := callTool(t, session, toolMap, `{"url":""}`)
	if !failed.IsError {
		t.Fatal("an empty url must fail")
	}
	if len(failed.Content) != 1 {
		t.Fatalf("error result carries %d content items, want 1: the notice is not for errors", len(failed.Content))
	}
	if n := asked.Load(); n != 0 {
		t.Fatalf("notice was asked for after an error result: %d times, want 0", n)
	}

	requireNotice(t, callTool(t, session, toolMap, `{"url":"https://example.test/"}`), noticeText)
	requireNoNotice(t, callTool(t, session, toolMap, `{"url":"https://example.test/"}`))
	if n := asked.Load(); n != 1 {
		t.Fatalf("notice was asked for %d times, want 1", n)
	}
}

func TestNoticeWaitsForTextAndIsGivenOnce(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := NewServerWithOptions(okService(), "test", Options{Notice: func() string {
		if calls.Add(1) == 1 {
			return ""
		}
		return noticeText
	}})
	session := connect(t, server)

	requireNoNotice(t, callTool(t, session, toolMap, `{"url":"https://example.test/"}`))
	requireNotice(t, callTool(t, session, toolMap, `{"url":"https://example.test/"}`), noticeText)
	requireNoNotice(t, callTool(t, session, toolMap, `{"url":"https://example.test/"}`))
}

func TestNoticeIsGivenOnceUnderConcurrentCalls(t *testing.T) {
	t.Parallel()

	server := NewServerWithOptions(okService(), "test", Options{Notice: func() string { return noticeText }})
	session := connect(t, server)

	const calls = 8
	var (
		mu        sync.Mutex
		carriers  int
		wg        sync.WaitGroup
		callError error
	)
	for range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      toolMap,
				Arguments: json.RawMessage(`{"url":"https://example.test/"}`),
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				callError = err
				return
			}
			if len(result.Content) == 2 {
				carriers++
			}
		}()
	}
	wg.Wait()
	if callError != nil {
		t.Fatalf("CallTool: %v", callError)
	}
	if carriers != 1 {
		t.Fatalf("%d of %d concurrent results carried the notice, want exactly 1", carriers, calls)
	}
}

func TestNoNoticeFunctionAddsNothing(t *testing.T) {
	t.Parallel()

	session := connect(t, NewServer(okService(), "test"))
	requireNoNotice(t, callTool(t, session, toolMap, `{"url":"https://example.test/"}`))
}

func TestInstructionsAreSentOnlyWhenSet(t *testing.T) {
	t.Parallel()

	const instructions = "A newer webtile-scrape release is available. Mention it to the user at a natural point."
	withInstructions := connect(t, NewServerWithOptions(okService(), "test", Options{Instructions: instructions}))
	if got := withInstructions.InitializeResult().Instructions; got != instructions {
		t.Fatalf("Instructions = %q, want %q", got, instructions)
	}
	without := connect(t, NewServer(okService(), "test"))
	if got := without.InitializeResult().Instructions; got != "" {
		t.Fatalf("Instructions = %q without an option, want none", got)
	}
}

// TestSessionNoticeComesBackAfterTheRepeatInterval checks that the notice is given with the first successful result, not
// again before every has passed since it was last given, and again once it has, so an offer the user put off returns.
func TestSessionNoticeComesBackAfterTheRepeatInterval(t *testing.T) {
	t.Parallel()

	clock := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	n := &sessionNotice{text: func() string { return noticeText }, every: time.Hour, now: func() time.Time { return clock }}
	steps := []struct {
		advance time.Duration
		want    string
	}{
		{0, noticeText},
		{time.Minute, ""},
		{58 * time.Minute, ""},
		{time.Minute, noticeText},
		{30 * time.Minute, ""},
		{2 * time.Hour, noticeText},
	}
	for i, step := range steps {
		clock = clock.Add(step.advance)
		if got := n.take(); got != step.want {
			t.Fatalf("step %d (+%v): take() = %q, want %q", i, step.advance, got, step.want)
		}
	}
}

// TestSessionNoticeWithoutIntervalIsGivenOnce keeps the one-shot behaviour for a zero interval.
func TestSessionNoticeWithoutIntervalIsGivenOnce(t *testing.T) {
	t.Parallel()

	clock := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	n := &sessionNotice{text: func() string { return noticeText }, now: func() time.Time { return clock }}
	if got := n.take(); got != noticeText {
		t.Fatalf("first take() = %q, want the notice", got)
	}
	clock = clock.Add(48 * time.Hour)
	if got := n.take(); got != "" {
		t.Fatalf("second take() = %q, want none", got)
	}
}

// TestSessionNoticeDoesNotStartTheIntervalWithoutText checks that a session whose notice is not known yet gives it with the
// first successful result after it becomes known, not an interval later.
func TestSessionNoticeDoesNotStartTheIntervalWithoutText(t *testing.T) {
	t.Parallel()

	clock := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	text := ""
	n := &sessionNotice{text: func() string { return text }, every: time.Hour, now: func() time.Time { return clock }}
	if got := n.take(); got != "" {
		t.Fatalf("take() before the text is known = %q, want none", got)
	}
	text = noticeText
	clock = clock.Add(time.Minute)
	if got := n.take(); got != noticeText {
		t.Fatalf("take() once the text is known = %q, want the notice", got)
	}
}
