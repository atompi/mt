package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const userSample = `mcps:
- name: abc
  listen: 0.0.0.0:8080
  token: secret
  cmd: npx
  args:
  - abc
  - --mcp
  env:
  - ABC: abc
  - BCD: bcd
- name: bcd
  listen: 0.0.0.0:8081
  token: secret
  cmd: npx
  args:
  - bcd
  - --mcp
  env:
  - ABC: abc
  - BCD: bcd
`

func writeFile(t *testing.T, content string, perm fs.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad_DecodesUserSample(t *testing.T) {
	got, err := Load(writeFile(t, userSample, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.MCPs) != 2 {
		t.Fatalf("got %d bridges, want 2", len(got.MCPs))
	}
	abc, bcd := got.MCPs[0], got.MCPs[1]
	if abc.Name != "abc" || abc.Listen != "0.0.0.0:8080" || abc.Token != "secret" {
		t.Errorf("first bridge decoded as %+v", abc)
	}
	if !slices.Equal(bcd.Args, []string{"bcd", "--mcp"}) {
		t.Errorf("second bridge decoded as %+v", bcd)
	}
	want := []map[string]string{{"ABC": "abc"}, {"BCD": "bcd"}}
	if !reflect.DeepEqual(bcd.Env, want) {
		t.Errorf("env = %#v, want %#v (key case must survive)", bcd.Env, want)
	}
}

func TestLoad_UnknownFieldIsError(t *testing.T) {
	_, err := Load(writeFile(t, "mcps:\n- name: a\n  stateles: true\n", 0o600))
	if err == nil || !strings.Contains(err.Error(), "stateles") {
		t.Fatalf("want an error naming the unknown field, got %v", err)
	}
}

const oneValid = "mcps:\n- name: a\n  listen: 127.0.0.1:8080\n  token: t\n  cmd: x\n"

func TestValidate_ReportsTheLocation(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{"no entries", "mcps: []\n", "at least one"},
		{"missing name", "mcps:\n- listen: 127.0.0.1:8080\n  token: t\n  cmd: x\n", "mcps[0]: name"},
		{"missing token", oneValid + "- name: b\n  listen: 127.0.0.1:8081\n  cmd: x\n", "mcps[1] (b): token"},
		{"missing cmd", oneValid + "- name: b\n  listen: 127.0.0.1:8081\n  token: t\n", "mcps[1] (b): cmd"},
		{"listen without port", "mcps:\n- name: a\n  listen: 8080\n  token: t\n  cmd: x\n", "mcps[0] (a): listen"},
		{"port out of range", "mcps:\n- name: a\n  listen: 127.0.0.1:70000\n  token: t\n  cmd: x\n", "mcps[0] (a): listen"},
		{"duplicate name", oneValid + "- name: a\n  listen: 127.0.0.1:8081\n  token: t\n  cmd: x\n", `mcps[1] (a): duplicate name "a"`},
		{"duplicate listen", oneValid + "- name: b\n  listen: 127.0.0.1:8080\n  token: t\n  cmd: x\n", `mcps[1] (b): duplicate listen "127.0.0.1:8080"`},
		{"token with space", "mcps:\n- name: a\n  listen: 127.0.0.1:8080\n  token: two words\n  cmd: x\n", "mcps[0] (a): token"},
		{"env entry with two keys", oneValid + "  env:\n  - ABC: abc\n    BCD: bcd\n", "mcps[0] (a): env entry must have exactly one key"},
		{"env entry with empty key", oneValid + "  env:\n  - \"\": v\n", "mcps[0] (a): env key must not be empty"},
		{"unknown log level", oneValid + "log:\n  level: verbose\n", "log: level"},
		{"zero max_size", oneValid + "log:\n  max_size: 0\n", "log: max_size"},
		{"negative max_backups", oneValid + "log:\n  max_backups: -1\n", "log: max_backups"},
		{"blank log file", oneValid + "log:\n  file: \"  \"\n", "log: file"},
		{"blank pid file", oneValid + "server:\n  pid_file: \" \"\n", "server: pid_file"},
		{"unknown field under log", oneValid + "log:\n  levle: info\n", "levle"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeFile(t, tt.yaml, 0o600))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want error containing %q, got %v", tt.want, err)
			}
		})
	}
}

