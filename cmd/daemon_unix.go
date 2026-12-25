//go:build unix

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
)

// reportFd is the descriptor the daemon child reports on: the write end of
// the pipe its parent passes in ExtraFiles, which lands on 3.
const reportFd = 3

// startDaemon starts mt again as the daemon: the same executable with the
// same configuration, in a session of its own with its standard streams on
// /dev/null, so that it outlives the terminal. The child reports once on a
// pipe: startDaemon returns the pid an ok report names, or the child's error,
// or errDaemonInterrupted when ctx ends before the report, in which case the
// child is left to finish starting on its own. logFile is where the child's
// log is, for the error when the child never reported.
func startDaemon(ctx context.Context, configPath string, debug bool, logFile string) (pid int, err error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	if !filepath.IsAbs(configPath) {
		if configPath, err = filepath.Abs(configPath); err != nil {
			return 0, err
		}
	}
	args := []string{"--config", configPath}
	if debug {
		args = append(args, "--debug")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer r.Close()
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), daemonChildEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{w}
	if err := cmd.Start(); err != nil {
		w.Close()
		return 0, err
	}
	// The child's copy of the write end is its own now; the parent's must go
	// or the read below would never see the pipe close.
	w.Close()
	// The read has its own goroutine because nothing else can interrupt it: a
	// Ctrl+C is to end the wait below, not to wait out the child's bind. A
	// read error leaves whatever came through, which the report is judged on
	// all the same.
	report := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(r)
		report <- data
	}()
	// A parent that exits now, as mt -d does, hands the daemon to the system;
	// one that stays, a test say, reaps the daemon here once it is gone.
	reap := func() { go func() { _ = cmd.Wait() }() }
	select {
	case data := <-report:
		pid, err = parseDaemonReport(string(data), logFile)
		if err != nil {
			_ = cmd.Wait()
			return 0, err
		}
		reap()
		return pid, nil
	case <-ctx.Done():
		// The child is neither signalled nor waited for: it carries on
		// starting, and this end of the pipe closes on the way out, so its
		// later report fails harmlessly.
		reap()
		return 0, errDaemonInterrupted
	}
}

// daemonReport is the daemon child's end of the pipe to its parent. A process
// that carries the marker without a pipe there, set by hand, is refused: with
// no one to report to it would run as a daemon nobody asked for.
func daemonReport() (*os.File, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(reportFd, &st); err != nil {
		return nil, fmt.Errorf("daemon child without a report pipe: %w", err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		return nil, errors.New("daemon child without a report pipe")
	}
	// The upstream processes inherit the descriptor otherwise and would hold
	// the pipe open past the daemon's own exit.
	syscall.CloseOnExec(reportFd)
	return os.NewFile(reportFd, "daemon-report"), nil
}

// processAlive reports whether a process is there under pid. One mt may not
// signal, belonging to another user, is alive all the same; only ESRCH says
// there is no such process.
func processAlive(pid int) (bool, error) {
	if pid <= 0 {
		// kill(2) takes a pid of 0 or less as a process group, not a process.
		return false, nil
	}
	err := syscall.Kill(pid, 0)
	switch {
	case err == nil, errors.Is(err, syscall.EPERM):
		return true, nil
	case errors.Is(err, syscall.ESRCH):
		return false, nil
	default:
		return false, err
	}
}

// terminate asks the daemon at pid to stop, which runs mt's own shutdown of
// its bridges and upstream processes. It is never SIGKILL, which would leave
// those behind.
func terminate(pid int) error {
	if pid <= 0 {
		return syscall.ESRCH
	}
	return syscall.Kill(pid, syscall.SIGTERM)
}

// ignoreHup keeps the daemon running when the terminal it was started from
// goes away.
func ignoreHup() {
	signal.Ignore(syscall.SIGHUP)
}
