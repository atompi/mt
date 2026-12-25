package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// daemonChildEnv marks the process mt -d starts as the daemon itself: it
// serves in the background instead of starting yet another daemon.
const daemonChildEnv = "MT_DAEMON_CHILD"

var errDaemonUnsupported = errors.New("daemon mode is only supported on Linux and macOS")

var errDaemonInterrupted = errors.New("interrupted while mt was starting in the background; it keeps starting, so ask it with mt --status")

// stopWait is how long stopDaemon gives a daemon to go down after its
// SIGTERM. It is a variable so a test can shorten it.
var stopWait = 25 * time.Second

// daemonStatus reports on the daemon pidFile names: whether it is running and
// its pid. No pid file is a daemon that was never started, (false, 0, nil);
// so is a path that cannot hold one, ENOTDIR, since no daemon could ever have
// put a file there. A pid file that cannot be read or names no process id is
// an error, not a stale file, since nothing can tell what it was meant to
// hold.
func daemonStatus(pidFile string) (running bool, pid int, err error) {
	data, err := os.ReadFile(pidFile)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("read pid file %s: %w", pidFile, err)
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false, 0, fmt.Errorf("pid file %s does not hold a process id", pidFile)
	}
	running, err = processAlive(pid)
	if err != nil {
		return false, pid, err
	}
	return running, pid, nil
}

// claimPidFile creates pidFile holding pid, and fails when a pid file is
// already there: the daemon running under it is not to be overwritten.
func claimPidFile(pidFile string, pid int) error {
	if err := os.MkdirAll(filepath.Dir(pidFile), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(pidFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%d\n", pid)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		// O_EXCL made the file this daemon's alone, so it does not stay
		// behind and block the next start.
		_ = os.Remove(pidFile)
	}
	return err
}

// releasePidFile removes pidFile once the daemon pid is going down, provided
// it still names pid: a file that names another process belongs to that one.
func releasePidFile(pidFile string, pid int) {
	data, err := os.ReadFile(pidFile)
	if err != nil || strings.TrimSpace(string(data)) != strconv.Itoa(pid) {
		return
	}
	_ = os.Remove(pidFile)
}

// stopDaemon stops the daemon pidFile names: a SIGTERM, then a probe every
// 100ms until the process is gone or stopWait is up. It never sends SIGKILL,
// which would leave the daemon's own children, its upstream processes,
// behind. The daemon removes pidFile once its shutdown is complete, and that
// counts as stopped too: an exited daemon still answers signal 0 where
// nothing reaps orphans, as in a container whose init leaves them alone.
func stopDaemon(pidFile string, stdout, stderr io.Writer) int {
	running, pid, err := daemonStatus(pidFile)
	if err != nil {
		return fail(stderr, err)
	}
	if !running {
		fmt.Fprintln(stdout, "mt is not running")
		return 0
	}
	if err := terminate(pid); err != nil {
		return fail(stderr, err)
	}
	deadline := time.Now().Add(stopWait)
	for {
		alive, err := processAlive(pid)
		if err != nil {
			return fail(stderr, err)
		}
		if !alive || pidFileGone(pidFile) {
			fmt.Fprintf(stdout, "stopped (pid %d)\n", pid)
			return 0
		}
		if time.Now().After(deadline) {
			return fail(stderr, fmt.Errorf("mt did not stop within %s (pid %d)", stopWait, pid))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// pidFileGone reports whether no pid file is at path any more: removed, or
// on a path that cannot hold one, the two cases daemonStatus reads as no
// daemon. Any other error leaves the question open, so the caller waits on.
func pidFileGone(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// parseDaemonReport reads the line the daemon child sent down its pipe: ok
// <pid> once every bridge listens, error <message> when it could not start.
// Anything else, no line at all included, means the child went down before
// it could report, and only its log file can say why.
func parseDaemonReport(report, logFile string) (int, error) {
	line, _, _ := strings.Cut(report, "\n")
	if text, ok := strings.CutPrefix(line, "ok "); ok {
		if pid, err := strconv.Atoi(text); err == nil && pid > 0 {
			return pid, nil
		}
	}
	if message, ok := strings.CutPrefix(line, "error "); ok {
		return 0, errors.New(message)
	}
	return 0, fmt.Errorf("mt exited before it was ready; see %s", logFile)
}

// reportText is the one line a daemon child sends down its pipe: newlines
// would make several reports out of one message.
func reportText(format string, args ...any) string {
	return strings.ReplaceAll(fmt.Sprintf(format, args...), "\n", " ")
}
