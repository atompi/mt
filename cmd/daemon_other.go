//go:build !unix

package cmd

import (
	"context"
	"os"
)

// Daemon mode is Linux and macOS only: every step of it fails the one way,
// which run reports before any daemon starts.

func startDaemon(ctx context.Context, configPath string, debug bool, logFile string) (int, error) {
	return 0, errDaemonUnsupported
}

func daemonReport() (*os.File, error) {
	return nil, errDaemonUnsupported
}

func processAlive(pid int) (bool, error) {
	return false, errDaemonUnsupported
}

func terminate(pid int) error {
	return errDaemonUnsupported
}

func ignoreHup() {}
