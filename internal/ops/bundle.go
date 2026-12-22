package ops

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/blob"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// A full backup is the database snapshot <file> with its manifest
// <file>.json, plus:
//   - <file>.secret-key: the generated secrets key (orbit.secret-key) that
//     seals webhook secrets, calendar credentials and the VAPID key. It is
//     left out when the key comes from configuration (secrets.key or
//     secrets.key_file); the manifest then says "external" and the operator
//     backs that key up where it lives.
//   - <file>.blobs/: the attachment files the snapshot references, in the
//     blob store's layout. Files deleted between the snapshot and the copy
//     are listed as missing in the manifest.

// Secret key states in the manifest.
const (
	KeyIncluded = "included"
	KeyExternal = "external"
	KeyAbsent   = "absent"
)

// BlobManifest describes the copied attachment files.
type BlobManifest struct {
	Count   int      `json:"count"`
	Bytes   int64    `json:"bytes"`
	Missing []string `json:"missing,omitempty" doc:"Blob keys the snapshot references that were already gone."`
}

// BackupOptions configure a full backup.
type BackupOptions struct {
	ServerVersion string
	// BlobDir is storage.path; "" backs up the database only.
	BlobDir string
	// SecretKeyFile is the generated key file beside the database.
	SecretKeyFile string
	// ExternalKey is true when secrets.key or secrets.key_file is set: the
	// key is not in the data directory and is not copied.
	ExternalKey bool
}

// SecretKeyPath and BlobsPath name a backup's companions.
func SecretKeyPath(backup string) string { return backup + ".secret-key" }

// BlobsPath is the directory holding a backup's attachment files.
func BlobsPath(backup string) string { return backup + ".blobs" }

