package bridge

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/atompi/mt/internal/config"
	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// quietOptions keeps the bridges' logs, the SDK's session lines included,
// off the test output.
func quietOptions() *Options {
	return &Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Stderr: io.Discard}
}

func fixtureBridge(t *testing.T, name, listen, behavior string) config.Bridge {
	t.Helper()
	cfg := upstreamConfig(t, behavior)
	cfg.Name, cfg.Listen = name, listen
	return cfg
}

func TestServe_BindsEveryBridgeBeforeServing(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	free := testutil.FreePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = Serve(ctx, []config.Bridge{
		fixtureBridge(t, "a", free, testutil.Dual),
		fixtureBridge(t, "b", taken.Addr().String(), testutil.Dual),
	}, quietOptions())
	if err == nil || !strings.Contains(err.Error(), "b") {
		t.Fatalf("err = %v, want a bind error naming bridge b", err)
	}
	if conn, err := net.Dial("tcp", free); err == nil {
		conn.Close()
		t.Error("bridge a is still listening after Serve failed")
	}
}

// connectEventually retries until a legacy client connects, as Serve binds
// and starts its bridges on its own schedule.
func connectEventually(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, cs, err := testutil.ConnectLegacy(context.Background(), url, token, nil)
		if err == nil {
			return cs
		}
		if time.Now().After(deadline) {
			t.Fatalf("the bridge never came up: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestServe_OneBridgeFailingDoesNotAffectOthers(t *testing.T) {
	ok := fixtureBridge(t, "ok", testutil.FreePort(t), testutil.Dual)
	broken := fixtureBridge(t, "broken", testutil.FreePort(t), testutil.Dual)
	broken.Cmd = "mt-no-such-binary"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, []config.Bridge{ok, broken}, quietOptions()) }()
	env := &testEnv{URL: "http://" + ok.Listen + EndpointPath, Token: ok.Token}
	cs := connectEventually(t, env.URL, env.Token)
	cs.Close()
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Serve returned %v", err)
	}
}
