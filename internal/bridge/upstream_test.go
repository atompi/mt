package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/atompi/mt/internal/config"
	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// upstreamConfig returns a bridge config that runs the fixture as its upstream.
func upstreamConfig(t *testing.T, behavior string) config.Bridge {
	t.Helper()
	cmd, args, env := testutil.Command(behavior, t.TempDir())
	return config.Bridge{Name: "abc", Listen: "127.0.0.1:0", Token: "secret", Cmd: cmd, Args: args, Env: env}
}

func piddir(t *testing.T, cfg config.Bridge) string {
	t.Helper()
	for _, e := range cfg.Env {
		if v, ok := e[testutil.EnvPiddir]; ok {
			return v
		}
	}
	t.Fatal("config has no piddir")
	return ""
}

func TestConnectUpstream_DetectsTheUpstreamEra(t *testing.T) {
	for _, tt := range []struct {
		behavior string
		legacy   bool
	}{{testutil.Dual, false}, {testutil.Legacy, true}, {testutil.Modern, false}} {
		cfg := upstreamConfig(t, tt.behavior)
		memo := &eraMemo{}
		u, err := connectUpstream(context.Background(), cfg, nil, nil, nil, memo, 10*time.Second, nil)
		if err != nil {
			t.Fatalf("%s: %v", tt.behavior, err)
		}
		if u.Legacy() != tt.legacy || memo.pinned() {
			t.Errorf("%s: Legacy() = %v, pinned = %v", tt.behavior, u.Legacy(), memo.pinned())
		}
		u.Close()
	}
}

func TestConnectUpstream_SilentUpstreamFallsBackAndIsRemembered(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Silent)
	memo := &eraMemo{}
	start := time.Now()
	u, err := connectUpstream(context.Background(), cfg, nil, nil, nil, memo, 300*time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond || !u.Legacy() || !memo.pinned() {
		t.Fatalf("first connect: %v, legacy %v, pinned %v", elapsed, u.Legacy(), memo.pinned())
	}
	u.Close()

	start = time.Now()
	u, err = connectUpstream(context.Background(), cfg, nil, nil, nil, memo, 300*time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if elapsed := time.Since(start); elapsed >= 300*time.Millisecond {
		t.Errorf("second connect took %v: the remembered era was not used", elapsed)
	}
}

func TestConnectUpstream_DeadUpstreamTimesOutAndLeavesNoProcess(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dead)
	start := time.Now()
	_, err := connectUpstream(context.Background(), cfg, nil, nil, nil, &eraMemo{}, 300*time.Millisecond, nil)
	if !errors.Is(err, ErrConnectTimeout) || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
	testutil.WaitLivePIDs(t, piddir(t, cfg), 0)
}

func TestConnectUpstream_HandsStderrLinesToTheSink(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dual)
	cfg.Env = append(cfg.Env, map[string]string{"ABC": "abc"})
	var lines []string
	u, err := connectUpstream(context.Background(), cfg, nil, nil, nil, &eraMemo{}, 10*time.Second, func(line []byte) { lines = append(lines, string(line)) })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, want := range map[string]string{"ABC": "abc", testutil.EnvBehavior: testutil.Dual, "PATH": os.Getenv("PATH")} {
		res, err := u.session.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"report_env": name}})
		if err != nil || res.Content[0].(*mcp.TextContent).Text != want {
			t.Errorf("%s = %+v, %v; want %q", name, res, err, want)
		}
	}
	// Read lines only after the connection is over: await flushed the rest
	// and the exec copier exited before Done closed.
	u.Close()
	<-u.Done()
	if !slices.Contains(lines, "upstream stderr line") {
		t.Errorf("stderr lines = %q", lines)
	}
}

func TestConnectUpstream_BadCommandIsAnError(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dual)
	cfg.Cmd = "mt-no-such-binary"
	_, err := connectUpstream(context.Background(), cfg, nil, nil, nil, &eraMemo{}, 10*time.Second, nil)
	if err == nil || !strings.Contains(err.Error(), "mt-no-such-binary") {
		t.Fatalf("err = %v", err)
	}
}

