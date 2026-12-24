package testutil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMain(m *testing.M) {
	if IsHelper() {
		if err := RunHelper(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestHelper_SDKBehaviorsServeTheFixture(t *testing.T) {
	for _, b := range []string{Dual, Legacy, Modern} {
		ctx := context.Background()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, Transport(b, t.TempDir()), nil)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		res, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if got := ToolNamesOf(res.Tools); !slices.Equal(got, ToolNames) {
			t.Errorf("%s: tools %v, want %v", b, got, ToolNames)
		}
		if cs.InitializeResult().ServerInfo.Name != ServerName {
			t.Errorf("%s: serverInfo %+v", b, cs.InitializeResult().ServerInfo)
		}
		cs.Close()
	}
}

func TestHelper_SilentIgnoresDiscoverButAnswersInitialize(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	probe := Transport(Silent, dir)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, probe, nil); err == nil {
			cs.Close()
		}
	}()
	select {
	case <-done:
		t.Fatal("Silent answered the server/discover probe")
	case <-time.After(2 * time.Second):
	}
	// Kill the recorded pid instead of probe.Command.Process: the latter races
	// with cmd.Start() running on the goroutine above.
	syscall.Kill(WaitLivePIDs(t, dir, 1)[0], syscall.SIGKILL)

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).
		Connect(ctx, Transport(Silent, dir), &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if cs.InitializeResult().ServerInfo.Name != SilentServerName {
		t.Errorf("serverInfo %+v", cs.InitializeResult().ServerInfo)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo"})
	if err != nil || res.Content[0].(*mcp.TextContent).Text != "silent echo" {
		t.Fatalf("echo = %+v, %v", res, err)
	}
}

func TestHelper_DeadNeverAnswers(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).
			Connect(context.Background(), Transport(Dead, t.TempDir()), &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"}); err == nil {
			cs.Close()
		}
	}()
	select {
	case <-done:
		t.Fatal("Dead answered")
	case <-time.After(time.Second):
	}
}

func TestHelper_EchoReportOutputsAreExact(t *testing.T) {
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, Transport(Dual, t.TempDir()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	if got := Call(t, ctx, cs, "echo", map[string]any{"name": "x", "report_env": EnvBehavior}); got != Dual {
		t.Errorf("report_env = %q, want %q", got, Dual)
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "echo",
		Arguments: map[string]any{"name": "x", "report_meta": true},
		Meta:      mcp.Meta{"com.example/trace": "t1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(Text(t, res)), &meta); err != nil {
		t.Fatalf("report_meta %q: %v", Text(t, res), err)
	}
	if meta["com.example/trace"] != "t1" {
		t.Errorf("report_meta = %v, want com.example/trace t1", meta)
	}

	got := Call(t, ctx, cs, "echo", map[string]any{"name": "x", "report_client": true})
	var client map[string]any
	if err := json.Unmarshal([]byte(got), &client); err != nil {
		t.Fatalf("report_client %q: %v", got, err)
	}
	if _, ok := client["clientInfo"]; !ok {
		t.Errorf("report_client = %q, want a clientInfo key", got)
	}
}

func TestHelper_RecordsItsProcessAndStderr(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	tr := Transport(Dual, dir)
	tr.Command.Stderr = &stderr
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	WaitLivePIDs(t, dir, 1)
	cs.Close()
	if !strings.Contains(stderr.String(), "upstream stderr line") {
		t.Errorf("stderr = %q", stderr.String())
	}
	WaitLivePIDs(t, dir, 0)
}
