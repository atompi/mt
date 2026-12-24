package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atompi/mt/internal/config"
	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func connectModern(t *testing.T, env *testEnv, copts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	_, cs, err := testutil.ConnectModern(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestStateless_ServesModernClients(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectModern(t, env, nil)
	defer cs.Close()
	ctx := context.Background()
	got := cs.InitializeResult()
	if got.ServerInfo.Name != testutil.ServerName || got.Instructions != testutil.Instructions {
		t.Errorf("identity = %+v", got)
	}
	res, err := cs.ListTools(ctx, nil)
	if err != nil || !slices.Equal(testutil.ToolNamesOf(res.Tools), testutil.ToolNames) {
		t.Fatalf("tools = %+v, %v", res, err)
	}
	if out := testutil.Call(t, ctx, cs, "echo", map[string]any{"name": "mt"}); out != "hello mt" {
		t.Errorf("echo = %q", out)
	}
	_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "fail"})
	var werr *jsonrpc.Error
	if !errors.As(err, &werr) || werr.Code != testutil.FailCode {
		t.Errorf("error from upstream = %v, want code %d", err, testutil.FailCode)
	}
}

func TestStateless_SharesOneUpstreamProcess(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cs, err := testutil.ConnectModern(context.Background(), env.URL, env.Token, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer cs.Close()
			for range 5 {
				if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"name": "x"}}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if pids := testutil.LivePIDs(env.PidDir); len(pids) != 1 {
		t.Errorf("upstream processes = %v, want exactly one", pids)
	}
}

func TestStateless_RejectsLegacyClients(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	resp := post(t, context.Background(), env, initializeBody, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `-32022`) || !strings.Contains(string(body), "stateless") {
		t.Errorf("body = %s", body)
	}
	if _, _, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil); err == nil {
		t.Error("a legacy client must not connect to a stateless bridge")
	}
	if pids := testutil.LivePIDs(env.PidDir); len(pids) != 0 {
		t.Errorf("rejected requests started upstream processes: %v", pids)
	}
}

func TestStateless_RequestCapabilitiesReachUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	report := func(copts *mcp.ClientOptions) string {
		return testutil.Call(t, context.Background(), connectModern(t, env, copts), "echo", map[string]any{"report_client": true})
	}
	withElicitation := report(&mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}})
	without := report(nil)
	if !strings.Contains(withElicitation, `"name":"`+testutil.ClientName+`"`) {
		t.Errorf("clientInfo did not reach the upstream: %s", withElicitation)
	}
	if !strings.Contains(withElicitation, `"elicitation"`) || strings.Contains(without, `"elicitation"`) {
		t.Errorf("capabilities mismatch: with = %s, without = %s", withElicitation, without)
	}
}

func TestStateless_RestartsUpstreamAfterItExits(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectModern(t, env, nil)
	defer cs.Close()
	ctx := context.Background()
	before := testutil.WaitLivePIDs(t, env.PidDir, 1)
	_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "crash"})
	var err error
	for range 50 {
		if _, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"name": "again"}}); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("the bridge did not recover: %v", err)
	}
	after := testutil.WaitLivePIDs(t, env.PidDir, 1)
	if after[0] == before[0] {
		t.Error("the upstream was not restarted")
	}
}

func TestStateless_ForwardsListChangedAndResourceUpdates(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	watch := func() (*mcp.ClientOptions, <-chan struct{}, <-chan string) {
		changed, updated := make(chan struct{}, 8), make(chan string, 8)
		return &mcp.ClientOptions{
			ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} },
			ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) { updated <- req.Params.URI },
		}, changed, updated
	}
	copts1, _, _ := watch()
	copts2, changed2, updated2 := watch()
	ctx := context.Background()
	cs1 := connectModern(t, env, copts1)
	cs2 := connectModern(t, env, copts2)
	defer cs2.Close()
	for _, cs := range []*mcp.ClientSession{cs1, cs2} {
		if err := cs.Subscribe(ctx, &mcp.SubscribeParams{URI: testutil.ResourceURI}); err != nil {
			t.Fatal(err)
		}
	}
	cs1.Close() // one of two subscribers leaves
	testutil.Call(t, ctx, cs2, "add_tool", nil)
	recv(t, changed2, "a tools/list_changed notification")
	testutil.Call(t, ctx, cs2, "touch", nil)
	if got := recv(t, updated2, "a resources/updated notification"); got != testutil.ResourceURI {
		t.Errorf("updated URI = %q", got)
	}
}

