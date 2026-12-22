package changes

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
)

// TestPruneAfterClockJump: one change written with a clock ahead must not keep
// every change after it. Prune removes what is older than the cutoff and
// keeps the rest, and the newest change always stays.
func TestPruneAfterClockJump(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	newest := func(t *testing.T, db *store.DB, ids []string) {
		t.Helper()
		got := list(t, db, `SELECT id FROM changes ORDER BY seq`)
		if !slices.Equal(got, ids) {
			t.Fatalf("left %v, want %v", got, ids)
		}
	}
	record := func(t *testing.T, db *store.DB, at time.Time, id string) {
		t.Helper()
		if err := db.Tx(t.Context(), func(tx *store.Tx) error {
			return Record(t.Context(), tx, at, Change{Kind: KindItem, ID: id, Action: Updated, Household: true})
		}); err != nil {
			t.Fatal(err)
		}
	}
	open := func(t *testing.T) *store.DB {
		t.Helper()
		db, err := store.Open(t.Context(), store.Options{Path: filepath.Join(t.TempDir(), "orbit.db"), Migrations: migrations.Main()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}

	t.Run("a future change does not keep the rest", func(t *testing.T) {
		db := open(t)
		record(t, db, now.AddDate(1, 0, 0), "future")
		var recent []string
		for i := range 50 {
			record(t, db, cutoff.Add(-time.Duration(50-i)*time.Hour), fmt.Sprint("old", i))
		}
		for i := range 10 {
			id := fmt.Sprint("new", i)
			record(t, db, now.Add(time.Duration(i)*time.Minute), id)
			recent = append(recent, id)
		}
		if err := Prune(t.Context(), db.W, cutoff); err != nil {
			t.Fatal(err)
		}
		newest(t, db, recent)
	})
	t.Run("the newest change stays when all are older", func(t *testing.T) {
		db := open(t)
		for i := range 5 {
			record(t, db, cutoff.Add(-time.Duration(5-i)*time.Hour), fmt.Sprint("old", i))
		}
		if err := Prune(t.Context(), db.W, cutoff); err != nil {
			t.Fatal(err)
		}
		newest(t, db, []string{"old4"})
	})
	t.Run("nothing older than the cutoff", func(t *testing.T) {
		db := open(t)
		record(t, db, now, "a")
		record(t, db, now.Add(time.Minute), "b")
		if err := Prune(t.Context(), db.W, cutoff); err != nil {
			t.Fatal(err)
		}
		newest(t, db, []string{"a", "b"})
	})
	t.Run("an empty feed", func(t *testing.T) {
		db := open(t)
		if err := Prune(t.Context(), db.W, cutoff); err != nil {
			t.Fatal(err)
		}
		newest(t, db, nil)
	})
}

func list(t *testing.T, db *store.DB, q string) []string {
	t.Helper()
	out, err := store.Query(t.Context(), db.R, func(sc store.Scanner) (string, error) {
		var s string
		return s, sc.Scan(&s)
	}, q)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
