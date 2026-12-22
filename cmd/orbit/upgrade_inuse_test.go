//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// holdDatabase starts a process that has the database open; stop ends it.
func holdDatabase(t *testing.T, path string) (stop func()) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	cmd := exec.CommandContext(ctx, exe)
	cmd.Env = append(os.Environ(), holdEnv+"="+path)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(func() {
		_ = in.Close()
		_ = cmd.Wait()
		cancel()
	})
	t.Cleanup(stop)
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("holder: %q %v", line, err)
	}
	return stop
}

func shortUpgradeWait(t *testing.T, wait time.Duration) {
	t.Helper()
	oldWait, oldPoll := serveUpgradeWait, upgradePoll
	serveUpgradeWait, upgradePoll = wait, 20*time.Millisecond
	t.Cleanup(func() { serveUpgradeWait, upgradePoll = oldWait, oldPoll })
}

// occupiedPort makes a serve that gets past the checks fail at listening
// instead of running on.
func occupiedPort(t *testing.T) {
	t.Helper()
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = busy.Close() })
	t.Setenv("ORBIT_HTTP_LISTEN", busy.Addr().String())
	t.Setenv("ORBIT_HTTP_MANAGEMENT_LISTEN", "")
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestUpgradeRefusesDatabaseInUse: serve waits and then refuses, and migrate
// refuses at once, to upgrade a database another process has open.
func TestUpgradeRefusesDatabaseInUse(t *testing.T) {
	db := v040Env(t)
	occupiedPort(t)
	const wait = 300 * time.Millisecond
	shortUpgradeWait(t, wait)
	stop := holdDatabase(t, db)
	// SQLite's own -wal and -shm files belong to the holder.
	files := func() []string {
		names, err := filepath.Glob(filepath.Join(filepath.Dir(db), "*"))
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(names, func(n string) bool {
			return strings.HasSuffix(n, "-wal") || strings.HasSuffix(n, "-shm") || strings.HasSuffix(n, ".lock")
		})
	}
	wantFiles, want := files(), readFile(t, db)
	for _, cmd := range []string{"serve", "migrate"} {
		start := time.Now()
		_, errs, code := runCLI(t, cmd)
		took := time.Since(start)
		if code != 1 || !strings.Contains(errs, "another process has it open") || strings.Contains(errs, "restoring") {
			t.Fatalf("%s: %d %s", cmd, code, errs)
		}
		if waited := strings.Contains(errs, "db.upgrade.waiting"); waited != (cmd == "serve") || (cmd == "serve" && took < wait) {
			t.Fatalf("%s waited %v: %s", cmd, took, errs)
		}
		if got := files(); !slices.Equal(got, wantFiles) {
			t.Fatalf("%s: files %v, want %v", cmd, got, wantFiles)
		}
		if !bytes.Equal(readFile(t, db), want) {
			t.Fatalf("%s changed the database", cmd)
		}
	}
	stop()
	if _, errs, code := runCLI(t, "migrate"); code != 0 {
		t.Fatalf("migrate after the holder left: %d %s", code, errs)
	}
}

// TestServeUpgradesOnceReleased: serve goes on when the other process closes
// the database while it waits.
func TestServeUpgradesOnceReleased(t *testing.T) {
	db := v040Env(t)
	occupiedPort(t)
	shortUpgradeWait(t, time.Minute)
	stop := holdDatabase(t, db)
	timer := time.AfterFunc(200*time.Millisecond, stop)
	defer timer.Stop()
	_, errs, code := runCLI(t, "serve")
	if code != 1 || !strings.Contains(errs, "address already in use") || !strings.Contains(errs, "db.upgrade.waiting") {
		t.Fatalf("serve: %d %s", code, errs)
	}
}

// TestNoCheckWithoutUpgrade: a database that is up to date may be in use.
func TestNoCheckWithoutUpgrade(t *testing.T) {
	db := v040Env(t)
	occupiedPort(t)
	shortUpgradeWait(t, time.Minute)
	if _, errs, code := runCLI(t, "migrate"); code != 0 {
		t.Fatalf("migrate: %d %s", code, errs)
	}
	holdDatabase(t, db)
	if _, errs, code := runCLI(t, "migrate"); code != 0 {
		t.Fatalf("migrate beside a holder: %d %s", code, errs)
	}
	if _, errs, code := runCLI(t, "serve"); code != 1 || !strings.Contains(errs, "address already in use") ||
		strings.Contains(errs, "db.upgrade.waiting") {
		t.Fatalf("serve beside a holder: %d %s", code, errs)
	}
}

// TestAdminRefusesForeignFile: a file that is not an Orbit database is not
// told to upgrade.
func TestAdminRefusesForeignFile(t *testing.T) {
	for name, schema := range map[string]string{
		"other tables":           `CREATE TABLE t (a)`,
		"other migrations table": `CREATE TABLE schema_migrations (version TEXT)`,
		"other migrations": `CREATE TABLE schema_migrations (version INTEGER, name TEXT, applied_at INTEGER);
			INSERT INTO schema_migrations VALUES (1, 'init', 0)`,
		"not SQLite": "",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			db := filepath.Join(dir, "orbit.db")
			t.Setenv("ORBIT_DATABASE_PATH", db)
			t.Setenv("ORBIT_ADMIN_PASSWORD", "bootstrap password 1")
			if schema == "" {
				if err := os.WriteFile(db, bytes.Repeat([]byte("text "), 1000), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				c, err := sql.Open("sqlite", "file:"+db)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := c.Exec(schema); err != nil {
					t.Fatal(err)
				}
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
			}
			want := readFile(t, db)
			_, errs, code := runCLI(t, "admin", "bootstrap", "--username", "owner")
			if code != 1 || !strings.Contains(errs, "not an Orbit database") || strings.Contains(errs, "needs an upgrade") {
				t.Fatalf("%d %s", code, errs)
			}
			if !bytes.Equal(readFile(t, db), want) {
				t.Fatal("the file changed")
			}
		})
	}
}
