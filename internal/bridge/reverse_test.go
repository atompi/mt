package bridge

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func acceptElicitation(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"answer": "42"}}, nil
}

func TestStateful_ForwardsElicitation(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	asked := ""
	copts := &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		asked = req.Params.Message
		return acceptElicitation(nil, nil)
	}}
	cs := connectLegacy(t, env, copts)
	defer cs.Close()
	got := testutil.Call(t, context.Background(), cs, "elicit_legacy", map[string]any{"message": "q"})
	if got != "action=accept answer=42" || asked != "q" {
		t.Errorf("result = %q, asked = %q", got, asked)
	}
}

func TestStateful_ForwardsSampling(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	copts := &mcp.ClientOptions{CreateMessageHandler: func(context.Context, *mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
		return &mcp.CreateMessageResult{Content: &mcp.TextContent{Text: "sampled"}, Model: "m", Role: "assistant"}, nil
	}}
	cs := connectLegacy(t, env, copts)
	defer cs.Close()
	if got := testutil.Call(t, context.Background(), cs, "sample", nil); got != "sampled" {
		t.Errorf("sample = %q", got)
	}
}

func TestStateful_ForwardsRootsList(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	client, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	client.AddRoots(&mcp.Root{URI: "file:///work", Name: "work"})
	if got := testutil.Call(t, context.Background(), cs, "roots", nil); got != "file:///work" {
		t.Errorf("roots = %q", got)
	}
}

func TestStateful_DoesNotAdvertiseCapabilitiesTheClientLacks(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	cs := connectLegacy(t, env, nil) // no elicitation handler
	defer cs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "elicit_legacy", Arguments: map[string]any{"message": "q"}}); err == nil {
		t.Error("elicitation on behalf of a client without the capability must fail")
	}
}

func TestStateful_SessionsSeeOnlyTheirOwnClient(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	report := func(copts *mcp.ClientOptions) string {
		return testutil.Call(t, context.Background(), connectLegacy(t, env, copts), "echo", map[string]any{"report_client": true})
	}
	withElicitation := report(&mcp.ClientOptions{ElicitationHandler: acceptElicitation})
	without := report(nil)
	if !strings.Contains(withElicitation, `"elicitation"`) || strings.Contains(without, `"elicitation"`) {
		t.Errorf("sessions leaked capabilities into each other: with = %s, without = %s", withElicitation, without)
	}
}

func TestStateful_LegacyClientGetsInputRequestsFromAModernUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	cs := connectLegacy(t, env, &mcp.ClientOptions{ElicitationHandler: acceptElicitation})
	defer cs.Close()
	ctx := context.Background()
	// The bridge must be on the upstream's modern leg, where server-initiated requests are forbidden.
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "elicit_legacy", Arguments: map[string]any{"message": "q"}}); err == nil {
		t.Error("elicit_legacy should not work over the modern leg")
	}
	want := "action=accept answer=42"
	if got := testutil.Call(t, ctx, cs, "elicit_mrtr", map[string]any{"message": "q"}); got != want {
		t.Errorf("elicit_mrtr = %q, want %q", got, want)
	}
}

// The SDK client above fulfils input requests itself whatever the protocol
// version, which hides whether the proxy did. With the client's loop turned
// off, only the proxy's loop can turn the upstream's input-required result
// into the elicitation a legacy client understands.
func TestStateful_ProxyFulfilsInputRequestsForALegacyClient(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	copts := &mcp.ClientOptions{
		ElicitationHandler: acceptElicitation,
		MultiRoundTrip:     &mcp.MultiRoundTripOptions{Disabled: true},
	}
	cs := connectLegacy(t, env, copts)
	defer cs.Close()
	want := "action=accept answer=42"
	if got := testutil.Call(t, context.Background(), cs, "elicit_mrtr", map[string]any{"message": "q"}); got != want {
		t.Errorf("elicit_mrtr = %q, want %q", got, want)
	}
}

// The proxy's loop stops at the SDK's limit of ten rounds: nine elicitations
// reach the client, and the tenth result ends the call with an error.
func TestStateful_InputRoundsAreCapped(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	var asked atomic.Int32
	copts := &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			asked.Add(1)
			return acceptElicitation(nil, nil)
		},
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	}
	cs := connectLegacy(t, env, copts)
	defer cs.Close()
	_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "elicit_forever"})
	if err == nil || !strings.Contains(err.Error(), "exceeded maximum retries (10)") {
		t.Errorf("err = %v, want the round limit", err)
	}
	if got := asked.Load(); got != 9 {
		t.Errorf("elicited %d times, want the 9 rounds before the limit", got)
	}
}

// A result that reports input required while asking for nothing is the server
// shedding load; a legacy client could not act on the result, only on the error.
func TestStateful_InputRequiredWithNothingToAskIsAnError(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	copts := &mcp.ClientOptions{
		ElicitationHandler: acceptElicitation,
		MultiRoundTrip:     &mcp.MultiRoundTripOptions{Disabled: true},
	}
	cs := connectLegacy(t, env, copts)
	defer cs.Close()
	_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "shed"})
	if err == nil || !strings.Contains(err.Error(), "the server is busy, retry later") {
		t.Errorf("err = %v, want the load-shedding error", err)
	}
}

// A tools/call that already carries inputResponses and requestState, which is
// what a client's own retry arrives with, must reach the upstream with them:
// the first round of the proxy's loop is the downstream's own request, not a
// fresh one. The client declares no elicitation capability, so a proxy that
// discards the answers and tries to fulfil the upstream's request itself
// fails the call instead of completing it.
func TestStateful_ForwardsInputResponsesAlreadyOnTheRequest(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	cs := connectLegacy(t, env, nil) // no elicitation capability
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:           "elicit_mrtr",
		Arguments:      map[string]any{"message": "q"},
		InputResponses: mcp.InputResponseMap{"q": &mcp.ElicitResult{Action: "accept", Content: map[string]any{"answer": "42"}}},
		RequestState:   "s1",
	})
	if err != nil {
		t.Fatalf("call carrying its own inputResponses: %v", err)
	}
	if got := testutil.Text(t, res); got != "action=accept answer=42" {
		t.Errorf("elicit_mrtr = %q, want the answer the request already carried", got)
	}
}
