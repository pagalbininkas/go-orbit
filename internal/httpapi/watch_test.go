package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
)

// TestWatchEndsBeforeAChangeItCannotCheck: when a permission check fails, the
// stream ends without that change or a newer one, so that the client asks for
// both again.
func TestWatchEndsBeforeAChangeItCannotCheck(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, store.Options{Path: t.TempDir() + "/orbit.db", Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Tx(ctx, func(tx *store.Tx) error {
		for _, k := range []string{changes.KindLabelKey, changes.KindWebhookDelivery, changes.KindLabelKey} {
			if err := changes.Record(ctx, tx, time.UnixMilli(1), changes.Change{Kind: k, ID: "x", Action: changes.Updated}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	failing := true
	w := &Watch{DB: db, Hub: changes.NewHub(), SessionCan: func(_ context.Context, _ string, perm auth.Permission) (bool, error) {
		if perm == auth.PermAutomate && failing {
			return false, errors.New("database is locked")
		}
		return true, nil
	}}
	p := &auth.Principal{Kind: auth.KindUser, UserID: "usr_a", SessionID: "ses_a", Perms: map[auth.Permission]bool{auth.PermItemsRead: true}}
	get := func(target string, d time.Duration) string {
		ctx, cancel := context.WithTimeout(auth.WithPrincipal(ctx, p), d)
		defer cancel()
		rec := httptest.NewRecorder()
		w.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil))
		if d > time.Second && ctx.Err() != nil {
			t.Fatal("the stream did not end")
		}
		return rec.Body.String()
	}
	if body := get("/watch?after=0", 10*time.Second); !strings.Contains(body, "id: 1\n") || strings.Contains(body, "id: 2\n") || strings.Contains(body, "id: 3\n") {
		t.Fatalf("stream with a failing check:\n%s", body)
	}
	failing = false
	if body := get("/watch?after=1", 300*time.Millisecond); !strings.Contains(body, "id: 2\n") || !strings.Contains(body, "id: 3\n") {
		t.Fatalf("resumed stream:\n%s", body)
	}
}