func TestLoad_LogAndServerDefaults(t *testing.T) {
	got, err := Load(writeFile(t, oneValid, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	want := Log{File: DefaultLogFile, Level: DefaultLogLevel, MaxSize: DefaultLogMaxSize, MaxBackups: DefaultLogMaxBackups}
	if got.Log != want || got.Server != (Server{}) {
		t.Errorf("log = %+v, server = %+v; want %+v and the zero server", got.Log, got.Server, want)
	}
	if got.PidFilePath() != "logs/mt.pid" {
		t.Errorf("pid file = %q, want logs/mt.pid", got.PidFilePath())
	}
}

func TestLoad_LogAndServerValues(t *testing.T) {
	doc := "log:\n  file: /var/log/mt/mt.log\n  level: WARN\n  max_size: 5\n  max_backups: 0\nserver:\n  daemon: true\n  pid_file: /run/mt.pid\n" + oneValid
	got, err := Load(writeFile(t, doc, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	want := Log{File: "/var/log/mt/mt.log", Level: "warn", MaxSize: 5, MaxBackups: 0}
	if got.Log != want {
		t.Errorf("log = %+v, want %+v", got.Log, want)
	}
	if !got.Server.Daemon || got.Server.PidFile != "/run/mt.pid" || got.PidFilePath() != "/run/mt.pid" {
		t.Errorf("server = %+v, pid file = %q", got.Server, got.PidFilePath())
	}
}

func TestPidFilePath_FollowsTheLogFile(t *testing.T) {
	for _, tt := range []struct {
		root Root
		want string
	}{
		{Root{Log: Log{File: "logs/mt.log"}}, "logs/mt.pid"},
		{Root{Log: Log{File: "/var/log/mt/server.log"}}, "/var/log/mt/server.pid"},
		{Root{Log: Log{File: "/var/log/mt/archive"}}, "/var/log/mt/archive.pid"},
		{Root{Log: Log{File: "/var/log/mt/a.log"}, Server: Server{PidFile: "/run/mt.pid"}}, "/run/mt.pid"},
	} {
		if got := tt.root.PidFilePath(); got != tt.want {
			t.Errorf("PidFilePath() with %+v = %q, want %q", tt.root, got, tt.want)
		}
	}
}

func TestEnvList(t *testing.T) {
	b := Bridge{Env: []map[string]string{{"ABC": "abc"}, {"BCD": "bcd"}}}
	if got := b.EnvList(); !slices.Equal(got, []string{"ABC=abc", "BCD=bcd"}) {
		t.Fatalf("EnvList() = %q", got)
	}
}

// A file with nothing to decode must say so and name itself, rather than
// surface the decoder's io.EOF.
func TestLoad_EmptyFileIsAnErrorNamingTheFile(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "comments only": "# nothing configured\n\n"} {
		path := writeFile(t, content, 0o600)
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "config file "+path+" is empty") {
			t.Errorf("%s: err = %v, want one naming %s as empty", name, err, path)
		}
	}
}

func TestLoad_StatelessIsGoneAndSaysSo(t *testing.T) {
	for _, tt := range []struct{ name, yaml, want string }{
		{"named bridge", oneValid + "  stateless: true\n", `mcps[0] (a): "stateless" is no longer a setting`},
		{"second bridge", oneValid + "- name: b\n  listen: 127.0.0.1:8081\n  token: t\n  stateless: false\n  cmd: x\n", `mcps[1] (b): "stateless" is no longer a setting`},
		// A key with no value counts as present: the line is there, and must go.
		{"no value", oneValid + "  stateless:\n", `mcps[0] (a): "stateless" is no longer a setting`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeFile(t, tt.yaml, 0o600))
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "delete this line") {
				t.Fatalf("err = %v, want it to name the bridge and the field and say to delete the line", err)
			}
		})
	}
}
