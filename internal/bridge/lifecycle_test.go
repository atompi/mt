package bridge

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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

// A tool call in flight, from a client of either generation, must not hold
// the bridge open at shutdown. The shared link is released by closing its
// upstream directly, which waits for the upstream connection to go idle;
// ending the link cancels the call, that cancellation is what makes the
// connection idle, and the proxy's handler parked on the call returns, so its
// session closes too.
func TestBridge_ShutdownEndsACallInFlight(t *testing.T) {
	for _, c := range []struct {
		name    string
		connect func(*testing.T, *testEnv, *mcp.ClientOptions) *mcp.ClientSession
	}{{"legacy", connectLegacy}, {"modern", connectModern}} {
		t.Run(c.name, func(t *testing.T) {
			shortenShutdown(t, 6*time.Second)
			env := startBridge(t, testutil.Dual, nil)
			cs := c.connect(t, env, nil)
			testutil.WaitLivePIDs(t, env.PidDir, 1)
			call := slowCallInFlight(t, env, cs)
			start := time.Now()
			if err := env.stop(); err != nil {
				t.Fatalf("Serve returned %v", err)
			}
			checkTeardown(t, env, start, call)
		})
	}
}

// The shared connect holds the bridge's mutex, and Serve ends the lifetime
// context before it looks at the link, so a connect in flight is either
// stored and reclaimed, or fails and is never stored.
func TestBridge_ShutdownDuringTheSharedConnectLeavesNoProcess(t *testing.T) {
	env := startBridge(t, testutil.Silent, func(o *Options) { o.ConnectTimeout = 5 * time.Second })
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
	// The connect's two attempts would take 10s between them, so a bound
	// there could not tell a cancelled connect from one that ran its course.
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("shutdown took %v while a shared connect was in flight, want the connect cancelled", elapsed)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 0)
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
