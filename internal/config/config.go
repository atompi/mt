package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

const (
	DefaultLogFile       = "logs/mt.log"
	DefaultLogLevel      = "info"
	DefaultLogMaxSize    = 100
	DefaultLogMaxBackups = 30
)

type Bridge struct {
	Name   string              `yaml:"name"`
	Listen string              `yaml:"listen"`
	Token  string              `yaml:"token"`
	Cmd    string              `yaml:"cmd"`
	Args   []string            `yaml:"args"`
	Env    []map[string]string `yaml:"env"`
}

type Log struct {
	File       string `yaml:"file"`
	Level      string `yaml:"level"`
	MaxSize    int    `yaml:"max_size"`
	MaxBackups int    `yaml:"max_backups"`
}

type Server struct {
	Daemon  bool   `yaml:"daemon"`
	PidFile string `yaml:"pid_file"`
}

type Root struct {
	Log    Log      `yaml:"log"`
	Server Server   `yaml:"server"`
	MCPs   []Bridge `yaml:"mcps"`
}

// rawLog holds the log section as written: pointers tell an unset
// max_size or max_backups apart from an explicit 0, which is valid.
type rawLog struct {
	File       string `yaml:"file"`
	Level      string `yaml:"level"`
	MaxSize    *int   `yaml:"max_size"`
	MaxBackups *int   `yaml:"max_backups"`
}

type rawRoot struct {
	Log    rawLog   `yaml:"log"`
	Server Server   `yaml:"server"`
	MCPs   []Bridge `yaml:"mcps"`
}

func Load(path string) (Root, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return Root{}, err
	}
	// The strict decoder would only say the field is unknown, which leaves
	// the reader without a fix; a setting the bridge dropped is worth
	// naming before the document is judged by its own rules. A document
	// the loose pass cannot read goes on to the strict one, which reports
	// what is actually wrong.
	var loose struct {
		MCPs []map[string]any `yaml:"mcps"`
	}
	if err := yaml.Unmarshal(content, &loose); err == nil {
		for i, m := range loose.MCPs {
			if _, ok := m["stateless"]; ok {
				loc := fmt.Sprintf("mcps[%d]", i)
				if name, _ := m["name"].(string); name != "" {
					loc = fmt.Sprintf("mcps[%d] (%s)", i, name)
				}
				return Root{}, fmt.Errorf(`%s: "stateless" is no longer a setting, every bridge serves both protocol generations without sessions; delete this line`, loc)
			}
		}
	}
	var raw rawRoot
	dec := yaml.NewDecoder(bytes.NewReader(content))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			// An empty file, or one holding only comments and directives.
			return Root{}, fmt.Errorf("config file %s is empty", path)
		}
		return Root{}, err
	}
	if err := raw.Log.validate(raw.Server); err != nil {
		return Root{}, err
	}
	root := Root{MCPs: raw.MCPs}
	if err := root.Validate(); err != nil {
		return Root{}, err
	}
	root.Log = raw.Log.withDefaults()
	root.Server = raw.Server
	return root, nil
}

func (l rawLog) validate(s Server) error {
	if l.File != "" && strings.TrimSpace(l.File) == "" {
		return errors.New("log: file must not be blank")
	}
	switch strings.ToLower(l.Level) {
	case "", "debug", "info", "warn", "error":
	default:
		return errors.New("log: level must be debug, info, warn or error")
	}
	if l.MaxSize != nil && *l.MaxSize < 1 {
		return errors.New("log: max_size must be at least 1")
	}
	if l.MaxBackups != nil && *l.MaxBackups < 0 {
		return errors.New("log: max_backups must not be negative")
	}
	if s.PidFile != "" && strings.TrimSpace(s.PidFile) == "" {
		return errors.New("server: pid_file must not be blank")
	}
	return nil
}

func (l rawLog) withDefaults() Log {
	out := Log{File: l.File, Level: strings.ToLower(l.Level)}
	if out.File == "" {
		out.File = DefaultLogFile
	}
	if out.Level == "" {
		out.Level = DefaultLogLevel
	}
	out.MaxSize = DefaultLogMaxSize
	if l.MaxSize != nil {
		out.MaxSize = *l.MaxSize
	}
	out.MaxBackups = DefaultLogMaxBackups
	if l.MaxBackups != nil {
		out.MaxBackups = *l.MaxBackups
	}
	return out
}

func (r Root) PidFilePath() string {
	if r.Server.PidFile != "" {
		return r.Server.PidFile
	}
	name := filepath.Base(r.Log.File)
	return filepath.Join(filepath.Dir(r.Log.File), strings.TrimSuffix(name, filepath.Ext(name))+".pid")
}

func (r Root) Validate() error {
	if len(r.MCPs) == 0 {
		return errors.New("mcps must list at least one bridge")
	}
	names := make(map[string]bool, len(r.MCPs))
	listens := make(map[string]bool, len(r.MCPs))
	for i, b := range r.MCPs {
		loc := b.loc(i)
		if b.Name == "" {
			return fmt.Errorf("%s: name must not be empty", loc)
		}
		if !validListen(b.Listen) {
			return fmt.Errorf("%s: listen must be host:port with a port from 1 to 65535", loc)
		}
		if b.Token == "" {
			return fmt.Errorf("%s: token must not be empty", loc)
		}
		if !validToken(b.Token) {
			return fmt.Errorf("%s: token must not contain whitespace or control characters", loc)
		}
		if b.Cmd == "" {
			return fmt.Errorf("%s: cmd must not be empty", loc)
		}
		if names[b.Name] {
			return fmt.Errorf("%s: duplicate name %q", loc, b.Name)
		}
		names[b.Name] = true
		if listens[b.Listen] {
			return fmt.Errorf("%s: duplicate listen %q", loc, b.Listen)
		}
		listens[b.Listen] = true
		for _, entry := range b.Env {
			if len(entry) != 1 {
				return fmt.Errorf("%s: env entry must have exactly one key", loc)
			}
			for key := range entry {
				if key == "" {
					return fmt.Errorf("%s: env key must not be empty", loc)
				}
			}
		}
	}
	return nil
}

func (b Bridge) loc(i int) string {
	if b.Name == "" {
		return fmt.Sprintf("mcps[%d]", i)
	}
	return fmt.Sprintf("mcps[%d] (%s)", i, b.Name)
}

func (b Bridge) EnvList() []string {
	list := make([]string, 0, len(b.Env))
	for _, entry := range b.Env {
		for key, value := range entry {
			list = append(list, key+"="+value)
		}
	}
	return list
}

func validListen(addr string) bool {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func validToken(token string) bool {
	for _, r := range token {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
