package ops

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
)

// holdEnv makes the test binary hold the database at its value open, as a
// server that does not take the lock of store.Lock does, until stdin closes. A
// separate process is needed: the lock query does not see the caller's own
// locks.
const holdEnv = "ORBIT_TEST_HOLD_DB"

func TestMain(m *testing.M) {
	if path := os.Getenv(holdEnv); path != "" {
		if err := hold(path); err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func hold(path string) error {
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
	if err != nil {
		return err
	}
	defer db.Close()
	// HOLD_WAL keeps a row in the -wal; otherwise the -wal is left empty.
	if _, err := db.W.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return err
	}
	if os.Getenv("ORBIT_TEST_HOLD_WAL") != "" {
		if _, err := db.W.ExecContext(ctx, `INSERT INTO settings(key,value,updated_at) VALUES ('held','x',0)`); err != nil {
			return err
		}
	}
	var n int
	if err := db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings`).Scan(&n); err != nil {
		return err
	}
	if _, err := os.Stdout.WriteString("ready\n"); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, os.Stdin)
	return err
}

// holdDatabase starts a process that has the database at path open and idle.
func holdDatabase(t *testing.T, path string, wal bool) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	cmd := exec.CommandContext(ctx, exe)
	cmd.Env = append(os.Environ(), holdEnv+"="+path)
	if wal {
		cmd.Env = append(cmd.Env, "ORBIT_TEST_HOLD_WAL=1")
	}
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
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Wait()
		cancel()
	})
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("holder: %q %v", line, err)
	}
}

// testBackup writes a backup of an empty database.
func testBackup(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "orbit.db")
	db, err := store.Open(ctx, store.Options{Path: src, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	bak := filepath.Join(t.TempDir(), "b.db")
	if _, err := Backup(ctx, src, bak, "test"); err != nil {
		t.Fatal(err)
	}
	return bak
}

// walDatabase returns the main file and -wal of a database whose row "recent"
// is only in the -wal, as a killed server leaves it.
func walDatabase(t *testing.T) (main, wal []byte) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "orbit.db")
	db, err := store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{`PRAGMA wal_checkpoint(TRUNCATE)`, `INSERT INTO settings(key,value,updated_at) VALUES ('recent','x',0)`} {
		if _, err := db.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	main, wal = readFile(t, path), readFile(t, path+"-wal")
	if len(wal) == 0 {
		t.Fatal("the -wal is empty")
	}
	return main, wal
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// snapshot reads the database's files that exist.
func snapshot(t *testing.T, path string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, suf := range databaseFiles {
		b, err := os.ReadFile(path + suf)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out[suf] = string(b)
	}
	return out
}

func assertNoCopies(t *testing.T, path string) {
	t.Helper()
	if left, err := filepath.Glob(path + ".replaced-*"); err != nil || len(left) != 0 {
		t.Fatalf("a refused restore left %v %v", left, err)
	}
}

// liveDatabases damage the main file of a database a process has open.
var liveDatabases = map[string]struct {
	wal    bool
	damage func(t *testing.T, path string)
}{
	"sound":          {false, func(*testing.T, string) {}},
	"damaged header": {false, damageHeader},
	"all garbage": {false, func(t *testing.T, path string) {
		writeFile(t, path, bytes.Repeat([]byte("garbage "), 1024))
	}},
	"emptied, with a -wal": {true, func(t *testing.T, path string) { writeFile(t, path, nil) }},
}

func damageHeader(t *testing.T, path string) {
	t.Helper()
	b := readFile(t, path)
	copy(b, bytes.Repeat([]byte{0xa5}, 100))
	writeFile(t, path, b)
}

// TestRestoreKeepsWalWithoutDatabase: the -wal of a killed server is kept as it
// was when the main file is missing or empty, and it is not applied to the
// restored database.
func TestRestoreKeepsWalWithoutDatabase(t *testing.T) {
	ctx := context.Background()
	bak := testBackup(t)
	_, wal := walDatabase(t)
	for name, main := range map[string][]byte{"missing": nil, "empty": {}} {
		for impl, restore := range map[string]func(path string) (string, error){
			"restore": func(path string) (string, error) { return Restore(ctx, bak, path) },
			"copy first": func(path string) (string, error) { // Windows
				return copyAside(ctx, path, path+".replaced-test")
			},
		} {
			t.Run(name+"/"+impl, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "orbit.db")
				if main != nil {
					writeFile(t, path, main)
				}
				writeFile(t, path+"-wal", wal)
				moved, err := restore(path)
				if err != nil {
					t.Fatal(err)
				}
				if kept, err := os.ReadFile(moved + "-wal"); err != nil || !bytes.Equal(kept, wal) {
					t.Fatalf("-wal not kept as it was: %q %v", moved, err)
				}
				if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the old -wal is still in place: %v", err)
				}
				if impl == "restore" {
					if _, err := Verify(ctx, path); err != nil {
						t.Fatalf("restored database: %v", err)
					}
				}
			})
		}
	}
}

// TestRestoreKeepsEarlierCopies: a restore does not replace a file an earlier
// one kept, also one with the same timestamp.
func TestRestoreKeepsEarlierCopies(t *testing.T) {
	ctx := context.Background()
	bak := testBackup(t)
	path := filepath.Join(t.TempDir(), "orbit.db")
	writeFile(t, path, []byte("current"))
	var earlier []string
	for i := range 60 {
		name := path + ".replaced-" + time.Now().UTC().Add(time.Duration(i)*time.Second).Format("20060102T150405Z")
		writeFile(t, name, []byte("earlier"))
		earlier = append(earlier, name)
	}
	if moved, err := Restore(ctx, bak, path); err == nil || moved != "" {
		t.Fatalf("restore onto an earlier copy: %q %v", moved, err)
	}
	for _, name := range earlier {
		if string(readFile(t, name)) != "earlier" {
			t.Fatalf("%s was replaced", name)
		}
	}
	if string(readFile(t, path)) != "current" {
		t.Fatal("a refused restore changed the database")
	}
}

// TestCopyAside: the Windows way keeps the files as they were before SQLite
// opened them.
func TestCopyAside(t *testing.T) {
	ctx := context.Background()
	main, wal := walDatabase(t)
	damaged := bytes.Clone(main)
	copy(damaged, bytes.Repeat([]byte{0xa5}, 100))
	for name, m := range map[string][]byte{"sound": main, "damaged header": damaged, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "orbit.db")
			writeFile(t, path, m)
			writeFile(t, path+"-wal", wal)
			old := path + ".replaced-test"
			if moved, err := copyAside(ctx, path, old); err != nil || moved != old {
				t.Fatalf("%q %v", moved, err)
			}
			if got := snapshot(t, old); got[""] != string(m) || got["-wal"] != string(wal) {
				t.Fatal("the files were not kept as they were")
			}
			if got := snapshot(t, path); len(got) != 0 {
				t.Fatalf("%d old files are still in place", len(got))
			}
		})
	}
	// A refusal removes the copies, and puts back a -wal that opening the
	// database deleted.
	for name, live := range liveDatabases {
		if name == "damaged header" || name == "all garbage" {
			continue // SQLite cannot tell; see backup.md
		}
		t.Run("refused/"+name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "orbit.db")
			holdDatabase(t, path, live.wal)
			live.damage(t, path)
			before := snapshot(t, path)
			moved, err := copyAside(ctx, path, path+".replaced-test")
			if err == nil || moved != "" || !strings.Contains(err.Error(), "in use") {
				t.Fatalf("copyAside of an open database: %q %v", moved, err)
			}
			after := snapshot(t, path)
			if after[""] != before[""] || after["-wal"] != before["-wal"] {
				t.Fatal("a refused restore changed the database")
			}
			assertNoCopies(t, path)
		})
	}
}
