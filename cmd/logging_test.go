package cmd

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/atompi/mt/internal/config"
)

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestMultiHandler_OneFailingDestinationKeepsTheOther(t *testing.T) {
	var kept bytes.Buffer
	h := multiHandler{slog.NewTextHandler(failWriter{}, nil), slog.NewTextHandler(&kept, nil)}
	if err := h.Handle(context.Background(), slog.NewRecord(time.Now(), slog.LevelInfo, "still here", 0)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(kept.String(), "still here") {
		t.Errorf("the working destination got %q", kept.String())
	}
}

func TestMultiHandler_CarriesAttrsAndGroupsToEveryDestination(t *testing.T) {
	var first, second bytes.Buffer
	m := multiHandler{slog.NewTextHandler(&first, nil), slog.NewTextHandler(&second, nil)}
	h := m.WithAttrs([]slog.Attr{slog.String("bridge", "abc")}).WithGroup("request")
	r := slog.NewRecord(time.Now(), slog.LevelDebug, "relaying", 0)
	r.AddAttrs(slog.String("method", "initialize"))
	if err := h.Handle(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	for name, buf := range map[string]*bytes.Buffer{"first": &first, "second": &second} {
		for _, want := range []string{`bridge=abc`, `request.method=initialize`, `msg=relaying`} {
			if !strings.Contains(buf.String(), want) {
				t.Errorf("the %s destination lacks %q:\n%s", name, want, buf.String())
			}
		}
	}
}

func TestOpenLogFile(t *testing.T) {
	t.Run("creates the directory and the file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "logs", "mt.log")
		if err := openLogFile(path); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("log file mode = %o, want 600", info.Mode().Perm())
		}
	})
	t.Run("keeps an existing file as it is", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mt.log")
		if err := os.WriteFile(path, []byte("earlier\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := openLogFile(path); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "earlier\n" {
			t.Errorf("content = %q, want it kept", got)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 {
			t.Errorf("mode = %v, %v; want 640 kept", info, err)
		}
	})
	t.Run("fails when the parent is a file", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(blocker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := openLogFile(filepath.Join(blocker, "logs", "mt.log")); err == nil {
			t.Error("want an error")
		}
	})
	t.Run("fails when the path is a directory", func(t *testing.T) {
		if err := openLogFile(t.TempDir()); err == nil {
			t.Error("want an error")
		}
	})
}

func TestNewLogger_WritesToTheFileAndToStderr(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mt.log")
	var console bytes.Buffer
	logger, closeLog := newLogger(config.Log{File: path, MaxSize: 100, MaxBackups: 3}, slog.LevelInfo, &console)
	logger.Info("hello both")
	closeLog()
	logged, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"file": string(logged), "stderr": console.String()} {
		// TextHandler quotes the message because it contains a space.
		if !strings.Contains(text, `msg="hello both"`) {
			t.Errorf("the record is not in %s: %q", name, text)
		}
	}
}

func TestNewLogger_RotatesBySizeAndKeepsTheLatestBackups(t *testing.T) {
	dir := t.TempDir()
	logger, closeLog := newLogger(config.Log{File: filepath.Join(dir, "mt.log"), MaxSize: 1, MaxBackups: 2}, slog.LevelInfo, nil)
	line := strings.Repeat("x", 4093) // one record comes to about 4 KB
	for range 900 {
		logger.Info(line)
	}
	closeLog()
	// Removing old backups runs on its own, so poll for it.
	name := regexp.MustCompile(`^mt-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}\.\d{3}\.log$`)
	var backups []string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		backups = backups[:0]
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if name.MatchString(e.Name()) {
				backups = append(backups, e.Name())
			}
		}
		if len(backups) <= 2 || time.Now().After(deadline) {
			break
		}
	}
	if len(backups) != 2 {
		t.Errorf("backups = %v, want exactly the latest 2", backups)
	}
	if info, err := os.Stat(filepath.Join(dir, "mt.log")); err != nil || info.Size() > 1<<20 {
		t.Errorf("current file: %v, %v; want at most 1 MB", info, err)
	}
}

func TestLogLevel(t *testing.T) {
	for _, tt := range []struct {
		configured string
		debug      bool
		want       slog.Level
	}{
		{"info", false, slog.LevelInfo},
		{"debug", false, slog.LevelDebug},
		{"warn", false, slog.LevelWarn},
		{"error", false, slog.LevelError},
		{"error", true, slog.LevelDebug},
	} {
		if got := logLevel(tt.configured, tt.debug); got != tt.want {
			t.Errorf("logLevel(%q, %v) = %v, want %v", tt.configured, tt.debug, got, tt.want)
		}
	}
}
