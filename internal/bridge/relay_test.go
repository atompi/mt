package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atompi/mt/internal/config"
	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestStateful_InitializeMirrorsUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	got := cs.InitializeResult()
	if got.ServerInfo.Name != testutil.ServerName || got.ServerInfo.Version != testutil.ServerVersion {
		t.Errorf("serverInfo = %+v", got.ServerInfo)
	}
	if got.Instructions != testutil.Instructions || got.Capabilities.Tools == nil || got.ProtocolVersion != "2025-11-25" {
		t.Errorf("initialize result = %+v", got)
	}
}

func TestStateful_ForwardsToolRequests(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	_, cs, err := testutil.ConnectLegacy(ctx, env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToolNamesOf(res.Tools); !slices.Equal(got, testutil.ToolNames) {
		t.Errorf("tools = %v", got)
	}
	if got := testutil.Call(t, ctx, cs, "echo", map[string]any{"name": "mt"}); got != "hello mt" {
		t.Errorf("echo = %q", got)
	}
	_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "fail"})
	var werr *jsonrpc.Error
	if !errors.As(err, &werr) || werr.Code != testutil.FailCode {
		t.Errorf("error from upstream = %v, want code %d", err, testutil.FailCode)
	}
}

func TestStateful_RequestLogNamesTheMethodAndTool(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	cs := connectLegacy(t, env, nil)
	testutil.Call(t, ctx, cs, "echo", map[string]any{"name": "mt"})
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	// The bridge logs the exit while tearing the link down, so the log is
	// only quiescent once Serve has returned.
	if err := env.stop(); err != nil {
		t.Fatal(err)
	}
	var request, exit bool
	for _, line := range strings.Split(env.Logs.String(), "\n") {
		if strings.Contains(line, "method=tools/call") && strings.Contains(line, "name=echo") {
			request = true
		}
		if strings.Contains(line, "upstream process exited") && strings.Contains(line, "reason=closed") {
			exit = true
		}
	}
	if !request {
		t.Errorf("no request line names the method and the tool:\n%s", env.Logs.String())
	}
	if !exit {
		t.Errorf("no exit line carries reason=closed:\n%s", env.Logs.String())
	}
}

func TestStateful_ForwardsPromptsResourcesAndCompletion(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	_, cs, err := testutil.ConnectLegacy(ctx, env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	prompts, err := cs.ListPrompts(ctx, nil)
	// The description lives on the prompt itself; the SDK's getPrompt result
	// carries only what the upstream handler returned.
	if err != nil || len(prompts.Prompts) != 1 || prompts.Prompts[0].Name != "greet" || prompts.Prompts[0].Description != "greeting prompt" {
		t.Fatalf("prompts = %+v, %v", prompts, err)
	}
	p, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "greet", Arguments: map[string]string{"name": "mt"}})
	if err != nil || p.Messages[0].Content.(*mcp.TextContent).Text != "Hello mt" {
		t.Errorf("prompt = %+v, %v", p, err)
	}
	resources, err := cs.ListResources(ctx, nil)
	if err != nil || len(resources.Resources) != 1 || resources.Resources[0].URI != testutil.ResourceURI {
		t.Errorf("resources = %+v, %v", resources, err)
	}
	templates, err := cs.ListResourceTemplates(ctx, nil)
	if err != nil || len(templates.ResourceTemplates) != 1 || templates.ResourceTemplates[0].URITemplate != "test://users/{id}" {
		t.Errorf("templates = %+v, %v", templates, err)
	}
	doc, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: testutil.ResourceURI})
	if err != nil || doc.Contents[0].Text != testutil.DocBody {
		t.Errorf("resource = %+v, %v", doc, err)
	}
	completion, err := cs.Complete(ctx, &mcp.CompleteParams{
		Ref:      &mcp.CompleteReference{Type: "ref/prompt", Name: "greet"},
		Argument: mcp.CompleteParamsArgument{Name: "name", Value: "m"},
	})
	if err != nil || !slices.Equal(completion.Completion.Values, []string{"alpha", "beta"}) {
		t.Errorf("completion = %+v, %v", completion, err)
	}
	if err := cs.Ping(ctx, nil); err != nil {
		t.Errorf("ping: %v", err)
	}
	if err := cs.SetLoggingLevel(ctx, &mcp.SetLoggingLevelParams{Level: "debug"}); err != nil {
		t.Errorf("logging/setLevel: %v", err)
	}
}

func TestStateful_PassesRequestMetadataThrough(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	_, cs, err := testutil.ConnectLegacy(ctx, env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	out, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "echo",
		Arguments: map[string]any{"report_meta": true},
		Meta:      mcp.Meta{"com.example/trace": "t1", "progressToken": "pt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(testutil.Text(t, out)), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["com.example/trace"] != "t1" {
		t.Errorf("custom _meta key did not reach the upstream: %v", meta)
	}
	token, _ := meta["progressToken"].(string)
	if token == "" || token == "pt" {
		t.Errorf("progressToken = %v, want a token minted by the proxy", meta["progressToken"])
	}
}

func TestStateful_ClientCapabilitiesReachUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	report := func(copts *mcp.ClientOptions) string {
		_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		return testutil.Call(t, context.Background(), cs, "echo", map[string]any{"report_client": true})
	}
	withElicitation := report(&mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}})
	without := report(nil)
	for name, got := range map[string]string{"with elicitation": withElicitation, "without": without} {
		if !strings.Contains(got, `"name":"`+testutil.ClientName+`"`) {
			t.Errorf("%s: clientInfo did not reach the upstream: %s", name, got)
		}
	}
	if !strings.Contains(withElicitation, `"elicitation"`) || strings.Contains(without, `"elicitation"`) {
		t.Errorf("capabilities mismatch: with = %s, without = %s", withElicitation, without)
	}
}

