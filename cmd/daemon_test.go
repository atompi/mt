package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/atompi/mt/internal/bridge"
	"github.com/atompi/mt/internal/testutil"
)

// mtProcess is the test binary running as mt itself, started by startMT.
type mtProcess struct {
	cmd            *exec.Cmd
	stdout, stderr *bytes.Buffer
}

func (p *mtProcess) exitCode() int { return p.cmd.ProcessState.ExitCode() }

// startMT runs the test binary as mt, the way a user would, with dir as its
// working directory and env added to its environment. It returns without
// waiting; should the test fail first, a cleanup stops the process.
func startMT(t *testing.T, dir string, env []string, args ...string) *mtProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(append(os.Environ(), mtMainEnv+"=1"), env...)
	cmd.Dir = dir
	p := &mtProcess{cmd: cmd, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
	cmd.Stdout, cmd.Stderr = p.stdout, p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return p
}

// runMT runs mt to completion and returns its output and exit code.
func runMT(t *testing.T, dir string, env []string, args ...string) *mtProcess {
	t.Helper()
	p := startMT(t, dir, env, args...)
	// A non-zero exit is for the test to judge from the exit code.
	_ = p.cmd.Wait()
	return p
}

// daemonPID checks the line mt -d printed, returns the pid it names and the
// log file it points at, and makes sure the daemon does not outlive the test.
func daemonPID(t *testing.T, res *mtProcess) (pid int, logFile string) {
	t.Helper()
	if code := res.exitCode(); code != 0 {
		t.Fatalf("mt -d exited %d, stderr %q; want 0", code, res.stderr)
	}
	m := regexp.MustCompile(`(?m)^mt started in the background \(pid (\d+)\), logs: (.+)$`).FindStringSubmatch(res.stdout.String())
	if m == nil {
		t.Fatalf("mt -d printed %q; want the line naming the daemon's pid", res.stdout)
	}
	pid, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if alive, _ := processAlive(pid); alive {
			if err := terminate(pid); err != nil {
				t.Errorf("terminate daemon %d: %v", pid, err)
			}
			waitDead(t, pid)
		}
	})
	return pid, m[2]
}

// startDaemonOK starts the daemon for c from a scratch working directory and
// checks that mt -d named c's log file.
func startDaemonOK(t *testing.T, c mtConfig) int {
	t.Helper()
	pid, logFile := daemonPID(t, runMT(t, t.TempDir(), nil, "-d", "--config", c.path))
	if want := c.load(t).Log.File; logFile != want {
		t.Errorf("mt -d named logs: %s, want %s", logFile, want)
	}
	return pid
}

// waitDead polls until pid is gone, and fails the test if it is still there
// after 10 seconds.
func waitDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		alive, err := processAlive(pid)
		if err != nil {
			t.Fatal(err)
		}
		if !alive {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still alive after 10s", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitLogged polls the log file until it holds want, and fails the test if it
// still does not after 10 seconds.
func waitLogged(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		logged, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(logged), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s does not hold %q after 10s (last read error: %v):\n%s", path, want, err, logged)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// exitedPID returns the pid of a process that has exited and been reaped: no
// process answers to it.
func exitedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// wantPIDFile fails the test unless the pid file at path reports want as a
// running daemon.
func wantPIDFile(t *testing.T, path string, want int) {
	t.Helper()
	running, pid, err := daemonStatus(path)
	if err != nil || !running || pid != want {
		t.Errorf("daemonStatus(%s) = running %v, pid %d, err %v; want daemon %d running", path, running, pid, err, want)
	}
}

// wantNoPIDFile fails the test when a pid file is at path.
func wantNoPIDFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("pid file %s is there (stat error: %v); want none", path, err)
	}
}

func TestDaemon_FlagStartsMtInTheBackground(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	cfg := c.load(t)
	wantPIDFile(t, cfg.PidFilePath(), pid)
	waitLogged(t, cfg.Log.File, `msg="bridge listening"`)
	waitUntilConnected(t, c.url()).Close()
	waitLogged(t, cfg.Log.File, `level=WARN msg="upstream stderr" component=bridge bridge=abc`)
}

