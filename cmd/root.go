/*
Copyright © 2026 Atom Pi <coder.atompi@gmail.com>

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in
all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
THE SOFTWARE.
*/
package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/atompi/mt/internal/bridge"
	"github.com/atompi/mt/internal/config"
	"github.com/spf13/cobra"
)

var (
	cfgFile  string
	debug    bool
	daemon   bool
	stop     bool
	status   bool
	exitCode int
)

// rootCmd represents the base command when called without any subcommands.
var rootCmd = &cobra.Command{
	Use:   "mt",
	Short: "Expose local stdio MCP servers over Streamable HTTP",
	RunE: func(cmd *cobra.Command, args []string) error {
		exitCode = run(cmd.Context(), invocation{
			config:      cfgFile,
			debug:       debug,
			daemon:      daemon,
			daemonGiven: cmd.Flags().Changed("daemon"),
			stop:        stop,
			status:      status,
		}, os.Stdout, os.Stderr)
		return nil
	},
}

// Execute runs mt and returns its exit code: run's, or 1 for a command line
// cobra could not read, which cobra reports itself.
func Execute() int {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := rootCmd.ExecuteContext(ctx); err != nil {
		return 1
	}
	return exitCode
}

func init() {
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file path (default is $HOME/.mt.yaml)")
	rootCmd.PersistentFlags().BoolVar(&debug, "debug", false, "log every request")
	rootCmd.PersistentFlags().BoolVarP(&daemon, "daemon", "d", false, "run in the background")
	rootCmd.PersistentFlags().BoolVar(&stop, "stop", false, "stop the running daemon")
	rootCmd.PersistentFlags().BoolVar(&status, "status", false, "report whether mt is running")
}

// invocation is one mt command as it was given: the config file, empty for
// the default, and the flags. daemonGiven tells a --daemon on the command
// line apart from the default, so that --daemon=false overrides
// server.daemon.
type invocation struct {
	config string
	debug  bool
	// daemon is -d's value, daemonGiven whether it was given at all.
	daemon, daemonGiven bool
	stop, status        bool
}

// run is mt: it loads the configuration, and then either answers --stop or
// --status from the pid file alone, or opens the log file and serves in the
// foreground, or starts the daemon that serves in the background when asked
// to, unless it is that daemon itself. It returns the exit code and reports
// every error itself, on stderr; stdout carries the one line mt -d prints on
// success and the answer a control command gives.
func run(ctx context.Context, in invocation, stdout, stderr io.Writer) int {
	// The daemon switch is what the command line said, -d and --daemon=false
	// alike; server.daemon does not count, or --stop could never stop a
	// configuration that runs as a daemon.
	controls := 0
	for _, asked := range []bool{in.stop, in.status, in.daemon || in.daemonGiven} {
		if asked {
			controls++
		}
	}
	if controls > 1 {
		return fail(stderr, errors.New("--stop, --status and --daemon cannot be combined"))
	}
	if in.config == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fail(stderr, fmt.Errorf("resolve the config file: %w", err))
		}
		in.config = filepath.Join(home, ".mt.yaml")
	}
	info, err := os.Stat(in.config)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail(stderr, fmt.Errorf("config file not found: %s", in.config))
		}
		return fail(stderr, err)
	}
	cfg, err := config.Load(in.config)
	if err != nil {
		return fail(stderr, err)
	}
	// The control commands answer from the pid file alone, so they come
	// before the log file: they must work even where it cannot be created.
	if in.status {
		running, pid, err := daemonStatus(cfg.PidFilePath())
		if err != nil {
			return fail(stderr, err)
		}
		if running {
			fmt.Fprintf(stdout, "running (pid %d)\n", pid)
			return 0
		}
		fmt.Fprintln(stdout, "not running")
		return 3
	}
	if in.stop {
		return stopDaemon(cfg.PidFilePath(), stdout, stderr)
	}
	if err := openLogFile(cfg.Log.File); err != nil {
		return fail(stderr, fmt.Errorf("log file %s: %w", cfg.Log.File, err))
	}
	level := logLevel(cfg.Log.Level, in.debug)
	if _, child := os.LookupEnv(daemonChildEnv); child {
		return serveDaemon(ctx, cfg, level, stderr)
	}
	logger, closeLog := newLogger(cfg.Log, level, stderr)
	defer closeLog()
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		logger.Warn("config file is readable by other users", "component", "cmd", "path", in.config, "perm", perm.String())
	}
	background := cfg.Server.Daemon
	if in.daemonGiven {
		background = in.daemon
	}
	if background {
		return startInBackground(ctx, in, cfg, stdout, stderr)
	}
	if err := bridge.Serve(ctx, cfg.MCPs, &bridge.Options{Logger: logger}); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// fail reports err on stderr and returns 1, the exit code of every failure.
func fail(stderr io.Writer, err error) int {
	fmt.Fprintf(stderr, "Error: %v\n", err)
	return 1
}

// startInBackground runs the parent's side of daemon mode: it makes sure no
// daemon is running under the pid file, then starts one and reports its pid.
// ctx ending while it waits for the daemon ends the wait, not the daemon.
func startInBackground(ctx context.Context, in invocation, cfg config.Root, stdout, stderr io.Writer) int {
	running, pid, err := daemonStatus(cfg.PidFilePath())
	if err != nil {
		return fail(stderr, err)
	}
	if running {
		return fail(stderr, fmt.Errorf("mt is already running (pid %d)", pid))
	}
	// The pid file is left over from a daemon that died without cleaning up:
	// the new one has to claim the file afresh.
	if pid != 0 {
		if err := os.Remove(cfg.PidFilePath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(stderr, err)
		}
	}
	pid, err = startDaemon(ctx, in.config, in.debug, cfg.Log.File)
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "mt started in the background (pid %d), logs: %s\n", pid, cfg.Log.File)
	return 0
}

// serveDaemon is the daemon child's side: it claims the pid file, logs to the
// file alone, and serves, telling the parent through the pipe how it went.
func serveDaemon(ctx context.Context, cfg config.Root, level slog.Level, stderr io.Writer) int {
	// The upstream processes inherit the environment, and the marker in it
	// would make each of them a daemon child too.
	os.Unsetenv(daemonChildEnv)
	ignoreHup()
	pipe, err := daemonReport()
	if err != nil {
		return fail(stderr, err)
	}
	// The parent reads the pipe up to its close, so the first report ends it;
	// an error after that is for the log alone.
	reported := false
	report := func(format string, args ...any) {
		if reported {
			return
		}
		reported = true
		fmt.Fprintln(pipe, reportText(format, args...))
		pipe.Close()
	}
	logger, closeLog := newLogger(cfg.Log, level, nil)
	defer closeLog()
	failed := func(err error) int {
		logger.Error("mt stopped with an error", "component", "cmd", "err", err)
		report("error %v", err)
		return 1
	}
	pid := os.Getpid()
	if err := claimPidFile(cfg.PidFilePath(), pid); err != nil {
		return failed(err)
	}
	defer releasePidFile(cfg.PidFilePath(), pid)
	err = bridge.Serve(ctx, cfg.MCPs, &bridge.Options{Logger: logger, Ready: func() { report("ok %d", pid) }})
	if err != nil {
		return failed(err)
	}
	return 0
}