func TestStateless_UnknownFutureVersionGetsACleanError(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2027-01-01","io.modelcontextprotocol/clientCapabilities":{}}}}`
	resp := post(t, context.Background(), env, body, map[string]string{
		"MCP-Protocol-Version": "2027-01-01",
		"Mcp-Method":           "server/discover",
	})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), `-32022`) {
		t.Errorf("status = %d, body = %s", resp.StatusCode, raw)
	}
	if out := testutil.Call(t, context.Background(), connectModern(t, env, nil), "echo", map[string]any{"name": "still"}); out != "hello still" {
		t.Errorf("the bridge stopped working after the bad version: %q", out)
	}
}

func TestStateless_LegacyUpstreamServesModernClients(t *testing.T) {
	env := startBridge(t, testutil.Legacy, true, nil)
	cs := connectModern(t, env, nil)
	defer cs.Close()
	ctx := context.Background()
	if res, err := cs.ListTools(ctx, nil); err != nil || !slices.Equal(testutil.ToolNamesOf(res.Tools), testutil.ToolNames) {
		t.Fatalf("tools = %+v, %v", res, err)
	}
	if out := testutil.Call(t, ctx, cs, "echo", map[string]any{"name": "mt"}); out != "hello mt" {
		t.Errorf("echo = %q", out)
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := cs.CallTool(callCtx, &mcp.CallToolParams{Name: "elicit_legacy", Arguments: map[string]any{"message": "q"}}); err == nil {
		t.Error("an upstream request cannot reach a stateless client; it must fail instead of hanging")
	}
}

func TestStateless_AuthRunsBeforeTheModeCheck(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	req, _ := http.NewRequest(http.MethodPost, env.URL, strings.NewReader(initializeBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a legacy request without a token: status %d, want 401", resp.StatusCode)
	}
}

func TestStateless_ForwardsProgressNotifications(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	copts, updates := collectProgress()
	cs := connectModern(t, env, copts)
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "progress", Meta: mcp.Meta{"progressToken": "tok-9"}})
	if err != nil || testutil.Text(t, res) != "done" {
		t.Fatalf("progress = %+v, %v", res, err)
	}
	for _, want := range []float64{1, 2} {
		got := recv(t, updates, "a progress notification")
		if got.token != "tok-9" || got.progress != want {
			t.Errorf("notification = %+v, want progress %v with the original token", got, want)
		}
	}
}

func TestStateless_CancelledCallCancelsUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectModern(t, env, nil)
	defer cs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{"ms": 5000}}); err == nil {
		t.Error("a cancelled call must fail")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("the cancelled call took %v", elapsed)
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
}

func TestStateless_ModernClientHandlesInputRequests(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectModern(t, env, &mcp.ClientOptions{ElicitationHandler: acceptElicitation})
	defer cs.Close()
	want := "action=accept answer=42"
	if got := testutil.Call(t, context.Background(), cs, "elicit_mrtr", map[string]any{"message": "q"}); got != want {
		t.Errorf("elicit_mrtr = %q, want %q", got, want)
	}
}

// The shared upstream belongs to the bridge, not to any session, so nothing
// reclaims it on a session ending; Serve's contract that it waits for upstream
// processes to exit must hold for it too.
func TestStateless_ShutdownStopsTheSharedUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	ctx := context.Background()
	testutil.Call(t, ctx, connectModern(t, env, nil), "echo", map[string]any{"name": "x"})
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	if err := env.stop(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if pids := testutil.LivePIDs(env.PidDir); len(pids) != 0 {
		t.Errorf("upstream processes after shutdown: %v", pids)
	}
}