func TestStateful_CancelledCallCancelsUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	_, cs, err := testutil.ConnectLegacy(ctx, env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	callCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := cs.CallTool(callCtx, &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{"ms": 5000}}); err == nil {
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

func TestRestoreTokenRestoresTheDownstreamSide(t *testing.T) {
	b := &Bridge{cfg: config.Bridge{Name: "abc"}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	l := newLink(b, nil)
	ctx := context.Background()
	orig := "down-token"
	token, release := l.registerToken(nil, ctx, orig)
	if !strings.HasPrefix(token, "mt-") || token == orig {
		t.Fatalf("token = %q, want a minted mt- token", token)
	}
	defer release()

	// The upstream echoes the proxy token in the field and in _meta.
	pn := &mcp.ProgressNotificationParams{ProgressToken: token}
	pn.SetMeta(map[string]any{progressTokenKey: token})
	if _, got, ok := l.restoreToken(pn); !ok || got != ctx {
		t.Fatalf("restoreToken = _, %v, %v", got, ok)
	}
	if pn.ProgressToken != orig || pn.GetMeta()[progressTokenKey] != orig {
		t.Errorf("token not restored: field %v, meta %v", pn.ProgressToken, pn.GetMeta()[progressTokenKey])
	}

	// Log notifications carry the token only in _meta.
	lm := &mcp.LoggingMessageParams{Level: "info"}
	lm.SetMeta(map[string]any{progressTokenKey: token})
	if _, _, ok := l.restoreToken(lm); !ok || lm.GetMeta()[progressTokenKey] != orig {
		t.Errorf("meta-only token: ok = %v, meta = %v", ok, lm.GetMeta()[progressTokenKey])
	}

	// A request without a token and an unknown token are misses.
	if _, _, ok := l.restoreToken(&mcp.LoggingMessageParams{}); ok {
		t.Error("params without a token restored")
	}
	if _, _, ok := l.restoreToken(&mcp.ProgressNotificationParams{ProgressToken: "other"}); ok {
		t.Error("an unregistered token restored")
	}

	// Release forgets the entry.
	release()
	if _, _, ok := l.restoreToken(&mcp.ProgressNotificationParams{ProgressToken: token}); ok {
		t.Error("a released token restored")
	}
}

// A forwarded request's _meta carries the protocol version of the upstream
// leg, not the downstream's: the SDK client injects its own leg's version
// only where the key is absent, so the strip in forwardedMeta is what keeps a
// legacy upstream leg from seeing the modern version a stateless client
// declared, and a modern leg from seeing nothing where a legacy client
// declared nothing.
func TestForwardedMetaCarriesTheUpstreamLegsProtocolVersion(t *testing.T) {
	const key = "io.modelcontextprotocol/protocolVersion"
	report := func(t *testing.T, stateless bool, behavior string) map[string]any {
		t.Helper()
		env := startBridge(t, behavior, stateless, nil)
		var cs *mcp.ClientSession
		if stateless {
			cs = connectModern(t, env, nil)
		} else {
			cs = connectLegacy(t, env, nil)
		}
		defer cs.Close()
		var meta map[string]any
		if err := json.Unmarshal([]byte(testutil.Call(t, context.Background(), cs, "echo", map[string]any{"report_meta": true})), &meta); err != nil {
			t.Fatal(err)
		}
		return meta
	}
	// A modern client on a legacy upstream leg: the SDK injects nothing on
	// that leg, so the strip is all that keeps the client's 2026-07-28 from
	// riding along as if it were the leg's own.
	if got, ok := report(t, true, testutil.Legacy)[key]; ok {
		t.Errorf("a legacy upstream leg saw protocolVersion %v, want none", got)
	}
	// A legacy client, which declares no version in _meta, on a modern
	// upstream leg: the leg's version is injected.
	if got := report(t, false, testutil.Dual)[key]; got != "2026-07-28" {
		t.Errorf("a modern upstream leg saw protocolVersion %v, want its own 2026-07-28", got)
	}
}

// Era gating on a stateful bridge with a dual-era upstream, whose leg is the
// modern one: ping and logging/setLevel, which a modern leg does not have,
// fall through to the SDK's own answers rather than to an upstream that would
// reject them. A server/discover without the Mcp-Method header never reaches
// the proxy at all: the SDK refuses the method on a legacy session, with no
// modern _meta on the request, before its own gate hands anything to a
// middleware, so there is no upstream round trip to forward.
func TestStateful_DualEraUpstreamOnItsModernLeg(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	ctx := context.Background()
	cs := connectLegacy(t, env, nil)
	defer cs.Close()

	resp := post(t, ctx, env, `{"jsonrpc":"2.0","id":2,"method":"server/discover","params":{}}`, map[string]string{"Mcp-Session-Id": cs.ID()})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "-32601") || strings.Contains(string(raw), testutil.Instructions) {
		t.Errorf("a header-less server/discover on a legacy session: status %d, body %s", resp.StatusCode, raw)
	}
	if err := cs.Ping(ctx, nil); err != nil {
		t.Errorf("ping on a modern leg: %v", err)
	}
	if err := cs.SetLoggingLevel(ctx, &mcp.SetLoggingLevelParams{Level: "info"}); err != nil {
		t.Errorf("logging/setLevel on a modern leg: %v", err)
	}
}
