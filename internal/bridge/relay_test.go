package bridge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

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
