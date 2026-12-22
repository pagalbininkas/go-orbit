// Package store owns SQLite access: connection setup, schema migrations,
// transactions and repositories. Each database runs in WAL mode with a single
// writer connection (immediate transactions) and a small read-only pool, as
// go-x sqlitedb opens it.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/aurimasniekis/go-x/sqlitedb"

	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

// busyTimeout is how long a statement waits for another process's lock.
const busyTimeout = 10 * time.Second

// txAttempts is how often DB.Tx runs a transaction that finds the database
// busy. Each attempt can wait busyTimeout, so a request whose transaction meets
// a lock that is never released fails after about 30 s, within the 60 s default
// of http.write_timeout; sqlitedb's default of five would take about 50 s.
const txAttempts = 3

// Tx is one attempt of a write transaction run by DB.Tx.
type Tx = sqlitedb.Tx

// DB wraps separate writer and reader handles for one SQLite file.
type DB struct {
	// W is the writer connection, for single statements only: a transaction
	// begun on it does not take the write lock up front. Use Tx.
	W *sql.DB
	// R is the read-only pool.
	R  *sql.DB
	db *sqlitedb.DB
	// backedUp is set once this Open has written a copy of the database.
	backedUp bool
}

// Options configures Open.
type Options struct {
	Path       string
	Migrations fs.FS
	Readers    int
	Log        *slog.Logger
	// BackupBeforeMigrate writes <path>.pre-<version>.bak before applying
	// pending migrations to an existing database.
	BackupBeforeMigrate bool
	// NoUpgrade refuses, with ErrUpgradeNeeded and without changing it, a
	// database that has pending migrations. A new database is still created.
	NoUpgrade bool
	// SQLite adds options for the database handle (tests inject busy commits).
	SQLite []sqlitedb.Option
}

// Open opens (creating if needed) the database and applies pending migrations.
func Open(ctx context.Context, o Options) (*DB, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Readers <= 0 {
		o.Readers = 4
	}
	if o.NoUpgrade && o.Migrations != nil {
		if err := checkUpgraded(ctx, o.Path, o.Migrations); err != nil {
			return nil, err
		}
	}
	// Page cache and auto-vacuum stay at SQLite's own defaults, which Orbit's
	// databases have always used.
	s, err := sqlitedb.Open(ctx, o.Path, append([]sqlitedb.Option{sqlitedb.WithReaders(o.Readers), sqlitedb.WithBusyTimeout(busyTimeout),
		sqlitedb.WithSynchronous(sqlitedb.SynchronousNormal), sqlitedb.WithCacheKiB(0), sqlitedb.WithAutoVacuum(sqlitedb.AutoVacuumNone),
		sqlitedb.WithMaxAttempts(txAttempts)},
		o.SQLite...)...)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db := &DB{W: s.Write(), R: s.Read(), db: s}
	if o.Migrations != nil {
		if err := db.migrate(ctx, o.Migrations, o.BackupBeforeMigrate, o.Log); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

// Close waits for running transactions and closes both handles.
func (db *DB) Close() error { return db.db.Close() }

// Path returns the absolute path of the database file.
func (db *DB) Path() string { return db.db.Path() }

// SQLite returns the handle for go-x modules that keep their own tables.
func (db *DB) SQLite() *sqlitedb.DB { return db.db }

// Ping checks the writer and reader connections.
func (db *DB) Ping(ctx context.Context) error {
	if err := db.W.PingContext(ctx); err != nil {
		return err
	}
	return db.R.PingContext(ctx)
}

// VerifyPragmas checks that every connection has the settings Open asked for.
func (db *DB) VerifyPragmas(ctx context.Context) error { return db.db.VerifyPragmas(ctx) }

// Tx runs fn in an immediate write transaction. The single writer connection
// serializes all write transactions.
//
// When SQLite reports the database busy, also at commit, the transaction is
// rolled back and fn runs again: it must reset what it hands to its caller,
// and side effects other than the transaction's own writes belong in
// tx.AfterCommit.
func (db *DB) Tx(ctx context.Context, fn func(tx *Tx) error) error {
	return db.db.Tx(ctx, "", fn)
}

// CreatePrivate creates an empty 0600 file that must not exist yet. SQLite
// writes VACUUM INTO targets and database files with the mode of an existing
// file, so creating it first keeps the data private regardless of umask.
func CreatePrivate(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // data directory path
	if err != nil {
		return err
	}
	return f.Close()
}

// Placeholders returns "?, ?, ?" for n parameters.
func Placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
