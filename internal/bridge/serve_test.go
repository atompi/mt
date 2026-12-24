package bridge

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/atompi/mt/internal/config"
	"github.com/atompi/mt/internal/testutil"
)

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
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "b") {
		t.Fatalf("err = %v, want a bind error naming bridge b", err)
	}
	if conn, err := net.Dial("tcp", free); err == nil {
		conn.Close()
		t.Error("bridge a is still listening after Serve failed")
	}
}

func TestServe_OneBridgeFailingDoesNotAffectOthers(t *testing.T) {
	ok := fixtureBridge(t, "ok", testutil.FreePort(t), testutil.Dual)
	broken := fixtureBridge(t, "broken", testutil.FreePort(t), testutil.Dual)
	broken.Cmd = "mt-no-such-binary"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, []config.Bridge{ok, broken}, nil) }()
	env := &testEnv{URL: "http://" + ok.Listen + EndpointPath, Token: ok.Token}
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatalf("the healthy bridge does not serve: %v", err)
	}
	cs.Close()
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Serve returned %v", err)
	}
}