// When the shared upstream exits, the link's sessions go with it: their listen
// streams end, so a client notices and listens again against the rebuilt link
// instead of sitting on a stream nothing will ever speak on. The SDK client
// reopens a resource listen only once the old one has ended, so an update
// arriving after a resubscribe proves the old listen did.
func TestStateless_ExitedUpstreamEndsItsListens(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	updated := make(chan string, 8)
	copts := &mcp.ClientOptions{ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
		updated <- req.Params.URI
	}}
	cs := connectModern(t, env, copts)
	defer cs.Close()
	ctx := context.Background()
	if err := cs.Subscribe(ctx, &mcp.SubscribeParams{URI: testutil.ResourceURI}); err != nil {
		t.Fatal(err)
	}
	_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "crash"})
	// The rebuilt upstream hears the new listen a moment after the client
	// reopens it, so touch until an update comes through.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_ = cs.Subscribe(ctx, &mcp.SubscribeParams{URI: testutil.ResourceURI})
		_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "touch"})
		select {
		case got := <-updated:
			if got != testutil.ResourceURI {
				t.Errorf("updated URI = %q", got)
			}
			return
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the client never heard from the rebuilt upstream")
		}
	}
}

func TestStateful_DualEraClientFallsBackToInitialize(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	_, cs, err := testutil.ConnectModern(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatalf("a dual-era client must fall back to initialize: %v", err)
	}
	defer cs.Close()
	if cs.InitializeResult().ProtocolVersion != "2025-11-25" {
		t.Errorf("negotiated %q, want the legacy handshake", cs.InitializeResult().ProtocolVersion)
	}
}

