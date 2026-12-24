package bridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atompi/mt/internal/config"
	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// waitForLinks polls until the bridge holds want registered links.
func waitForLinks(t *testing.T, env *testEnv, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		env.b.mu.Lock()
		got := len(env.b.links)
		env.b.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("registered links = %d, want %d", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStateful_OneProcessPerSession(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 0) // nothing runs before a session
	cs1 := connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	cs2 := connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 2)
	cs1.Close()
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	cs2.Close()
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_UpstreamExitEndsTheSession(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	cs := connectLegacy(t, env, nil)
	_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "crash"})
	testutil.WaitLivePIDs(t, env.PidDir, 0)
	if _, err := cs.ListTools(ctx, nil); err == nil {
		t.Error("a session whose upstream exited must fail")
	}
	cs2 := connectLegacy(t, env, nil) // a new session gets a fresh process
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	cs2.Close()
}

func TestStateful_IdleSessionsAreReclaimed(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, func(o *Options) { o.SessionTimeout = 300 * time.Millisecond })
	connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_ShutdownStopsEveryUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	connectLegacy(t, env, nil)
	connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 2)
	if err := env.stop(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_FailedFirstPostLeavesNothingBehind(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	// The SDK rejects a call that arrives before initialize before the proxy's middleware
	// runs: the answer is an SSE response carrying a JSON-RPC error, and the session is
	// closed afterwards because it never initialized.
	resp := post(t, ctx, env, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), `"error"`) {
		t.Errorf("tools/list without a session must fail; response: %s", raw)
	}
	resp = post(t, ctx, env, `not json`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("malformed body: status %d", resp.StatusCode)
	}
	waitForLinks(t, env, 0) // the SDK rejects both before the proxy's middleware; their links must not linger
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_ShutdownDuringFirstConnectLeavesNoProcess(t *testing.T) {
	env := startBridge(t, testutil.Silent, false, func(o *Options) { o.ConnectTimeout = 5 * time.Second })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := mustRequest(t, ctx, env, initializeBody, nil)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	testutil.WaitLivePIDs(t, env.PidDir, 1) // the probing process is up and the client is waiting on it
	start := time.Now()
	if err := env.stop(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("shutdown took %v while a first connect was in flight", elapsed)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_ClientGivingUpDuringFirstConnectLeavesNoProcess(t *testing.T) {
	env := startBridge(t, testutil.Silent, false, func(o *Options) { o.ConnectTimeout = 500 * time.Millisecond })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := http.DefaultClient.Do(mustRequest(t, ctx, env, initializeBody, nil)); err == nil {
		t.Fatal("the request should have been abandoned")
	}
	// The connect runs to completion on the bridge: the probe process is killed at the
	// timeout and a fresh legacy process takes over, milliseconds apart. Waiting only for
	// zero processes can land in that gap, so first wait for the abandoned session to be
	// reclaimed, which also proves the era was remembered.
	waitForLinks(t, env, 0)
	testutil.WaitLivePIDs(t, env.PidDir, 0)
	start := time.Now()
	cs := connectLegacy(t, env, nil)
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Errorf("the second connect took %v: the era was not remembered", elapsed)
	}
	cs.Close()
}

// shortenShutdown bounds Serve's wait for upstream processes in a test.
func shortenShutdown(t *testing.T, d time.Duration) {
	t.Helper()
	prev := shutdownTimeout
	shutdownTimeout = d
	t.Cleanup(func() { shutdownTimeout = prev })
}

// waitForFile polls until path exists or 10 seconds have passed.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// slowCallInFlight starts a 30s slow call on cs in the background and returns
// once the upstream is running it, with a channel closed when the call
// returns.
func slowCallInFlight(t *testing.T, env *testEnv, cs *mcp.ClientSession) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{"ms": 30000}})
	}()
	waitForFile(t, filepath.Join(env.PidDir, "slow-started"))
	return done
}

// checkTeardown asserts that stopping the bridge with a call in flight took
// well under the slow call and the shutdown bound, that Serve returned only
// once the upstream was gone, and that the log tells the same story.
func checkTeardown(t *testing.T, env *testEnv, start time.Time, call <-chan struct{}) {
	t.Helper()
	if elapsed := time.Since(start); elapsed > shutdownTimeout/2 {
		t.Errorf("stopping took %v with a call in flight, want well under the %v bound", elapsed, shutdownTimeout)
	}
	// Serve has returned, which it does only after every upstream has exited.
	if pids := testutil.LivePIDs(env.PidDir); len(pids) != 0 {
		t.Errorf("upstream processes alive after Serve returned: %v", pids)
	}
	select {
	case <-call:
	case <-time.After(5 * time.Second):
		t.Error("the in-flight call never returned")
	}
	logs := env.Logs.String()
	if !strings.Contains(logs, "upstream process exited") || !strings.Contains(logs, "reason=closed") {
		t.Errorf("no exit line with reason=closed:\n%s", logs)
	}
	if strings.Contains(logs, "did not exit in time") {
		t.Errorf("shutdown reported upstream processes that did not exit:\n%s", logs)
	}
}

