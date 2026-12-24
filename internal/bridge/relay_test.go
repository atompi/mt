package bridge

import (
	"context"
	"errors"
	"slices"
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
