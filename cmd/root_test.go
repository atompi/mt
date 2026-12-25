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
	"syscall"
	"testing"
	"time"

	"github.com/atompi/mt/internal/bridge"
	"github.com/atompi/mt/internal/config"
	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mtMainEnv marks a test binary that is to be mt itself rather than the test
// runner, the way a user starts it.
const mtMainEnv = "MT_TEST_MAIN"

func TestMain(m *testing.M) {
	if testutil.IsHelper() {
		if err := testutil.RunHelper(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv(mtMainEnv) != "" || os.Getenv(daemonChildEnv) != "" {
		// A daemon, or a foreground mt, that outlives its test after a crash
		// or a timeout stops itself instead of staying on the machine. Commands
		// that return on their own are gone long before this fires.
		go func() {
			time.Sleep(2 * time.Minute)
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		}()
		os.Exit(Execute())
	}
	os.Exit(m.Run())
}

type mtConfig struct{ path, addr, pidDir string }

func (c mtConfig) url() string { return "http://" + c.addr + bridge.EndpointPath }

func (c mtConfig) load(t *testing.T) config.Root {
	t.Helper()
	cfg, err := config.Load(c.path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func writeConfig(t *testing.T, behavior string, perm fs.FileMode, top string) mtConfig {
	t.Helper()
	pidDir := t.TempDir()
	cmd, args, env := testutil.Command(behavior, pidDir)
	_, port, _ := net.SplitHostPort(testutil.FreePort(t))
	addr := "127.0.0.1:" + port
	doc := top + fmt.Sprintf("mcps:\n- name: abc\n  listen: %s\n  token: secret\n  cmd: %s\n  args:\n", addr, cmd)
	for _, a := range args {
		doc += "  - " + a + "\n"
	}
	doc += "  env:\n"
	for _, e := range env {
		for k, v := range e {
			doc += fmt.Sprintf("  - %s: %s\n", k, v)
		}
	}
	path := filepath.Join(t.TempDir(), "mt.yaml")
	if err := os.WriteFile(path, []byte(doc), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
	return mtConfig{path: path, addr: addr, pidDir: pidDir}
}

// logTo is a log section writing to dir/mt.log. An empty level leaves it out.
func logTo(dir, level string) string {
	doc := fmt.Sprintf("log:\n  file: %s\n", filepath.Join(dir, "mt.log"))
	if level != "" {
		doc += "  level: " + level + "\n"
	}
	return doc
}

// syncBuffer is a bytes.Buffer whose writes and reads are serialized: run's
// goroutine logs into it while the test polls its text.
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

// runUntilStopped runs mt in the foreground until it serves c, then stops it.
func runUntilStopped(t *testing.T, c mtConfig, debug bool, out io.Writer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan int, 1)
	go func() { done <- run(ctx, invocation{config: c.path, debug: debug}, io.Discard, out) }()
	waitUntilConnected(t, c.url()).Close()
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("run returned %d, want 0", code)
	}
}

func TestRun_MissingConfigFileIsAnError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	var errs bytes.Buffer
	if code := run(context.Background(), invocation{config: missing}, io.Discard, &errs); code != 1 {
		t.Errorf("run returned %d, want 1", code)
	}
	if logged := errs.String(); !strings.Contains(logged, missing) {
		t.Errorf("stderr = %q, want the missing config file", logged)
	}
}

func TestRun_ServesBridgesAndStopsWithContext(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- run(ctx, invocation{config: c.path}, io.Discard, io.Discard) }()
	cs := waitUntilConnected(t, c.url())
	if got := testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "cli"}); got != "hello cli" {
		t.Errorf("echo = %q", got)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("run returned %d, want 0", code)
	}
}

func TestRun_WarnsWhenOthersCanReadTheConfig(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o644, logTo(t.TempDir(), ""))
	out := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- run(ctx, invocation{config: c.path}, io.Discard, out) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "level=WARN") {
		if time.Now().After(deadline) {
			t.Fatalf("no warning was logged: %s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("run returned %d, want 0", code)
	}
}

func TestRun_DebugFlagLogsRequests(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	out := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- run(ctx, invocation{config: c.path, debug: true}, io.Discard, out) }()
	cs := waitUntilConnected(t, c.url())
	testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "sensitive-argument"})
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("run returned %d, want 0", code)
	}
	logged := out.String()
	if !strings.Contains(logged, "method=tools/call") || !strings.Contains(logged, "name=echo") {
		t.Errorf("the request was not logged:\n%s", logged)
	}
	if strings.Contains(logged, "sensitive-argument") {
		t.Errorf("tool arguments must never be logged:\n%s", logged)
	}
}

func TestRun_LogsToTheFileAndToStderr(t *testing.T) {
	dir := t.TempDir()
	out := &syncBuffer{}
	runUntilStopped(t, writeConfig(t, testutil.Legacy, 0o600, logTo(dir, "")), false, out)
	logged, err := os.ReadFile(filepath.Join(dir, "mt.log"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"file": string(logged), "stderr": out.String()} {
		if !strings.Contains(text, `msg="bridge listening"`) {
			t.Errorf("the bridge's start is not logged to %s:\n%s", name, text)
		}
	}
}

func TestRun_LogsToLogsMtLogInTheWorkingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	runUntilStopped(t, writeConfig(t, testutil.Legacy, 0o600, ""), false, io.Discard)
	if _, err := os.Stat(filepath.Join("logs", "mt.log")); err != nil {
		t.Errorf("logs/mt.log was not created: %v", err)
	}
}

func TestRun_LevelComesFromTheConfigAndDebugOverridesIt(t *testing.T) {
	for _, tt := range []struct {
		name       string
		level      string
		debug      bool
		wantListed bool // whether "bridge listening", an Info record, is logged
	}{
		{"level warn hides Info", "warn", false, false},
		{"debug beats level error", "error", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			runUntilStopped(t, writeConfig(t, testutil.Legacy, 0o600, logTo(dir, tt.level)), tt.debug, io.Discard)
			logged, err := os.ReadFile(filepath.Join(dir, "mt.log"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(logged), `msg="bridge listening"`); got != tt.wantListed {
				t.Errorf(`"bridge listening" logged = %v, want %v:\n%s`, got, tt.wantListed, logged)
			}
		})
	}
}

func TestRun_LogFileThatCannotBeCreatedStopsBeforeServing(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(blocker, "logs", "mt.log")
	c := writeConfig(t, testutil.Legacy, 0o600, fmt.Sprintf("log:\n  file: %s\n", logFile))
	var errs bytes.Buffer
	if code := run(context.Background(), invocation{config: c.path}, io.Discard, &errs); code != 1 {
		t.Errorf("run returned %d, want 1", code)
	}
	if logged := errs.String(); !strings.Contains(logged, "log file "+logFile) {
		t.Errorf("stderr = %q, want the log file error", logged)
	}
	if conn, err := net.Dial("tcp", c.addr); err == nil {
		conn.Close()
		t.Error("the bridge is serving although its log file could not be created")
	}
}