func TestDaemon_ConfigurationStartsItAndTheFlagTurnsItOff(t *testing.T) {
	const daemon = "server:\n  daemon: true\n"
	t.Run("server.daemon", func(t *testing.T) {
		startDaemonOK(t, writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), "")+daemon))
	})
	t.Run("--daemon=false", func(t *testing.T) {
		c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), "")+daemon)
		p := startMT(t, t.TempDir(), nil, "--daemon=false", "--config", c.path)
		waitUntilConnected(t, c.url()).Close()
		wantNoPIDFile(t, c.load(t).PidFilePath())
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		_ = p.cmd.Wait()
		if code := p.exitCode(); code != 0 {
			t.Errorf("a foreground mt stopped by SIGTERM exited %d, want 0", code)
		}
	})
}

func TestDaemon_ReportsAFailedStartInTheTerminal(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	ln, err := net.Listen("tcp", c.addr) // the bridge's port is taken
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	res := runMT(t, t.TempDir(), nil, "-d", "--config", c.path)
	stderr := res.stderr.String()
	if res.exitCode() != 1 || !strings.Contains(stderr, "abc") || !strings.Contains(stderr, "already in use") {
		t.Errorf("mt -d exited %d with stderr %q; want 1 and the bridge's bind error", res.exitCode(), stderr)
	}
	wantNoPIDFile(t, c.load(t).PidFilePath())
}

func TestDaemon_ReportsABadConfigurationInTheTerminal(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pidFile := c.load(t).PidFilePath()
	if err := os.WriteFile(c.path, []byte("mcps: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := runMT(t, t.TempDir(), nil, "-d", "--config", c.path)
	if res.exitCode() != 1 || !strings.Contains(res.stderr.String(), "at least one") {
		t.Errorf("mt -d exited %d with stderr %q; want 1 and the configuration error", res.exitCode(), res.stderr)
	}
	wantNoPIDFile(t, pidFile)
}

// --debug is the only flag mt -d hands the child, and nothing else would
// notice its loss: the daemon's level is the configuration's unless it comes.
func TestDaemon_DebugFlagReachesTheChild(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	_, logFile := daemonPID(t, runMT(t, t.TempDir(), nil, "-d", "--debug", "--config", c.path))
	waitUntilConnected(t, c.url()).Close()
	waitLogged(t, logFile, "method=initialize")
}

func TestDaemon_RefusesToStartTwice(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	res := runMT(t, t.TempDir(), nil, "-d", "--config", c.path)
	stderr := res.stderr.String()
	if res.exitCode() != 1 || !strings.Contains(stderr, fmt.Sprintf("mt is already running (pid %d)", pid)) {
		t.Errorf("the second mt -d exited %d with stderr %q", res.exitCode(), stderr)
	}
	wantPIDFile(t, c.load(t).PidFilePath(), pid)
}

func TestDaemon_IgnoresAStalePidFile(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pidFile := c.load(t).PidFilePath()
	os.MkdirAll(filepath.Dir(pidFile), 0o755)
	os.WriteFile(pidFile, []byte(strconv.Itoa(exitedPID(t))+"\n"), 0o600)
	pid := startDaemonOK(t, c)
	wantPIDFile(t, pidFile, pid)
}

func TestDaemon_SurvivesSIGHUP(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if alive, _ := processAlive(pid); !alive {
		t.Fatal("the daemon died on SIGHUP")
	}
	cs := waitUntilConnected(t, c.url())
	defer cs.Close()
	if got := testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "still"}); got != "hello still" {
		t.Errorf("echo = %q", got)
	}
}

func TestDaemon_SigtermLeavesNothingBehind(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	cs := waitUntilConnected(t, c.url()) // its upstream stays up with the session
	defer cs.Close()
	if err := terminate(pid); err != nil {
		t.Fatal(err)
	}
	waitDead(t, pid)
	wantNoPIDFile(t, c.load(t).PidFilePath())
	deadline := time.Now().Add(5 * time.Second)
	for len(testutil.LivePIDs(c.pidDir)) > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if pids := testutil.LivePIDs(c.pidDir); len(pids) > 0 {
		t.Errorf("upstream processes left behind: %v", pids)
	}
}

