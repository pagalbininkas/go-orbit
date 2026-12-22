package config

import (
	"bytes"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite generated example files")

func envFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if v, ok := m[p]; ok {
			return []byte(v), nil
		}
		return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
	}
}

func problems(t *testing.T, err error) []string {
	t.Helper()
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("want *config.Error, got %v", err)
	}
	return ce.Problems
}

func TestLoadDefaultsAreValid(t *testing.T) {
	l, err := Load(Options{LookupEnv: envFrom(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if l.Config.HTTP.Listen != "127.0.0.1:8080" || l.Sources["http.listen"] != SourceDefault {
		t.Fatalf("unexpected default listen %q from %s", l.Config.HTTP.Listen, l.Sources["http.listen"])
	}
}

func TestPrecedence(t *testing.T) {
	yamlFile := "http:\n  listen: 127.0.0.1:1000\n  read_timeout: 5s\nlog:\n  level: debug\n"
	tests := []struct {
		name      string
		env       map[string]string
		overrides map[string]string
		want      string
		source    Source
	}{
		{name: "file over default", want: "127.0.0.1:1000", source: SourceFile},
		{name: "env over file", env: map[string]string{"ORBIT_HTTP_LISTEN": "127.0.0.1:2000"}, want: "127.0.0.1:2000", source: SourceEnv},
		{
			name: "flag over env", env: map[string]string{"ORBIT_HTTP_LISTEN": "127.0.0.1:2000"},
			overrides: map[string]string{"http.listen": "127.0.0.1:3000"}, want: "127.0.0.1:3000", source: SourceFlag,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := Load(Options{
				Path: "orbit.yaml", LookupEnv: envFrom(tt.env), Overrides: tt.overrides,
				ReadFile: files(map[string]string{"orbit.yaml": yamlFile}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if l.Config.HTTP.Listen != tt.want || l.Sources["http.listen"] != tt.source {
				t.Fatalf("got %q (%s), want %q (%s)", l.Config.HTTP.Listen, l.Sources["http.listen"], tt.want, tt.source)
			}
			if l.Config.HTTP.ReadTimeout != 5*time.Second || l.Config.Log.Level != "debug" {
				t.Fatalf("file values not applied: %+v", l.Config.HTTP)
			}
		})
	}
}

func TestLoadReportsAllProblemsWithKeys(t *testing.T) {
	yamlFile := strings.Join([]string{
		"http:",
		"  listn: x",           // unknown key
		"  read_timeout: soon", // bad duration
		"auth:",
		"  oidc:",
		"    client_secret: s3", // secret in file
		"log:",
		"  level: loud", // validation
		"bogus: 1",
		"links:",
		"  per_minute: 0", // validation
		"trash:",
		"  retention: 30m", // validation
	}, "\n")
	_, err := Load(Options{
		Path: "c.yaml", LookupEnv: envFrom(map[string]string{"ORBIT_HTTP_MAX_BODY_BYTES": "lots"}),
		ReadFile: files(map[string]string{"c.yaml": yamlFile}),
	})
	got := strings.Join(problems(t, err), "\n")
	for _, want := range []string{
		"http.listn (line 2): unknown key",
		"http.read_timeout (line 3): invalid duration",
		"auth.oidc.client_secret (line 6): secret values are not allowed",
		"ORBIT_AUTH_OIDC_CLIENT_SECRET",
		"log.level: must be one of",
		"bogus (line 9): unknown key",
		"ORBIT_HTTP_MAX_BODY_BYTES: invalid integer",
		"trash.retention: must be at least 1h",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing problem %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "s3") {
		t.Fatal("secret value leaked into error")
	}
}

// SQLite read the "file:"+path of Orbit 0.4 as a URI, so these paths did not
// name the file that held the data.
func TestDatabasePathRefused(t *testing.T) {
	for path, want := range map[string]string{
		"data/a#b.db":     `kept this database in "data/a".`,
		"data/a%20b.db":   `kept this database in "data/a b.db".`,
		"data/a%23b#c.db": `kept this database in "data/a#b".`,
		"data/a?b.db":     `kept this database in "data/a".`,
		"data/100%.db":    `kept this database in "data/100%.db".`,
		"data/#1/o.db":    `must not contain "?", "#" or "%"`,
		":memory:":        `must not start with ":"`,
		"file:data/o.db":  `must be a plain file path, not a "file:" URI`,
	} {
		t.Run(path, func(t *testing.T) {
			c := Defaults()
			c.Database.Path = path
			got := strings.Join(problems(t, c.Validate()), "\n")
			// The message ends the sentence about the old file with more advice.
			want := strings.Replace(want, `".`, `". With Orbit stopped`, 1)
			if !strings.Contains(got, "database.path: ") || !strings.Contains(got, want) {
				t.Fatalf("want %q in %q", want, got)
			}
		})
	}
}

func TestMissingFile(t *testing.T) {
	if _, err := Load(Options{Path: "nope.yaml", PathOptional: true, LookupEnv: envFrom(nil), ReadFile: files(nil)}); err != nil {
		t.Fatalf("optional missing file should load: %v", err)
	}
	if _, err := Load(Options{Path: "nope.yaml", LookupEnv: envFrom(nil), ReadFile: files(nil)}); err == nil {
		t.Fatal("explicit missing file must fail")
	}
}

func TestSecretFromFileAndEnv(t *testing.T) {
	base := map[string]string{
		"ORBIT_AUTH_OIDC_ENABLED":   "true",
		"ORBIT_AUTH_OIDC_ISSUER":    "https://id.example",
		"ORBIT_AUTH_OIDC_CLIENT_ID": "orbit",
	}
	t.Run("missing secret is reported", func(t *testing.T) {
		_, err := Load(Options{LookupEnv: envFrom(base), ReadFile: files(nil)})
		if !strings.Contains(strings.Join(problems(t, err), "\n"), "auth.oidc.client_secret: required") {
			t.Fatal(err)
		}
	})
	t.Run("file", func(t *testing.T) {
		env := map[string]string{"ORBIT_AUTH_OIDC_CLIENT_SECRET_FILE": "/run/s"}
		for k, v := range base {
			env[k] = v
		}
		l, err := Load(Options{LookupEnv: envFrom(env), ReadFile: files(map[string]string{"/run/s": "from-file\n"})})
		if err != nil {
			t.Fatal(err)
		}
		if l.Config.Auth.OIDC.ClientSecret != "from-file" {
			t.Fatalf("got %q", l.Config.Auth.OIDC.ClientSecret)
		}
	})
	t.Run("env wins over file", func(t *testing.T) {
		env := map[string]string{"ORBIT_AUTH_OIDC_CLIENT_SECRET_FILE": "/run/s", "ORBIT_AUTH_OIDC_CLIENT_SECRET": "from-env"}
		for k, v := range base {
			env[k] = v
		}
		l, err := Load(Options{LookupEnv: envFrom(env), ReadFile: files(map[string]string{"/run/s": "from-file"})})
		if err != nil {
			t.Fatal(err)
		}
		if l.Config.Auth.OIDC.ClientSecret != "from-env" {
			t.Fatalf("got %q", l.Config.Auth.OIDC.ClientSecret)
		}
	})
	t.Run("secret rejected on command line", func(t *testing.T) {
		_, err := Load(Options{LookupEnv: envFrom(nil), Overrides: map[string]string{"auth.oidc.client_secret": "x"}})
		if !strings.Contains(strings.Join(problems(t, err), "\n"), "cannot be passed on the command line") {
			t.Fatal(err)
		}
	})
}

func TestEnvLists(t *testing.T) {
	l, err := Load(Options{LookupEnv: envFrom(map[string]string{"ORBIT_AUTH_OIDC_SCOPES": "openid, email ,groups"})})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Config.Auth.OIDC.Scopes, "|"); got != "openid|email|groups" {
		t.Fatalf("got %q", got)
	}
}

func TestEnvNames(t *testing.T) {
	c := Defaults()
	seen := map[string]string{}
	for _, f := range Fields(&c) {
		if f.Desc == "" {
			t.Errorf("%s has no description", f.Path)
		}
		if f.Env != "ORBIT_"+strings.ToUpper(strings.ReplaceAll(f.Path, ".", "_")) {
			t.Errorf("%s: bad env name %s", f.Path, f.Env)
		}
		if prev, dup := seen[f.Env]; dup {
			t.Errorf("env %s used by %s and %s", f.Env, prev, f.Path)
		}
		seen[f.Env] = f.Path
		if f.Secret {
			if _, ok := seenField(c, f.Path+"_file"); !ok {
				t.Errorf("secret %s has no %s_file companion", f.Path, f.Path)
			}
		}
	}
	if EnvName("http.listen") != "ORBIT_HTTP_LISTEN" {
		t.Fatal("http.listen mapping")
	}
}

func seenField(c Config, path string) (Field, bool) {
	for _, f := range Fields(&c) {
		if f.Path == path {
			return f, true
		}
	}
	return Field{}, false
}

func TestEnvTableHasNoSecrets(t *testing.T) {
	var b bytes.Buffer
	if err := WriteEnvTable(&b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "ORBIT_AUTH_OIDC_CLIENT_SECRET") || !strings.Contains(b.String(), "(secret)") {
		t.Fatal("secret variables must be listed and marked")
	}
}

// TestExamplesInSync keeps orbit.example.yaml and .env.example identical to
// what the code generates. Run `go test ./internal/config -update` after
// adding or changing keys.
func TestExamplesInSync(t *testing.T) {
	for _, tc := range []struct {
		file string
		gen  func(*bytes.Buffer) error
	}{
		{"orbit.example.yaml", func(b *bytes.Buffer) error { return WriteExampleYAML(b) }},
		{".env.example", func(b *bytes.Buffer) error { return WriteDotenvExample(b) }},
	} {
		var b bytes.Buffer
		if err := tc.gen(&b); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join("..", "..", tc.file)
		if *update {
			if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil { //nolint:gosec // repository file
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path) //nolint:gosec // repository file
		if err != nil {
			t.Fatalf("%s: %v (run go test ./internal/config -update)", tc.file, err)
		}
		if !bytes.Equal(got, b.Bytes()) {
			t.Fatalf("%s is out of date; run go test ./internal/config -update", tc.file)
		}
	}
}

// TestExampleYAMLLoads proves the example parses with no unknown keys and
// yields exactly the defaults.
func TestExampleYAMLLoads(t *testing.T) {
	var b bytes.Buffer
	if err := WriteExampleYAML(&b); err != nil {
		t.Fatal(err)
	}
	l, err := Load(Options{Path: "x.yaml", LookupEnv: envFrom(nil), ReadFile: files(map[string]string{"x.yaml": b.String()})})
	if err != nil {
		t.Fatal(err)
	}
	def := Defaults()
	want, got := Fields(&def), Fields(&l.Config)
	for i := range want {
		if want[i].Format() != got[i].Format() {
			t.Errorf("%s: example %q != default %q", want[i].Path, got[i].Format(), want[i].Format())
		}
		if !want[i].Secret && l.Sources[want[i].Path] != SourceFile {
			t.Errorf("%s missing from example", want[i].Path)
		}
	}
}

func TestParseDotenv(t *testing.T) {
	in := strings.Join([]string{
		"# comment",
		"",
		"A=1",
		"export B = two words # trailing",
		`C="quoted # not comment\n"`,
		`D='single $NOEXPAND'`,
		"E=",
		"F=${A}",
	}, "\n")
	kvs, err := ParseDotenv(".env", []byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "1", "B": "two words", "C": "quoted # not comment\n", "D": "single $NOEXPAND", "E": "", "F": "${A}"}
	if len(kvs) != len(want) {
		t.Fatalf("got %d vars", len(kvs))
	}
	for _, kv := range kvs {
		if want[kv.Key] != kv.Value {
			t.Errorf("%s = %q, want %q", kv.Key, kv.Value, want[kv.Key])
		}
	}
}

func TestParseDotenvErrors(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"A=1\nnot a pair", ".env:2: expected KEY=VALUE"},
		{"1A=x", ".env:1: invalid variable name"},
		{"A=\"open", ".env:1: unterminated quoted value"},
		{"A='x' y", ".env:1: unexpected characters"},
	} {
		_, err := ParseDotenv(".env", []byte(tc.in))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %q", tc.in, err, tc.want)
		}
	}
}

func TestLoadDotenvRealEnvWins(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "custom.env")
	if err := os.WriteFile(p, []byte("ORBIT_LOG_LEVEL=debug\nORBIT_LOG_FORMAT=text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"ORBIT_ENV_FILE": p, "ORBIT_LOG_LEVEL": "warn"}
	set := map[string]string{}
	name, names, err := LoadDotenv(envFrom(env), func(k, v string) error { set[k] = v; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if name != p || len(names) != 1 || names[0] != "ORBIT_LOG_FORMAT" || set["ORBIT_LOG_FORMAT"] != "text" {
		t.Fatalf("name=%s names=%v set=%v", name, names, set)
	}
	if _, ok := set["ORBIT_LOG_LEVEL"]; ok {
		t.Fatal("real environment must win")
	}
	// Missing default .env is fine; missing explicit file is an error.
	t.Chdir(dir)
	if _, _, err := LoadDotenv(envFrom(nil), nil); err != nil {
		t.Fatalf("missing ./.env: %v", err)
	}
	if _, _, err := LoadDotenv(envFrom(map[string]string{"ORBIT_ENV_FILE": "absent"}), nil); err == nil {
		t.Fatal("explicit missing env file must fail")
	}
}