func TestUpstream_CloseStopsTheProcess(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dual)
	u, err := connectUpstream(context.Background(), cfg, nil, nil, nil, &eraMemo{}, 10*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitLivePIDs(t, piddir(t, cfg), 1)
	u.Close()
	testutil.WaitLivePIDs(t, piddir(t, cfg), 0)
}

func TestUpstream_ReportsProcessExit(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dual)
	u, err := connectUpstream(context.Background(), cfg, nil, nil, nil, &eraMemo{}, 10*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = u.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "crash"})
	select {
	case <-u.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream exit was not observed")
	}
	if u.Err() == nil {
		t.Error("Err() = nil after the process exited")
	}
	testutil.WaitLivePIDs(t, piddir(t, cfg), 0)
}

// A grandchild inheriting the stdio pipes outlives the process the timeout
// kills, and holds the pipes open: cmd.Wait, which the SDK's close sequence
// waits on, is bounded by the WaitDelay mt sets, which also closes mt's ends
// of the pipes and so unblocks the SDK's reader. The attempt is reported
// within the bound, and no process of mt's is left behind.
func TestConnectUpstream_TimesOutThoughAGrandchildHoldsThePipes(t *testing.T) {
	wait := upstreamWaitDelay
	upstreamWaitDelay = 300 * time.Millisecond
	t.Cleanup(func() { upstreamWaitDelay = wait })
	cfg := upstreamConfig(t, testutil.Grandchild)
	dir := piddir(t, cfg)
	t.Cleanup(func() {
		for _, pid := range testutil.LivePIDs(filepath.Join(dir, "grandchild")) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	memo := &eraMemo{}
	memo.legacy.Store(true) // one attempt is enough to show the bound
	type result struct {
		err     error
		elapsed time.Duration
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		_, err := connectUpstream(context.Background(), cfg, nil, nil, nil, memo, 300*time.Millisecond, nil)
		done <- result{err, time.Since(start)}
	}()
	testutil.WaitLivePIDs(t, filepath.Join(dir, "grandchild"), 1) // the attempt is under way, and its process has a grandchild
	var res result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the attempt never returned with a grandchild holding the pipes")
	}
	if !errors.Is(res.err, ErrConnectTimeout) {
		t.Fatalf("err = %v, want ErrConnectTimeout", res.err)
	}
	if res.elapsed > 3*time.Second {
		t.Errorf("the attempt took %v with a grandchild holding the pipes", res.elapsed)
	}
	if pids := testutil.LivePIDs(dir); len(pids) != 0 {
		t.Errorf("processes left behind: %v", pids)
	}
}

func TestLineSplitterDropsBlankLinesAndFlushesTheRest(t *testing.T) {
	var lines []string
	s := newLineSplitter(func(line []byte) { lines = append(lines, string(line)) })
	fmt.Fprint(s, "first\r\n\n   \n  indented  \r\nsecond line\nno newline yet")
	s.flushPartial()
	s.flushPartial()
	if want := []string{"first", "  indented", "second line", "no newline yet"}; !slices.Equal(lines, want) {
		t.Errorf("lines = %q, want %q", lines, want)
	}
}

func TestLineSplitterJoinsALineSplitAcrossWrites(t *testing.T) {
	var lines []string
	s := newLineSplitter(func(line []byte) { lines = append(lines, string(line)) })
	fmt.Fprint(s, "first ha")
	fmt.Fprint(s, "lf\nsec")
	fmt.Fprint(s, "ond ")
	fmt.Fprint(s, "half\n")
	if want := []string{"first half", "second half"}; !slices.Equal(lines, want) {
		t.Errorf("lines = %q, want %q", lines, want)
	}
}

func TestLineSplitterToleratesANilSink(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a nil sink panicked: %v", r)
		}
	}()
	s := newLineSplitter(nil)
	fmt.Fprint(s, "line\n")
	s.flushPartial()
}
