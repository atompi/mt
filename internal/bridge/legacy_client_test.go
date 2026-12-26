package bridge

// The tests in this file drive the bridge with clients of the legacy
// generation, which start with initialize and expect a session.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestBridge_ServesLegacyClients(t *testing.T) {
	// A modern-only upstream is here too: the upstream's generation must not
	// change what a client of either generation can use.
	for _, behavior := range []string{testutil.Dual, testutil.Legacy, testutil.Modern} {
		t.Run(behavior, func(t *testing.T) {
			env := startBridge(t, behavior, nil)
			_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
			if err != nil {
				t.Fatalf("a legacy client must connect: %v", err)
			}
			defer cs.Close()
			got := cs.InitializeResult()
			if got.ProtocolVersion != "2025-11-25" {
				t.Errorf("negotiated %q, want the version the client asked for", got.ProtocolVersion)
			}
			if info := got.ServerInfo; info == nil || info.Name != testutil.ServerName {
				t.Errorf("initialize answered with %+v, want the upstream's identity", info)
			}
			if got.Capabilities == nil || got.Capabilities.Tools == nil {
				t.Errorf("initialize answered with capabilities %+v, want the upstream's", got.Capabilities)
			}
			if got.Instructions != testutil.Instructions {
				t.Errorf("instructions = %q, want the upstream's", got.Instructions)
			}
			if res, err := cs.ListTools(context.Background(), nil); err != nil || !slices.Equal(testutil.ToolNamesOf(res.Tools), testutil.ToolNames) {
				t.Errorf("tools = %+v, %v, want the upstream's", res, err)
			}
			if got := testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "legacy"}); got != "hello legacy" {
				t.Errorf("echo = %q", got)
			}
			testutil.WaitLivePIDs(t, env.PidDir, 1)
		})
	}
}