// BackupAll writes the database snapshot, the secret key and the referenced
// attachment files. dst and its companions must not exist.
func BackupAll(ctx context.Context, src, dst string, o BackupOptions) (*Manifest, error) {
	for _, p := range []string{SecretKeyPath(dst), BlobsPath(dst)} {
		if _, err := os.Lstat(p); err == nil {
			return nil, fmt.Errorf("backup target %s already exists", p)
		}
	}
	m, err := Backup(ctx, src, dst, o.ServerVersion)
	if err != nil {
		return nil, err
	}
	m.SecretKey = KeyAbsent
	switch {
	case o.ExternalKey:
		m.SecretKey = KeyExternal
	case o.SecretKeyFile != "":
		if _, err := os.Stat(o.SecretKeyFile); err == nil {
			if err := copyFile(o.SecretKeyFile, SecretKeyPath(dst)); err != nil {
				return nil, fmt.Errorf("copy secret key: %w", err)
			}
			m.SecretKey = KeyIncluded
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if o.BlobDir != "" {
		bm, err := copyBlobs(ctx, dst, blob.Local{Dir: o.BlobDir}, blob.Local{Dir: BlobsPath(dst)})
		if err != nil {
			return nil, fmt.Errorf("copy attachments: %w", err)
		}
		m.Blobs = bm
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(dst+".json", b, 0o600); err != nil {
		return nil, err
	}
	return m, nil
}

// copyBlobs copies every blob the snapshot at db references.
func copyBlobs(ctx context.Context, db string, from, to blob.Local) (*BlobManifest, error) {
	snap, err := openRO(db)
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	keys, err := blobKeys(ctx, snap)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(to.Dir, 0o700); err != nil {
		return nil, err
	}
	bm := &BlobManifest{}
	for _, k := range keys {
		r, err := from.Open(ctx, k)
		if errors.Is(err, blob.ErrNotFound) {
			bm.Missing = append(bm.Missing, k)
			continue
		}
		if err != nil {
			return nil, err
		}
		n, _, err := to.Put(ctx, k, r)
		_ = r.Close()
		if err != nil {
			return nil, err
		}
		bm.Count++
		bm.Bytes += n
	}
	return bm, nil
}

func blobKeys(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT storage_key FROM attachments UNION SELECT thumb_key FROM attachments WHERE thumb_key IS NOT NULL
		ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		if blob.ValidKey(k) {
			out = append(out, k)
		}
	}
	return out, rows.Err()
}

// RestoreOptions configure a full restore.
type RestoreOptions struct {
	// BlobDir is storage.path; the backup's attachment files replace it.
	BlobDir string
	// SecretKeyFile is where the generated key lives (beside the database).
	SecretKeyFile string
	// ExternalKey is true when secrets.key or secrets.key_file is set.
	ExternalKey bool
}

// RestoreResult says what a restore replaced. Moved paths keep the previous
// files (nothing is deleted).
type RestoreResult struct {
	MovedDatabase string
	MovedBlobs    string
	MovedKey      string
	KeyRestored   bool
	BlobsRestored bool
	// Notes are instructions for the operator.
	Notes []string
}

// RestoreAll installs the database, the secret key and the attachment files
// of a backup. It refuses while a server is running and holds the database's
// lock until everything is installed. A backup without companions (an
// older or database-only backup) restores the database only.
func RestoreAll(ctx context.Context, src, dst string, o RestoreOptions) (*RestoreResult, error) {
	var m Manifest
	if b, err := os.ReadFile(src + ".json"); err == nil { //nolint:gosec // operator-supplied path
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("manifest: %w", err)
		}
	}
	keyFile := SecretKeyPath(src)
	_, keyErr := os.Stat(keyFile)
	if m.SecretKey == KeyIncluded && keyErr != nil {
		return nil, fmt.Errorf("the manifest lists a secret key, but %s is missing; without it sealed secrets cannot be read", keyFile)
	}
	blobsDir := BlobsPath(src)
	_, blobsErr := os.Stat(blobsDir)
	if m.Blobs != nil && blobsErr != nil {
		return nil, fmt.Errorf("the manifest lists attachment files, but %s is missing", blobsDir)
	}
	release, err := store.Lock(dst)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()
	res := &RestoreResult{}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	moved, err := restoreDatabase(ctx, src, dst)
	res.MovedDatabase = moved
	if err != nil {
		return res, err
	}
	if keyErr == nil {
		switch {
		case o.ExternalKey:
			res.Notes = append(res.Notes, fmt.Sprintf("this backup carries a generated secret key (%s), but secrets.key or secrets.key_file is "+
				"set: point that setting at the backup's key, or unset it to use the key restored beside the database", keyFile))
			fallthrough
		default:
			same, err := sameFile(keyFile, o.SecretKeyFile)
			if err != nil {
				return res, err
			}
			if !same {
				if _, err := os.Stat(o.SecretKeyFile); err == nil {
					old := o.SecretKeyFile + ".replaced-" + stamp
					if err := os.Rename(o.SecretKeyFile, old); err != nil {
						return res, fmt.Errorf("move current secret key aside: %w", err)
					}
					res.MovedKey = old
				}
				if err := copyFile(keyFile, o.SecretKeyFile); err != nil {
					return res, fmt.Errorf("install secret key: %w", err)
				}
			}
			res.KeyRestored = true
		}
	} else if m.SecretKey == KeyExternal {
		res.Notes = append(res.Notes, "the backed-up server took its secret key from secrets.key or secrets.key_file; configure the same key, "+
			"or Orbit does not start: stored secrets cannot be read without it")
	}
	if blobsErr == nil && o.BlobDir != "" {
		if _, err := os.Stat(o.BlobDir); err == nil {
			old := o.BlobDir + ".replaced-" + stamp
			if err := os.Rename(o.BlobDir, old); err != nil {
				return res, fmt.Errorf("move current attachment files aside: %w", err)
			}
			res.MovedBlobs = old
		}
		if err := installBlobs(blobsDir, o.BlobDir); err != nil {
			return res, fmt.Errorf("install attachment files: %w", err)
		}
		res.BlobsRestored = true
		if m.Blobs != nil && len(m.Blobs.Missing) > 0 {
			res.Notes = append(res.Notes, fmt.Sprintf("%d attachment files were already missing when the backup was made", len(m.Blobs.Missing)))
		}
	}
	return res, nil
}

func sameFile(a, b string) (bool, error) {
	x, err := os.ReadFile(a) //nolint:gosec // operator-supplied path
	if err != nil {
		return false, err
	}
	y, err := os.ReadFile(b) //nolint:gosec // data path
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(x, y) == 1, nil
}

// installBlobs is copyTree; a test replaces it to look at the restore while
// the attachment files are copied.
var installBlobs = copyTree

// copyTree copies the regular files of the two-level blob layout from src
// into a new directory dst (0700 directories, 0600 files).
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o700)
		case d.Type().IsRegular():
			return copyFile(p, target)
		}
		return nil // symlinks and others are not part of a backup
	})
}
