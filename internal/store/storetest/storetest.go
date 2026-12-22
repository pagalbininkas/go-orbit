// Package storetest helps tests of write transactions: commits that fail as
// busy, and the rows a change leaves in the logs.
package storetest

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	"github.com/aurimasniekis/go-x/sqlitedb"
	"github.com/aurimasniekis/go-x/sqlitedb/sqlitetest"
)

// BusyCommits makes the first commit of every write transaction fail as busy
// while armed, so that each transaction runs twice.
type BusyCommits struct {
	mu      sync.Mutex
	armed   bool
	failed  bool // the running transaction has had its failure
	n       int
	between func()
}

// Options are the database options that inject the failures.
func (b *BusyCommits) Options() []sqlitedb.Option {
	return []sqlitedb.Option{sqlitedb.WithCommitFault(b.commit), sqlitedb.WithBusyRetry(b.retry)}
}

// Arm starts failing commits. between, when set, runs once, after the first
// failed attempt was rolled back and before the next one.
func (b *BusyCommits) Arm(between func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.armed, b.failed, b.n, b.between = true, false, 0, between
}

// Disarm stops failing commits and returns how many failed.
func (b *BusyCommits) Disarm() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.armed, b.between = false, nil
	return b.n
}

func (b *BusyCommits) commit(string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.armed || b.failed {
		b.failed = false
		return nil
	}
	b.failed = true
	b.n++
	return sqlitetest.Busy()
}

func (b *BusyCommits) retry(string, int, error) {
	b.mu.Lock()
	f := b.between
	b.between = nil
	b.mu.Unlock()
	if f != nil {
		f()
	}
}

// Records counts the rows of the audit log, the change feed and the event
// outbox, in this order.
func Records(t testing.TB, db *sql.DB) [3]int64 {
	t.Helper()
	var n [3]int64
	if err := db.QueryRowContext(context.Background(), `SELECT (SELECT count(*) FROM audit_log), (SELECT count(*) FROM changes), (SELECT count(*) FROM event_outbox)`).
		Scan(&n[0], &n[1], &n[2]); err != nil {
		t.Fatal(err)
	}
	return n
}