// A tool call in flight must not hold the bridge open at shutdown. The SDK's
// session Close drains in-flight handlers, and the proxy's handler is parked
// on the upstream call, so ending the link cancels the call on both its
// sides: the handler returns, the drain completes, and the upstream is closed
// through the SDK's own close sequence.
func TestStateful_ShutdownEndsACallInFlight(t *testing.T) {
	shortenShutdown(t, 6*time.Second)
	env := startBridge(t, testutil.Legacy, false, nil)
	cs := connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	call := slowCallInFlight(t, env, cs)
	start := time.Now()
	if err := env.stop(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	checkTeardown(t, env, start, call)
}

// The shared link is released by closing its upstream directly, which waits
// for the upstream connection to go idle; the same cancellation makes it idle.
func TestStateless_ShutdownEndsACallInFlight(t *testing.T) {
	shortenShutdown(t, 6*time.Second)
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectModern(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	call := slowCallInFlight(t, env, cs)
	start := time.Now()
	if err := env.stop(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	checkTeardown(t, env, start, call)
}

// The cycle the cancellation must break in both directions: the drain waits
// for the proxy's handler, the handler for the upstream, the upstream for an
// elicitation answer, and the elicitation for the downstream connection,
// which closes only after the drain.
func TestStateful_ShutdownEndsAnElicitationInFlight(t *testing.T) {
	shortenShutdown(t, 6*time.Second)
	env := startBridge(t, testutil.Legacy, false, nil)
	asked := make(chan struct{})
	unblock := make(chan struct{})
	var once sync.Once
	copts := &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		once.Do(func() { close(asked) })
		<-unblock
		return nil, errors.New("the test is over")
	}}
	cs := connectLegacy(t, env, copts)
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	call := make(chan struct{})
	go func() {
		defer close(call)
		_, _ = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "elicit_legacy", Arguments: map[string]any{"message": "q"}})
	}()
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("the upstream never asked the client")
	}
	start := time.Now()
	if err := env.stop(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	checkTeardown(t, env, start, call)
	close(unblock)
}

// A client ending its session with a call in flight must not wait for that
// call: the SDK answers DELETE by closing the session, which drains its
// in-flight handlers first, so the link's calls are cancelled before the SDK
// sees the DELETE.
func TestStateful_DeleteEndsACallInFlight(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	cs := connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	call := slowCallInFlight(t, env, cs)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, env.URL, nil)
	req.Header.Set("Authorization", "Bearer "+env.Token)
	req.Header.Set("Mcp-Session-Id", cs.ID())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE did not complete while a call was in flight: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("DELETE status = %d, want 204", resp.StatusCode)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 0)
	select {
	case <-call:
	case <-time.After(5 * time.Second):
		t.Error("the in-flight call never returned")
	}
	// The exit line follows the process's exit by a moment, on the bridge's own goroutine.
	waitForLog(t, env, "reason=closed")
	if logs := env.logs(); strings.Contains(logs, "reason=error") {
		t.Errorf("the upstream was recorded as ending on its own:\n%s", logs)
	}
}

// waitForLog polls until the bridge's log contains s or 10 seconds have
// passed.
func waitForLog(t *testing.T, env *testEnv, s string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		logs := env.logs()
		if strings.Contains(logs, s) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the log never contained %q:\n%s", s, logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A link whose downstream session ended while its upstream was connecting
// must refuse that upstream: the SDK closes the session as shutdown's
// reclaim runs, and an upstream bound after finish would sit on a link
// nobody tracks, never closed. The upstream then gets neither a started
// nor an exited line, as it was never the link's to begin with.
func TestLink_SetUpstreamRefusesAFinishedLink(t *testing.T) {
	var logs bytes.Buffer
	b := &Bridge{cfg: config.Bridge{Name: "abc"}, logger: slog.New(slog.NewTextHandler(&logs, nil)), links: make(map[*link]struct{})}
	l := newLink(b, nil)
	l.finish() // the session ended before any upstream was bound
	if l.setUpstream(&upstream{}) || l.upstream() != nil {
		t.Error("a finished link accepted an upstream")
	}
	if logs.Len() != 0 {
		t.Errorf("an upstream refused by a finished link was logged:\n%s", logs.String())
	}
}

// An initialize whose upstream cannot start fails the client, is logged with
// the cause, and leaves neither a process nor a link behind.
func TestStateful_InitializeWhoseUpstreamCannotStartLeavesNothingBehind(t *testing.T) {
	env := startBridge(t, testutil.Dead, false, func(o *Options) { o.ConnectTimeout = 300 * time.Millisecond })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := testutil.ConnectLegacy(ctx, env.URL, env.Token, nil); err == nil {
		t.Fatal("a session whose upstream cannot start must not connect")
	}
	waitForLinks(t, env, 0)
	if err := env.stop(); err != nil {
		t.Fatal(err)
	}
	if pids := testutil.LivePIDs(env.PidDir); len(pids) != 0 {
		t.Errorf("upstream processes left behind: %v", pids)
	}
	logs := env.Logs.String()
	if n := strings.Count(logs, "upstream connect failed"); n != 1 || !strings.Contains(logs, "error=") {
		t.Errorf("the failed connect was not logged once with its cause (%d lines):\n%s", n, logs)
	}
	if strings.Contains(logs, "upstream process started") {
		t.Errorf("an upstream that never served was logged as started:\n%s", logs)
	}
}