func TestBridge_LegacyHandshakeAssignsNoSession(t *testing.T) {
	env := startBridge(t, testutil.Dual, nil)
	resp := post(t, context.Background(), env, initializeBody, nil)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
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
	raw, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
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
	env := startBridge(t, testutil.Dual, nil)
	legacyOpts, legacyUpdates := collectProgress()
	legacy := connectLegacy(t, env, legacyOpts)
	defer legacy.Close()
	modernOpts, modernUpdates := collectProgress()
	modern := connectModern(t, env, modernOpts)
	defer modern.Close()
	ctx := context.Background()
	clients := []struct {
		name    string
		cs      *mcp.ClientSession
		updates <-chan progressUpdate
	}{{"legacy", legacy, legacyUpdates}, {"modern", modern, modernUpdates}}
	for _, c := range clients {
		if got := testutil.Call(t, ctx, c.cs, "echo", map[string]any{"name": c.name}); got != "hello "+c.name {
			t.Errorf("%s client: echo = %q", c.name, got)
		}
		testutil.WaitLivePIDs(t, env.PidDir, 1)
	}

	// A tokened call from each client at once: the notifications quoting a
	// call's token go to the client that minted it, on that client's own
	// request stream, with the two calls interleaved on the one upstream.
	type heard struct {
		client string
		tokens []any
		steps  []float64
		err    error
	}
	results := make(chan heard, len(clients))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Go(func() {
			<-start
			h := heard{client: c.name}
			res, err := c.cs.CallTool(ctx, &mcp.CallToolParams{Name: "progress", Meta: mcp.Meta{"progressToken": "tok-" + c.name}})
			if err != nil || res == nil || len(res.Content) == 0 || res.Content[0].(*mcp.TextContent).Text != "done" {
				h.err = fmt.Errorf("the call returned %+v, %v", res, err)
			}
			for range 2 {
				if h.err != nil {
					break
				}
				select {
				case u := <-c.updates:
					h.tokens = append(h.tokens, u.token)
					h.steps = append(h.steps, u.progress)
				case <-time.After(5 * time.Second):
					h.err = errors.New("a progress notification never arrived")
				}
			}
			results <- h
		})
	}
	close(start)
	wg.Wait()
	close(results)
	for h := range results {
		if h.err != nil {
			t.Errorf("%s client: %v", h.client, h.err)
			continue
		}
		want := "tok-" + h.client
		if len(h.tokens) != 2 || h.tokens[0] != want || h.tokens[1] != want || h.steps[0] != 1 || h.steps[1] != 2 {
			t.Errorf("%s client heard %v %v, want two notifications with token %s and progress 1 then 2", h.client, h.tokens, h.steps, want)
		}
	}
	// Neither hears anything of the other's call: with both returned and
	// their own notifications in, no notification is left on either stream.
	for _, c := range clients {
		select {
		case u := <-c.updates:
			t.Errorf("%s client heard a notification it was not sent: %+v", c.name, u)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func TestBridge_LegacyClientGetsProgressDuringTheCall(t *testing.T) {
	env := startBridge(t, testutil.Legacy, nil)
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
	env := startBridge(t, testutil.Dual, nil)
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

func TestBridge_LegacySubscriptionIsRefused(t *testing.T) {
	// A legacy upstream leg: a forwarded unsubscribe would reach the process
	// here, where on a modern leg the SDK client answers it without asking.
	env := startBridge(t, testutil.Legacy, nil)
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	ctx := context.Background()
	err := cs.Subscribe(ctx, &mcp.SubscribeParams{URI: testutil.ResourceURI})
	if err == nil || !strings.Contains(err.Error(), "subscriptions cannot reach") {
		t.Errorf("subscribe = %v, want an error saying subscriptions cannot reach a legacy client", err)
	} else {
		assertRefusalCode(t, "subscribe", err)
	}
	err = cs.Unsubscribe(ctx, &mcp.UnsubscribeParams{URI: testutil.ResourceURI})
	if err == nil || !strings.Contains(err.Error(), "subscriptions cannot reach") {
		t.Errorf("unsubscribe = %v, want an error saying subscriptions cannot reach a legacy client", err)
	} else {
		assertRefusalCode(t, "unsubscribe", err)
	}
	// Nothing may have reached the upstream either: a subscribe would never
	// be released, and an unsubscribe would end every listen on the URI.
	env.b.mu.Lock()
	l := env.b.shared
	env.b.mu.Unlock()
	l.subMu.Lock()
	defer l.subMu.Unlock()
	if len(l.subs) != 0 {
		t.Errorf("the upstream was subscribed to %v", slices.Collect(maps.Keys(l.subs)))
	}
	if _, err := os.Stat(filepath.Join(env.PidDir, "unsubscribed")); err == nil {
		t.Error("the upstream was asked to unsubscribe")
	}
}

// assertRefusalCode checks that a refusal reaches the client with the code of
// Invalid request. The SDK sends an error that carries no code of its own as
// Internal error, which a client logs as a fault in the server.
func assertRefusalCode(t *testing.T, what string, err error) {
	t.Helper()
	var jerr *jsonrpc.Error
	if !errors.As(err, &jerr) {
		t.Errorf("%s = %v, want a JSON-RPC error with a code", what, err)
		return
	}
	if jerr.Code != -32600 {
		t.Errorf("%s = JSON-RPC code %d, want -32600 Invalid request: %v", what, jerr.Code, err)
	}
}

func TestBridge_LegacyClientIsToldWhenTheUpstreamNeedsInput(t *testing.T) {
	env := startBridge(t, testutil.Dual, nil)
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "elicit_mrtr", Arguments: map[string]any{"message": "q"}})
	if err == nil || !strings.Contains(err.Error(), "needs input") {
		t.Fatalf("elicit_mrtr = %v, want an error saying the upstream needs input", err)
	}
	assertRefusalCode(t, "elicit_mrtr", err)
}

// A result that reports input required while asking for nothing is the server
// shedding load; a client can only be told by an error.
func TestBridge_LoadSheddingIsAnError(t *testing.T) {
	env := startBridge(t, testutil.Dual, nil)
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "shed"})
	if err == nil || !strings.Contains(err.Error(), "the server is busy, retry later") {
		t.Errorf("err = %v, want the load-shedding error", err)
	} else {
		assertRefusalCode(t, "shed", err)
	}
}

// A tools/call that already carries inputResponses and requestState, which is
// what a client's own retry arrives with, must reach the upstream with them.
func TestBridge_ForwardsInputResponsesAlreadyOnTheRequest(t *testing.T) {
	env := startBridge(t, testutil.Dual, nil)
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:           "elicit_mrtr",
		Arguments:      map[string]any{"message": "q"},
		InputResponses: mcp.InputResponseMap{"q": &mcp.ElicitResult{Action: "accept", Content: map[string]any{"answer": "42"}}},
		RequestState:   "s1",
	})
	if err != nil {
		t.Fatalf("a call carrying its own inputResponses: %v", err)
	}
	if got := testutil.Text(t, res); got != "action=accept answer=42" {
		t.Errorf("elicit_mrtr = %q, want the answer the request already carried", got)
	}
}