func TestDaemon_KeepsTheWorkingDirectoryForUpstreams(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(os.Args[0], filepath.Join(dir, "upstream")); err != nil {
		t.Fatal(err)
	}
	addr := testutil.FreePort(t)
	doc := fmt.Sprintf("mcps:\n- name: abc\n  listen: %s\n  token: secret\n  cmd: ./upstream\n  env:\n  - %s: %s\n  - %s: %s\n",
		addr, testutil.EnvBehavior, testutil.Legacy, testutil.EnvPiddir, t.TempDir())
	path := filepath.Join(dir, "mt.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	// No log section: the default logs/mt.log and logs/mt.pid land in dir.
	daemonPID(t, runMT(t, dir, nil, "-d", "--config", path))
	waitUntilConnected(t, "http://"+addr+bridge.EndpointPath).Close()
	for _, name := range []string{"mt.log", "mt.pid"} {
		if _, err := os.Stat(filepath.Join(dir, "logs", name)); err != nil {
			t.Errorf("logs/%s was not created in the working directory: %v", name, err)
		}
	}
}

// A Ctrl+C while mt -d waits for the daemon's report must end the wait at
// once, and must not take the daemon down with it: the child carries on
// starting and is stopped through its pid file like any other daemon.
func TestStartDaemon_InterruptedWaitLeavesTheDaemonStarting(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	cfg := c.load(t)
	pidFile := cfg.PidFilePath()
	var pid int
	t.Cleanup(func() {
		if alive, _ := processAlive(pid); alive {
			if err := terminate(pid); err != nil {
				t.Errorf("terminate daemon %d: %v", pid, err)
			}
			waitDead(t, pid)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pid, err := startDaemon(ctx, c.path, false, cfg.Log.File)
	if pid != 0 || !errors.Is(err, errDaemonInterrupted) {
		t.Errorf("startDaemon returned pid %d, err %v; want 0 and errDaemonInterrupted", pid, err)
	}
	// The daemon comes up on its own, and the pid file is where its pid shows.
	deadline := time.Now().Add(10 * time.Second)
	for {
		running, found, err := daemonStatus(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		if running {
			pid = found
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon never claimed the pid file")
		}
		time.Sleep(20 * time.Millisecond)
	}
	wantPIDFile(t, pidFile, pid)
	waitUntilConnected(t, c.url()).Close()
	if err := terminate(pid); err != nil {
		t.Fatal(err)
	}
	waitDead(t, pid)
	wantNoPIDFile(t, pidFile)
	testutil.WaitLivePIDs(t, c.pidDir, 0)
}

func TestDaemon_ChildMarkerWithoutAPipeIsRefused(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	res := runMT(t, t.TempDir(), []string{daemonChildEnv + "=1"}, "--config", c.path)
	if res.exitCode() != 1 || !strings.Contains(res.stderr.String(), "report pipe") {
		t.Errorf("exit %d, stderr %q; want 1 and a missing report pipe", res.exitCode(), res.stderr)
	}
	wantNoPIDFile(t, c.load(t).PidFilePath())
}

func TestParseDaemonReport(t *testing.T) {
	for _, tt := range []struct {
		report  string
		pid     int
		wantErr string
	}{
		{"ok 42\n", 42, ""},
		{"error bridge abc: listen 127.0.0.1:8080: address already in use\n", 0, "bridge abc: listen 127.0.0.1:8080: address already in use"},
		{"", 0, "exited before it was ready; see logs/mt.log"},
	} {
		pid, err := parseDaemonReport(tt.report, "logs/mt.log")
		if pid != tt.pid || (err == nil) != (tt.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
			t.Errorf("parseDaemonReport(%q) = %d, %v; want %d, %q", tt.report, pid, err, tt.pid, tt.wantErr)
		}
	}
}
