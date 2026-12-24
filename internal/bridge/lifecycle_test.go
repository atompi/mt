package bridge

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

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
