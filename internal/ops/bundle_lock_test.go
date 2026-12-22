//go:build unix

package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
)

// TestRestoreAllHoldsLockWhileCopyingBlobs: a server must not start on a
// restored database whose attachment files are still being installed.
func TestRestoreAllHoldsLockWhileCopyingBlobs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "orbit.db")
	db, err := store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	blobs := filepath.Join(dir, "blobs")
	if err := os.MkdirAll(blobs, 0o700); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(dir, "b.db")
	if _, err := BackupAll(ctx, path, bak, BackupOptions{BlobDir: blobs}); err != nil {
		t.Fatal(err)
	}

	copied := false
	installBlobs = func(from, to string) error {
		copied = true
		release, err := store.Lock(path)
		if !errors.Is(err, store.ErrLocked) {
			t.Errorf("lock during the attachment copy: %v, want ErrLocked", err)
		}
		if err == nil {
			_ = release()
		}
		return copyTree(from, to)
	}
	t.Cleanup(func() { installBlobs = copyTree })
	if _, err := RestoreAll(ctx, bak, path, RestoreOptions{BlobDir: blobs}); err != nil {
		t.Fatal(err)
	}
	if !copied {
		t.Fatal("the attachment files were not copied")
	}
}
