//go:build unix

package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/store"
)

// TestRestoreRefusesWhileServeRuns runs serve as a real process: an idle server
// holds no SQLite write lock, yet restore, migrate and a second serve must
// refuse until it has stopped.
func TestRestoreRefusesWhileServeRuns(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	db := filepath.Join(dir, "orbit.db")
	t.Setenv("ORBIT_DATABASE_PATH", db)
	t.Setenv("ORBIT_STORAGE_PATH", filepath.Join(dir, "blobs"))
	t.Setenv("ORBIT_HTTP_LISTEN", "127.0.0.1:0")
	t.Setenv("ORBIT_HTTP_MANAGEMENT_LISTEN", "")
	bak := filepath.Join(dir, "backup.db")
	if _, errs, code := runCLI(t, "migrate"); code != 0 {
		t.Fatalf("migrate: %d %s", code, errs)
	}
	if _, errs, code := runCLI(t, "backup", bak); code != 0 {
		t.Fatalf("backup: %d %s", code, errs)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	server := exec.Command(exe, "serve") //nolint:gosec,noctx // this test binary
	server.Env = append(os.Environ(), runMainEnv+"=1")
	logs, err := server.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = server.Process.Kill()
			_ = server.Wait()
		}
	}()
	watchdog := time.AfterFunc(time.Minute, func() { _ = server.Process.Kill() })
	defer watchdog.Stop()
	lines := bufio.NewScanner(logs)
	started := false
	for !started && lines.Scan() {
		started = strings.Contains(lines.Text(), "orbit.start")
	}
	if !started {
		t.Fatal("serve did not start")
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for lines.Scan() {
		}
	}()

	for _, args := range [][]string{{"restore", bak}, {"migrate"}, {"serve"}} {
		if _, errs, code := runCLI(t, args...); code != 1 || !strings.Contains(errs, "is in use") || !strings.Contains(errs, "orbit.db.lock") {
			t.Fatalf("%v beside a running server: %d %s", args, code, errs)
		}
	}
	if moved, _ := filepath.Glob(db + ".replaced-*"); len(moved) != 0 {
		t.Fatalf("refused restore moved files: %v", moved)
	}

	if err := server.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	<-drained
	stopped = true
	if err := server.Wait(); err != nil {
		t.Fatalf("serve exit: %v", err)
	}
	if out, errs, code := runCLI(t, "restore", bak); code != 0 || !strings.Contains(out, "restored "+db) {
		t.Fatalf("restore after stop: %d %s %s", code, out, errs)
	}
}

// TestDemoTakesLock: demo is a server too, so it holds the database's lock.
func TestDemoTakesLock(t *testing.T) {
	dir := t.TempDir()
	release, err := store.Lock(filepath.Join(dir, "orbit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()
	_, errs, code := runCLI(t, "demo", "--data-dir", dir, "--listen", "127.0.0.1:0")
	if code != 1 || !strings.Contains(errs, "orbit.db.lock") {
		t.Fatalf("demo on a locked database: %d %s", code, errs)
	}
}
