package cmd

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/atompi/mt/internal/config"
	"gopkg.in/natefinch/lumberjack.v2"
)

// multiHandler fans each record out to every destination, so a file and the
// console carry the same records. Destinations are independent: one that
// fails neither reports an error nor keeps the others from logging.
type multiHandler []slog.Handler

func (m multiHandler) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range m {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (m multiHandler) Handle(ctx context.Context, r slog.Record) error {
	for _, h := range m {
		// A full disk on one destination must not stop the others.
		_ = h.Handle(ctx, r.Clone())
	}
	return nil
}

func (m multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(multiHandler, len(m))
	for i, h := range m {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (m multiHandler) WithGroup(name string) slog.Handler {
	out := make(multiHandler, len(m))
	for i, h := range m {
		out[i] = h.WithGroup(name)
	}
	return out
}

// openLogFile creates the log file's parent directory and the file itself
// without disturbing either when they already exist. lumberjack opens the
// file for writing itself; opening it here only surfaces the failure early,
// before any bridge starts.
func openLogFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// newLogger builds the logger mt serves with: every record goes to the
// rotating file cfg.File and, unless stderr is nil, to stderr too. close only
// closes the file, lumberjack writing unbuffered, so there is nothing to
// flush; it cannot stop lumberjack's own backup cleanup.
func newLogger(cfg config.Log, level slog.Level, stderr io.Writer) (*slog.Logger, func()) {
	file := &lumberjack.Logger{
		Filename:   cfg.File,
		MaxSize:    cfg.MaxSize,
		MaxBackups: cfg.MaxBackups,
		LocalTime:  true,
	}
	opts := &slog.HandlerOptions{Level: level}
	handlers := multiHandler{slog.NewTextHandler(file, opts)}
	if stderr != nil {
		handlers = append(handlers, slog.NewTextHandler(stderr, opts))
	}
	return slog.New(handlers), func() { _ = file.Close() }
}

// logLevel resolves the effective level: --debug wins over the configured
// one, and a level config.Load has not vetted falls back to Info.
func logLevel(configured string, debug bool) slog.Level {
	if debug {
		return slog.LevelDebug
	}
	switch strings.ToLower(configured) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