// A shared link exists before its proxy server does: sharedLink connects the
// upstream first, because the upstream client's handlers are the link's
// methods, and mounts the proxy only once the upstream's identity is known.
// The upstream can send a list change or a resource update in that window,
// and with no session on the link yet there is nobody to deliver either to,
// so both are dropped with a debug log rather than sent through a server
// that is not there.
func TestSharedLink_DropsNotificationsBeforeTheProxyIsMounted(t *testing.T) {
	var logs bytes.Buffer
	b := &Bridge{cfg: config.Bridge{Name: "abc"}, logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	// The state sharedLink is in between creating the link and mounting
	// its proxy.
	l := &link{b: b, done: make(chan struct{}), tokenPrefix: randomTokenPrefix(), shared: true}
	ctx := context.Background()
	for _, kind := range []string{listTools, listPrompts, listResources} {
		l.listChanged(ctx, kind)
		if !strings.Contains(logs.String(), "list change not announced") || !strings.Contains(logs.String(), "list="+kind) {
			t.Errorf("list change of %q without a proxy server was not dropped with a log:\n%s", kind, logs.String())
		}
	}
	l.sharedClientOptions().ResourceUpdatedHandler(ctx, &mcp.ResourceUpdatedNotificationRequest{
		Params: &mcp.ResourceUpdatedNotificationParams{URI: testutil.ResourceURI},
	})
	if !strings.Contains(logs.String(), "dropping notification before the proxy is mounted") {
		t.Errorf("a resource update without a proxy server was not dropped with a log:\n%s", logs.String())
	}
}

// A modern client that skips server/discover and sends a modern version
// header gets mt's plain-text 400: nothing is logged, no upstream starts
// and no link is minted for the request.
func TestStateful_ModernVersionHeaderIsRejectedByTheBridge(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
	resp := post(t, context.Background(), env, body, map[string]string{
		"MCP-Protocol-Version": "2026-07-28",
		"Mcp-Method":           "tools/list",
	})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || strings.Contains(string(raw), "jsonrpc") || !strings.Contains(string(raw), "set stateless: true") {
		t.Errorf("status = %d, body %s", resp.StatusCode, raw)
	}
	waitForLinks(t, env, 0)
	if pids := testutil.LivePIDs(env.PidDir); len(pids) != 0 {
		t.Errorf("a rejected request started upstream processes: %v", pids)
	}
	if logs := env.Logs.String(); strings.Contains(logs, "level=WARN") {
		t.Errorf("a mode rejection was logged:\n%s", logs)
	}
}

// A failed shared connect is logged once, with its cause: the request that
// triggered it fails, and the operator reading the log sees one line, not a
// warn with the cause followed by an error without it.
func TestStateless_FailedSharedConnectIsLoggedOnceWithTheCause(t *testing.T) {
	env := startBridge(t, testutil.Dead, true, func(o *Options) { o.ConnectTimeout = 300 * time.Millisecond })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := testutil.ConnectModern(ctx, env.URL, env.Token, nil); err == nil {
		t.Fatal("a bridge whose upstream cannot start must not connect")
	}
	if err := env.stop(); err != nil {
		t.Fatal(err)
	}
	logs := env.Logs.String()
	if n := strings.Count(logs, "upstream connect failed"); n != 1 {
		t.Errorf("the failed connect was logged %d times, want once:\n%s", n, logs)
	}
	if strings.Contains(logs, "no shared link") {
		t.Errorf("a second line without the cause was logged:\n%s", logs)
	}
	if !strings.Contains(logs, "connect failed") || !strings.Contains(logs, "error=") {
		t.Errorf("the failure was logged without its cause:\n%s", logs)
	}
}

// Many tokened calls at once on the shared link. Every call waits on one
// connection's counters before its response goes on, so this is the settle
// barrier under concurrency: each client's progress notifications must come
// back, in order, with its own token on its own request's stream, whatever
// the other clients' calls are doing to the counters in the meantime.
func TestStateless_ConcurrentTokenedCallsOnTheSharedLink(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	const clients, calls = 4, 5
	type observed struct {
		client int
		tokens []any
		steps  []float64
		err    error
	}
	results := make(chan observed, clients)
	var wg sync.WaitGroup
	for c := range clients {
		copts, updates := collectProgress()
		cs := connectModern(t, env, copts)
		defer cs.Close()
		wg.Go(func() {
			obs := observed{client: c}
			for i := range calls {
				token := fmt.Sprintf("tok-%d-%d", c, i)
				res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "progress", Meta: mcp.Meta{"progressToken": token}})
				if err != nil {
					obs.err = err
					break
				}
				if res == nil || len(res.Content) == 0 || res.Content[0].(*mcp.TextContent).Text != "done" {
					obs.err = fmt.Errorf("call %d returned %+v", i, res)
					break
				}
				for range 2 {
					select {
					case u := <-updates:
						obs.tokens = append(obs.tokens, u.token)
						obs.steps = append(obs.steps, u.progress)
					case <-time.After(5 * time.Second):
						obs.err = fmt.Errorf("call %d: a progress notification never arrived", i)
					}
					if obs.err != nil {
						break
					}
				}
			}
			results <- obs
		})
	}
	wg.Wait()
	close(results)
	seen := 0
	for obs := range results {
		seen++
		if obs.err != nil {
			t.Errorf("client %d: %v", obs.client, obs.err)
			continue
		}
		if len(obs.tokens) != 2*calls {
			t.Errorf("client %d saw %d notifications, want %d", obs.client, len(obs.tokens), 2*calls)
			continue
		}
		for i := range calls {
			want := fmt.Sprintf("tok-%d-%d", obs.client, i)
			if obs.tokens[2*i] != want || obs.steps[2*i] != 1 || obs.tokens[2*i+1] != want || obs.steps[2*i+1] != 2 {
				t.Errorf("client %d: call %d's notifications = %v %v, want token %s with progress 1 then 2", obs.client, i, obs.tokens[2*i:2*i+2], obs.steps[2*i:2*i+2], want)
			}
		}
	}
	if seen != clients {
		t.Errorf("%d clients reported, want %d", seen, clients)
	}
}
