package bridge

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atompi/mt/internal/config"
	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type testEnv struct {
	URL    string
	Token  string
	PidDir string
	Logs   *bytes.Buffer
	b      *Bridge
	stopFn func() error
	out    *lockedWriter
}

func (e *testEnv) livePIDs() []int { return testutil.LivePIDs(e.PidDir) }
func (e *testEnv) stop() error     { return e.stopFn() }

// logs returns the log text so far, safe to read while the bridge still runs;
// Logs itself is only safe once Serve has returned.
func (e *testEnv) logs() string {
	e.out.mu.Lock()
	defer e.out.mu.Unlock()
	return e.Logs.String()
}

// lockedWriter serializes writes to w: the bridge logger writes from several
// goroutines at once, and bytes.Buffer is not safe for concurrent use.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// startBridge runs one bridge whose upstream is the fixture with the given behavior.
func startBridge(t *testing.T, behavior string, tune func(*Options)) *testEnv {
	t.Helper()
	pidDir := t.TempDir()
	cmd, args, env := testutil.Command(behavior, pidDir)
	logs := &bytes.Buffer{}
	out := &lockedWriter{w: logs}
	opts := &Options{
		Logger:         slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})),
		ConnectTimeout: 10 * time.Second,
	}
	if tune != nil {
		tune(opts)
	}
	b, err := New(config.Bridge{Name: "abc", Listen: "127.0.0.1:0", Token: "secret", Cmd: cmd, Args: args, Env: env}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var serveErr error
	go func() {
		serveErr = b.Serve(ctx)
		close(done)
	}()
	stop := func() error { cancel(); <-done; return serveErr }
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the bridge did not stop")
		}
	})
	return &testEnv{URL: "http://" + b.Addr() + EndpointPath, Token: "secret", PidDir: pidDir, Logs: logs, b: b, stopFn: stop, out: out}
}

