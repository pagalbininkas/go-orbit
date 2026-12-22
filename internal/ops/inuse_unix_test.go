//go:build unix

package ops

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRestoreRefusesLiveDatabase: a server that takes no lock of store.Lock
// (an older one) and is idle stops a restore, whatever state its file is in,
// and nothing changes.
func TestRestoreRefusesLiveDatabase(t *testing.T) {
	ctx := context.Background()
	bak := testBackup(t)
	for name, live := range liveDatabases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "orbit.db")
			holdDatabase(t, path, live.wal)
			live.damage(t, path)
			before := snapshot(t, path)
			if len(before) != 3 {
				t.Fatalf("%d database files, want 3", len(before))
			}
			moved, err := Restore(ctx, bak, path)
			if err == nil || moved != "" || !strings.Contains(err.Error(), "in use") {
				t.Fatalf("restore over an open database: moved %q, err %v", moved, err)
			}
			if !maps.Equal(before, snapshot(t, path)) {
				t.Fatal("a refused restore changed the database")
			}
			assertNoCopies(t, path)
		})
	}
}

// TestRestoreReportsPartialMove: when a later file cannot be moved, the files
// already moved are named.
func TestRestoreReportsPartialMove(t *testing.T) {
	ctx := context.Background()
	bak := testBackup(t)
	path := filepath.Join(t.TempDir(), "orbit.db")
	writeFile(t, path, []byte("main"))
	writeFile(t, path+"-wal", []byte("wal"))
	rename = func(from, to string) error {
		if from == path+"-wal" {
			return errors.New("injected failure")
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { rename = os.Rename })
	moved, err := Restore(ctx, bak, path)
	if err == nil || moved == "" || !strings.Contains(err.Error(), "already moved: "+path+" to "+moved) {
		t.Fatalf("partial move: %q %v", moved, err)
	}
}
