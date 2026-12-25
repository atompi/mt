package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/atompi/mt/internal/testutil"
)

// control runs mt with a control flag and returns its exit code and output.
func control(t *testing.T, c mtConfig, in invocation) (code int, stdout, stderr string) {
	t.Helper()
	var out, errs bytes.Buffer
	code = run(context.Background(), in, &out, &errs)
	return code, out.String(), errs.String()
}

func TestControl_WithoutADaemon(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	if code, out, errs := control(t, c, invocation{config: c.path, status: true}); code != 3 || !strings.Contains(out, "not running") {
		t.Errorf("--status: exit %d, stdout %q, stderr %q; want 3 and not running", code, out, errs)
	}
	if code, out, errs := control(t, c, invocation{config: c.path, stop: true}); code != 0 || !strings.Contains(out, "mt is not running") {
		t.Errorf("--stop: exit %d, stdout %q, stderr %q; want 0 and mt is not running", code, out, errs)
	}
}

func TestControl_DoesNotNeedTheLogFile(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := writeConfig(t, testutil.Legacy, 0o600, fmt.Sprintf("log:\n  file: %s\n", filepath.Join(blocker, "logs", "mt.log")))
	code, out, errs := control(t, c, invocation{config: c.path, status: true})
	if code != 3 || !strings.Contains(out, "not running") {
		t.Errorf("--status: exit %d, stdout %q, stderr %q; want 3 and not running, no log file error", code, out, errs)
	}
}

func TestControl_StatusReportsTheRunningDaemon(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	code, out, errs := control(t, c, invocation{config: c.path, status: true})
	if code != 0 || !strings.Contains(out, fmt.Sprintf("running (pid %d)", pid)) {
		t.Errorf("--status: exit %d, stdout %q, stderr %q; want 0 and running (pid %d)", code, out, errs, pid)
	}
}

func TestControl_StopTerminatesTheDaemon(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	waitUntilConnected(t, c.url()).Close()
	code, out, errs := control(t, c, invocation{config: c.path, stop: true})
	if code != 0 || !strings.Contains(out, fmt.Sprintf("stopped (pid %d)", pid)) {
		t.Errorf("--stop: exit %d, stdout %q, stderr %q; want 0 and stopped (pid %d)", code, out, errs, pid)
	}
	waitDead(t, pid)
	wantNoPIDFile(t, c.load(t).PidFilePath())
	testutil.WaitLivePIDs(t, c.pidDir, 0)
}

func TestControl_StopTimesOutWithoutKilling(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	stubborn := exec.Command("sh", "-c", `trap "" TERM; sleep 5`)
	if err := stubborn.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stubborn.Process.Kill(); _ = stubborn.Wait() }()
	wait := stopWait
	stopWait = 300 * time.Millisecond
	t.Cleanup(func() { stopWait = wait })
	pidFile := c.load(t).PidFilePath()
	if err := os.MkdirAll(filepath.Dir(pidFile), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(pidFile, []byte(strconv.Itoa(stubborn.Process.Pid)+"\n"), 0o600)

	code, _, errs := control(t, c, invocation{config: c.path, stop: true})
	if code != 1 || !strings.Contains(errs, "did not stop within") {
		t.Errorf("--stop: exit %d, stderr %q; want 1 and a timeout", code, errs)
	}
	if alive, _ := processAlive(stubborn.Process.Pid); !alive {
		t.Error("--stop killed a process that ignored SIGTERM")
	}
}

func TestControl_ControlFlagsCannotBeCombined(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	for _, in := range []invocation{
		{stop: true, status: true},
		{stop: true, daemon: true},
		{status: true, daemon: true},
	} {
		in.config = c.path
		code, _, errs := control(t, c, in)
		if code != 1 || !strings.Contains(errs, "cannot be combined") {
			t.Errorf("%+v: exit %d, stderr %q; want 1 and a conflict error", in, code, errs)
		}
	}
	wantNoPIDFile(t, c.load(t).PidFilePath())
}

func TestExecute_ReturnsTheExitCode(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	args := os.Args
	saved := os.Stdout
	path := filepath.Join(t.TempDir(), "stdout")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	// Execute prints to the process's real stdout, which under go test is the
	// test runner's: the answer it prints is asserted, not leaked as noise.
	t.Cleanup(func() { os.Args = args; os.Stdout = saved })
	os.Args = []string{"mt", "--status", "--config", c.path}
	os.Stdout = f
	if code := Execute(); code != 3 {
		t.Errorf("Execute() = %d, want 3 for a daemon that is not running", code)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(written), "not running\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}
