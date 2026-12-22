// Package v040 provides a database written by Orbit 0.4.0, whose migrations
// table has the format from before sqlmigrate.
package v040

import (
	"bytes"
	"compress/gzip"
	_ "embed" // the fixture
	"io"
	"os"
	"testing"
)

// data is a backup of an `orbit demo` database, made by Orbit 0.4.0, with
// its password hashes and sealed secrets removed.
//
//go:embed orbit-0.4.0.db.gz
var data []byte

// Version is the newest migration of Orbit 0.4.0.
const Version int64 = 20261218050000000

// Write writes the database to path.
func Write(t testing.TB, path string) {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}
