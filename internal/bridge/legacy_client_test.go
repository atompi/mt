package bridge

// The tests in this file drive the bridge with clients of the legacy
// generation, which start with initialize and expect a session.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestBridge_ServesLegacyClients(t *testing.T) {
	for _, behavior := range []string{testutil.Dual, testutil.Legacy} {
		t.Run(behavior, func(t *testing.T) {
			env := startBridge(t, behavior, true, nil)
			_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
			if err != nil {
				t.Fatalf("a legacy client must connect: %v", err)
			}
			defer cs.Close()
			if got := cs.InitializeResult().ProtocolVersion; got != "2025-11-25" {
				t.Errorf("negotiated %q, want the version the client asked for", got)
			}
			if info := cs.InitializeResult().ServerInfo; info == nil || info.Name != testutil.ServerName {
				t.Errorf("initialize answered with %+v, want the upstream's identity", info)
			}
			if got := testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "legacy"}); got != "hello legacy" {
				t.Errorf("echo = %q", got)
			}
			testutil.WaitLivePIDs(t, env.PidDir, 1)
		})
	}
}

func TestBridge_LegacyHandshakeAssignsNoSession(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	resp := post(t, context.Background(), env, initializeBody, nil)
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize: status %d, body %s", resp.StatusCode, raw)
	}
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.Errorf("initialize assigned session id %q on a bridge that keeps no sessions", sid)
	}
	if !strings.Contains(string(raw), testutil.ServerName) {
		t.Errorf("initialize did not answer with the upstream's identity:\n%s", raw)
	}
	// A later request carries no session id, because there is none, and is served all the same.
	resp = post(t, context.Background(), env, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, map[string]string{"MCP-Protocol-Version": "2025-11-25"})
	raw, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"echo"`) {
		t.Errorf("tools/list without a session: status %d, body %s", resp.StatusCode, raw)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req, err := http.NewRequestWithContext(context.Background(), method, env.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+env.Token)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Mcp-Session-Id", "none-was-assigned")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: status %d, want 405", method, resp.StatusCode)
		}
	}
}

func TestBridge_LegacyAndModernClientsShareOneUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	legacy := connectLegacy(t, env, nil)
	defer legacy.Close()
	modern := connectModern(t, env, nil)
	defer modern.Close()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		cs   *mcp.ClientSession
	}{{"legacy", legacy}, {"modern", modern}} {
		if got := testutil.Call(t, ctx, c.cs, "echo", map[string]any{"name": c.name}); got != "hello "+c.name {
			t.Errorf("%s client: echo = %q", c.name, got)
		}
		testutil.WaitLivePIDs(t, env.PidDir, 1)
	}
}

func TestBridge_LegacyClientGetsProgressDuringTheCall(t *testing.T) {
	env := startBridge(t, testutil.Legacy, true, nil)
	copts, updates := collectProgress()
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	// The token is quoted back to the client on its own request's stream.
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "progress", Meta: mcp.Meta{"progressToken": "tok-1"}})
	if err != nil || testutil.Text(t, res) != "done" {
		t.Fatalf("a call with a progress token = %+v, %v", res, err)
	}
	for _, want := range []float64{1, 2} {
		got := recv(t, updates, "a progress notification")
		if fmt.Sprint(got.token) != "tok-1" || got.progress != want {
			t.Errorf("notification = %+v, want token tok-1 and progress %v", got, want)
		}
	}
}

// The SDK ties a handler's context to the HTTP request only for requests of
// the new protocol, and a cancellation notification from a legacy client
// lands on a different temporary session. Without mt's own plumbing the
// upstream call would run to its end.
func TestBridge_CancelledLegacyCallCancelsUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{"ms": 5000}}); err == nil {
		t.Error("a cancelled call must fail")
	}
	marker := filepath.Join(env.PidDir, "cancelled")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the upstream never observed the cancellation")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("the cancellation reached the upstream after %v", elapsed)
	}
}
