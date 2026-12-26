package bridge

import (
	"context"
	"strings"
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
