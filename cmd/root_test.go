package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atompi/mt/internal/bridge"
	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMain(m *testing.M) {
	if testutil.IsHelper() {
		if err := testutil.RunHelper(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func writeConfig(t *testing.T, behavior string, perm fs.FileMode) (path string, addr string) {
	t.Helper()
	cmd, args, env := testutil.Command(behavior, t.TempDir())
	_, port, _ := net.SplitHostPort(testutil.FreePort(t))
	addr = "127.0.0.1:" + port
	doc := fmt.Sprintf("mcps:\n- name: abc\n  listen: %s\n  token: secret\n  cmd: %s\n  args:\n", addr, cmd)
	for _, a := range args {
		doc += "  - " + a + "\n"
	}
	doc += "  env:\n"
	for _, e := range env {
		for k, v := range e {
			doc += fmt.Sprintf("  - %s: %s\n", k, v)
		}
	}
	path = filepath.Join(t.TempDir(), "mt.yaml")
	if err := os.WriteFile(path, []byte(doc), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
	return path, addr
}

// syncBuffer is a bytes.Buffer whose writes and reads are serialized: run's
// goroutine logs into it while the test polls its text, and the upstream's
// prefixed stderr shares it with the bridge logger.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// waitUntilConnected polls until a legacy client can connect to the bridge.
func waitUntilConnected(t *testing.T, url string) *mcp.ClientSession {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, cs, err := testutil.ConnectLegacy(context.Background(), url, "secret", nil)
		if err == nil {
			return cs
		}
		if time.Now().After(deadline) {
			t.Fatalf("bridge never came up: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRun_MissingConfigFileIsAnError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	err := run(context.Background(), missing, false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "missing.yaml") {
		t.Fatalf("err = %v", err)
	}
}

func TestRun_ServesBridgesAndStopsWithContext(t *testing.T) {
	path, addr := writeConfig(t, testutil.Legacy, 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, path, false, io.Discard) }()
	cs := waitUntilConnected(t, "http://"+addr+bridge.EndpointPath)
	if got := testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "cli"}); got != "hello cli" {
		t.Errorf("echo = %q", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run returned %v", err)
	}
}

func TestRun_WarnsWhenOthersCanReadTheConfig(t *testing.T) {
	path, _ := writeConfig(t, testutil.Legacy, 0o644)
	out := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, path, false, out) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "level=WARN") {
		if time.Now().After(deadline) {
			t.Fatalf("no warning was logged: %s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestRun_DebugFlagLogsRequests(t *testing.T) {
	path, addr := writeConfig(t, testutil.Legacy, 0o600)
	out := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, path, true, out) }()
	cs := waitUntilConnected(t, "http://"+addr+bridge.EndpointPath)
	testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "sensitive-argument"})
	cancel()
	<-done
	logged := out.String()
	if !strings.Contains(logged, "method=tools/call") || !strings.Contains(logged, "name=echo") {
		t.Errorf("the request was not logged:\n%s", logged)
	}
	if strings.Contains(logged, "sensitive-argument") {
		t.Errorf("tool arguments must never be logged:\n%s", logged)
	}
}
