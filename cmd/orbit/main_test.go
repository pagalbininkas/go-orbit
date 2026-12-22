package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runCLI(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return out.String(), errb.String(), code
}

// TestBootstrapAndTokenWithoutUI covers the first-token bootstrap path: create
// the first administrator and print a root token once, without the web UI.
func TestBootstrapAndTokenWithoutUI(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("ORBIT_DATABASE_PATH", filepath.Join(dir, "orbit.db"))
	t.Setenv("ORBIT_ADMIN_PASSWORD", "bootstrap password 1")
	if out, errs, code := runCLI(t, "admin", "bootstrap", "--username", "owner"); code != 0 || !strings.Contains(out, "created administrator owner") {
		t.Fatalf("bootstrap: %d %s %s", code, out, errs)
	}
	if _, errs, code := runCLI(t, "admin", "bootstrap", "--username", "again"); code == 0 || !strings.Contains(errs, "users already exist") {
		t.Fatalf("second bootstrap allowed: %d %s", code, errs)
	}
	out, errs, code := runCLI(t, "admin", "token", "create", "--username", "owner", "--name", "terraform", "--root")
	if code != 0 || !strings.HasPrefix(out, "orb_") || !strings.Contains(errs, "shown only once") || strings.Contains(errs, strings.TrimSpace(out)) {
		t.Fatalf("token create: %d out=%q err=%q", code, out, errs)
	}
	if _, errs, code := runCLI(t, "admin", "token", "create", "--username", "owner", "--name", "x", "--grants", "nope.perm"); code == 0 {
		t.Fatalf("invalid grant accepted: %s", errs)
	}
}

func TestConfigCheckReportsAllProblems(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ORBIT_LOG_LEVEL", "loud")
	t.Setenv("ORBIT_HTTP_READ_TIMEOUT", "soon")
	_, errs, code := runCLI(t, "config", "check")
	if code != 78 || !strings.Contains(errs, "log.level") || !strings.Contains(errs, "ORBIT_HTTP_READ_TIMEOUT") {
		t.Fatalf("%d %s", code, errs)
	}
}

// A path that 0.4 read differently is refused before anything is opened.
func TestDatabasePathWithURICharactersIsRefused(t *testing.T) {
	for name, args := range map[string][]string{
		"config check": {"config", "check"}, "serve": {"serve"}, "migrate": {"migrate"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("ORBIT_DATABASE_PATH", "a#b.db")
			_, errs, code := runCLI(t, args...)
			if code != 78 || !strings.Contains(errs, `database.path: must not contain`) || !strings.Contains(errs, `kept this database in "a"`) {
				t.Fatalf("%d %s", code, errs)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Fatalf("files were created: %v %v", files, err)
			}
		})
	}
}

func TestUsageMistakesExit2(t *testing.T) {
	for name, args := range map[string][]string{"no command": nil, "unknown command": {"frobnicate"}} {
		t.Run(name, func(t *testing.T) {
			out, errs, code := runCLI(t, args...)
			if code != 2 || out != "" || !strings.Contains(errs, "Usage: orbit <command>") {
				t.Fatalf("%d out=%q err=%q", code, out, errs)
			}
		})
	}
	if _, errs, code := runCLI(t, "frobnicate"); code != 2 || !strings.HasPrefix(errs, "orbit: unknown command \"frobnicate\"\n\n") {
		t.Fatalf("%d %q", code, errs)
	}
}

// A configuration error exits 78 from a feature file's command too.
func TestExtraCommandConfigErrorExits78(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ORBIT_LOG_LEVEL", "loud")
	_, errs, code := runCLI(t, "admin", "set-password", "--username", "owner")
	if code != 78 || !strings.HasPrefix(errs, "orbit: ") || !strings.Contains(errs, "log.level") {
		t.Fatalf("%d %q", code, errs)
	}
}

func TestHealthcheckAndVersion(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	if out, errs, code := runCLI(t, "healthcheck", "--url", srv.URL); code != 0 || out != "ok\n" {
		t.Fatalf("%d out=%q err=%q", code, out, errs)
	}
	status = http.StatusServiceUnavailable
	if out, errs, code := runCLI(t, "healthcheck", "--url", srv.URL); code != 1 || out != "" || !strings.HasPrefix(errs, "orbit: ") {
		t.Fatalf("%d out=%q err=%q", code, out, errs)
	}
	if out, _, code := runCLI(t, "version"); code != 0 || out != version+"\n" {
		t.Fatalf("%d %q", code, out)
	}
}
