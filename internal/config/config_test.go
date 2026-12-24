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
  stateless: false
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
  stateless: true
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
	if abc.Name != "abc" || abc.Listen != "0.0.0.0:8080" || abc.Token != "secret" || abc.Stateless {
		t.Errorf("first bridge decoded as %+v", abc)
	}
	if !bcd.Stateless || !slices.Equal(bcd.Args, []string{"bcd", "--mcp"}) {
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
