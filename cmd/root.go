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
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/atompi/mt/internal/bridge"
	"github.com/atompi/mt/internal/config"
	"github.com/spf13/cobra"
)

var (
	cfgFile string
	debug   bool
)

// rootCmd represents the base command when called without any subcommands.
var rootCmd = &cobra.Command{
	Use:   "mt",
	Short: "Expose local stdio MCP servers over Streamable HTTP",
	RunE: func(cmd *cobra.Command, args []string) error {
		return run(cmd.Context(), cfgFile, debug, os.Stderr)
	},
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := rootCmd.ExecuteContext(ctx); err != nil {
		os.Exit(1)
	}
}

func init() {
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file path (default is $HOME/.mt.yaml)")
	rootCmd.PersistentFlags().BoolVar(&debug, "debug", false, "log every request")
}

// run loads the configuration at cfgPath, defaulting to $HOME/.mt.yaml, and
// serves one bridge per configured MCP server until ctx ends. debug turns the
// request logs on. stderr carries the logs beside the log file.
func run(ctx context.Context, cfgPath string, debug bool, stderr io.Writer) error {
	if cfgPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("resolve the config file: %w", err)
		}
		cfgPath = filepath.Join(home, ".mt.yaml")
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("config file not found: %s", cfgPath)
		}
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if err := openLogFile(cfg.Log.File); err != nil {
		return fmt.Errorf("log file %s: %w", cfg.Log.File, err)
	}
	logger, closeLog := newLogger(cfg.Log, logLevel(cfg.Log.Level, debug), stderr)
	defer closeLog()
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		logger.Warn("config file is readable by other users", "component", "cmd", "path", cfgPath, "perm", perm.String())
	}
	return bridge.Serve(ctx, cfg.MCPs, &bridge.Options{Logger: logger})
}