func hasTool(t *testing.T, ctx context.Context, cs *mcp.ClientSession, name string) bool {
	t.Helper()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Contains(testutil.ToolNamesOf(res.Tools), name)
}

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`

func connectLegacy(t *testing.T, env *testEnv, copts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// mustRequest builds an authenticated JSON POST carrying the headers MCP clients send.
func mustRequest(t *testing.T, ctx context.Context, env *testEnv, body string, headers map[string]string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.URL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+env.Token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func post(t *testing.T, ctx context.Context, env *testEnv, body string, headers map[string]string) *http.Response {
	t.Helper()
	resp, err := http.DefaultClient.Do(mustRequest(t, ctx, env, body, headers))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestBridge_RejectsUnauthenticatedRequestsBeforeTouchingUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		req, _ := http.NewRequest(method, env.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without a token: status %d", method, resp.StatusCode)
		}
	}
	if pids := env.livePIDs(); len(pids) != 0 {
		t.Errorf("upstream processes started by rejected requests: %v", pids)
	}
}

func TestBridge_ServesOnlyTheMCPPath(t *testing.T) {
	env := startBridge(t, testutil.Legacy, nil)
	root := strings.TrimSuffix(env.URL, EndpointPath)
	resp, err := http.Get(root) // no token, so a wrong path must not even reach auth
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET %s: status %d, want 404", root, resp.StatusCode)
	}
}

func TestBridge_RejectsCrossSiteBrowserRequests(t *testing.T) {
	env := startBridge(t, testutil.Legacy, nil)
	resp := post(t, context.Background(), env, initializeBody, map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Sec-Fetch-Mode": "cors",
		"Origin":         "http://evil.example",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site browser POST: status %d, want 403", resp.StatusCode)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestBridge_ServeReturnsWhenTheListenerFails(t *testing.T) {
	cmd, args, env := testutil.Command(testutil.Legacy, t.TempDir())
	b, err := New(config.Bridge{Name: "abc", Listen: "127.0.0.1:0", Token: "secret", Cmd: cmd, Args: args, Env: env},
		&Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Listen(); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- b.Serve(context.Background()) }()
	if err := b.ln.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if err == nil {
			t.Fatal("Serve returned nil after its listener failed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after its listener failed")
	}
}

// sdkSessionLines are the SDK's session bookkeeping records, all logged at
// Info by the SDK; a session is minted per request. "session initialized",
// which only the notifications/initialized handler logs, is not among them:
// the SDK closes that notification's temporary session before its read loop
// dispatches it, so the handler never runs on a stateless bridge.
var sdkSessionLines = []string{"server connecting", "server session connected", "client log level set", "server session disconnected"}

// The SDK's session lines are bookkeeping, not events, and at Info add two
// or three per request. They reach mt's logger at Debug, so they show with
// --debug and not otherwise, while mt's own Info lines keep their level.
func TestBridge_SDKSessionLinesAreLoggedAtDebug(t *testing.T) {
	// run drives one bridge through requests that make the SDK log every
	// session line there is, from a client of each generation, and returns
	// what the bridge's logger wrote once Serve has returned.
	run := func(t *testing.T, level slog.Level) string {
		t.Helper()
		var buf bytes.Buffer
		out := &lockedWriter{w: &buf}
		env := startBridge(t, testutil.Dual, func(o *Options) {
			o.Logger = slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))
		})
		modern := connectModern(t, env, nil)
		testutil.Call(t, context.Background(), modern, "echo", map[string]any{"name": "x"})
		modern.Close()
		legacy := connectLegacy(t, env, nil)
		if err := legacy.SetLoggingLevel(context.Background(), &mcp.SetLoggingLevelParams{Level: "info"}); err != nil {
			t.Fatal(err)
		}
		legacy.Close()
		if err := env.stop(); err != nil {
			t.Fatal(err)
		}
		out.mu.Lock()
		defer out.mu.Unlock()
		return buf.String()
	}

	// At Info the SDK's lines are dropped and mt's own survive.
	info := run(t, slog.LevelInfo)
	for _, line := range sdkSessionLines {
		if strings.Contains(info, line) {
			t.Errorf("an SDK session line reached an Info-level log: %q\n%s", line, info)
		}
	}
	if !strings.Contains(info, `level=INFO msg="upstream process started"`) || !strings.Contains(info, `level=INFO msg="bridge listening"`) {
		t.Errorf("mt's own Info lines were demoted:\n%s", info)
	}

	// At Debug they appear, at Debug.
	text := run(t, slog.LevelDebug)
	for _, line := range sdkSessionLines {
		if !strings.Contains(text, `level=DEBUG msg="`+line+`"`) {
			t.Errorf("SDK session line %q is not logged at Debug:\n%s", line, text)
		}
	}
}

// An idle keep-alive connection is closed after the server's idle timeout,
// which bounds what an unauthenticated client can hold open; a request
// stream in progress is an active connection, and the timeout does not
// touch it.
func TestBridge_IdleConnectionsTimeOutButStreamsDoNot(t *testing.T) {
	prev := idleTimeout
	idleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { idleTimeout = prev })
	env := startBridge(t, testutil.Legacy, nil)

	// A request answered and the connection left idle: the server closes it,
	// which the client sees as EOF, not as its own read deadline expiring.
	addr := strings.TrimSuffix(strings.TrimPrefix(env.URL, "http://"), EndpointPath)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n\r\n", EndpointPath, addr, env.Token)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	start := time.Now()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("an idle connection was not closed by the server after its response: %v", err)
	}
	if elapsed := time.Since(start); elapsed < idleTimeout {
		t.Errorf("the idle connection was closed after %v, before the %v timeout", elapsed, idleTimeout)
	}

	// A request stream in progress across several timeouts still runs to its
	// end: it is an active connection, not an idle one.
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	ms := 3*idleTimeout.Milliseconds() + 200
	if got := testutil.Call(t, context.Background(), cs, "slow", map[string]any{"ms": ms}); got != "slow done" {
		t.Errorf("a call in progress across the idle timeouts = %q", got)
	}
}

func TestBridge_UpstreamStderrBecomesAWarnRecord(t *testing.T) {
	env := startBridge(t, testutil.Legacy, nil)
	defer connectLegacy(t, env, nil).Close()
	waitForLog(t, env, `level=WARN msg="upstream stderr" component=bridge bridge=abc text="upstream stderr line"`)
}

func TestBridge_LoggingDoesNotMentionAMode(t *testing.T) {
	env := startBridge(t, testutil.Legacy, nil)
	if logs := env.logs(); !strings.Contains(logs, `msg="bridge listening"`) {
		t.Errorf("the bridge's start is not logged:\n%s", logs)
	} else if strings.Contains(logs, "stateless=") {
		t.Errorf("the log still names a mode:\n%s", logs)
	}
}
