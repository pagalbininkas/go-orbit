//go:build unix

package ops

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRestoreAllReportsOnlyWhatMoved: a rename that fails is not reported as
// done.
func TestRestoreAllReportsOnlyWhatMoved(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	ctx := context.Background()
	for _, what := range []string{"attachments", "key"} {
		t.Run(what, func(t *testing.T) {
			_, dbPath, blobs, key := dataDir(t)
			bak := filepath.Join(t.TempDir(), "b.db")
			if _, err := BackupAll(ctx, dbPath, bak, BackupOptions{BlobDir: blobs, SecretKeyFile: key}); err != nil {
				t.Fatal(err)
			}
			// The target is in a directory that does not allow a rename.
			locked := filepath.Join(t.TempDir(), "locked")
			o := RestoreOptions{BlobDir: blobs, SecretKeyFile: key}
			target := filepath.Join(locked, what)
			if err := os.MkdirAll(locked, 0o700); err != nil {
				t.Fatal(err)
			}
			if what == "key" {
				o.SecretKeyFile = target
				writeFile(t, target, []byte("another key"))
			} else {
				o.BlobDir = target
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(locked, 0o500); err != nil { //nolint:gosec // a directory
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // a directory
			res, err := RestoreAll(ctx, bak, dbPath, o)
			if err == nil {
				t.Fatal("restore must fail")
			}
			if res.MovedBlobs != "" || res.MovedKey != "" {
				t.Fatalf("reported as moved: %+v", res)
			}
		})
	}
}
