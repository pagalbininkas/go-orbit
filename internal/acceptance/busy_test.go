package acceptance_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/store/storetest"
)

// newBusy returns busy commits and the option that installs them.
func newBusy() (*storetest.BusyCommits, apptest.Option) {
	busy := &storetest.BusyCommits{}
	return busy, apptest.WithOptions(func(o *app.Options) { o.SQLite = busy.Options() })
}

// recorded returns how many audit, change and outbox rows f adds.
func recorded(t *testing.T, e *apptest.Env, f func()) [3]int64 {
	t.Helper()
	before := storetest.Records(t, e.App.DB.R)
	f()
	after := storetest.Records(t, e.App.DB.R)
	return [3]int64{after[0] - before[0], after[1] - before[1], after[2] - before[2]}
}

// TestWritesSurviveABusyCommit makes the same writes twice, the second time
// with the first commit of every transaction refused as busy: the answers
// and the audit, change and outbox rows are the same.
func TestWritesSurviveABusyCommit(t *testing.T) {
	busy, opt := newBusy()
	e := pulseEnv(t, &recordingSink{}, opt)
	type object struct {
		ID       string `json:"id"`
		Revision int64  `json:"revision"`
	}
	// Each case prepares an object and returns the write under test.
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, tag string) func()
	}{
		{"create item", func(_ *testing.T, tag string) func() {
			return func() {
				createItem(t, e.Admin, map[string]any{"title": "Busy " + tag, "tags": []string{"busy"}, "reminders": []map[string]any{{"at": "2027-01-05T09:00:00Z"}}})
			}
		}},
		{"update item", func(t *testing.T, tag string) func() {
			it := createItem(t, e.Admin, map[string]any{"title": "Before " + tag})
			return func() {
				var got item
				e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "After " + tag}, 200, &got, "If-Match", `"r1"`)
				if got.Title != "After "+tag || got.Revision != 2 {
					t.Errorf("updated item %+v", got)
				}
			}
		}},
		{"trash item", func(t *testing.T, tag string) func() {
			it := createItem(t, e.Admin, map[string]any{"title": "Trash " + tag})
			return func() { e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil) }
		}},
		{"create view", func(t *testing.T, tag string) func() {
			return func() {
				var v object
				e.Admin.MustDo(http.MethodPost, "/views", map[string]any{"name": "Busy " + tag}, 201, &v)
			}
		}},
		{"create persona", func(t *testing.T, tag string) func() {
			return func() {
				createPersona(t, e.Admin, map[string]any{"handle": "bot-" + tag, "url": "https://bot.example.com/hook"})
			}
		}},
		{"queue webhook", func(t *testing.T, tag string) func() {
			createPersona(t, e.Admin, map[string]any{"handle": "queue-" + tag, "url": "https://bot.example.com/hook"})
			return func() {
				it := createItem(t, e.Admin, map[string]any{"title": "Ping", "mentions": []string{"queue-" + tag}})
				var n int
				if err := e.App.DB.R.QueryRow(`SELECT count(*) FROM webhook_deliveries WHERE item_id = ?`, it.ID).Scan(&n); err != nil || n != 1 {
					t.Errorf("%d deliveries queued, %v", n, err)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plain := recorded(t, e, tc.run(t, "plain"))
			write := tc.run(t, "busy")
			busy.Arm(nil)
			rows := recorded(t, e, write)
			if n := busy.Disarm(); n == 0 {
				t.Fatal("no commit was refused")
			}
			if rows != plain || rows[0] == 0 || rows[1] == 0 {
				t.Fatalf("audit, change and outbox rows %v, without a busy commit %v", rows, plain)
			}
		})
	}
}

// TestIdempotentReplaySeenOnlyBeforeABusyCommit: a key that is gone when the
// transaction runs again makes a new item, not one marked as replayed.
func TestIdempotentReplaySeenOnlyBeforeABusyCommit(t *testing.T) {
	busy, opt := newBusy()
	e := start(t, opt)
	body := map[string]any{"title": "Buy oat milk"}
	var first, again item
	e.Admin.MustDo(http.MethodPost, "/items", body, 201, &first, "Idempotency-Key", "k")
	busy.Arm(func() {
		if _, err := e.App.DB.W.Exec(`DELETE FROM idempotency_keys`); err != nil {
			t.Error(err)
		}
	})
	r := e.Admin.MustDo(http.MethodPost, "/items", body, 201, &again, "Idempotency-Key", "k")
	if n := busy.Disarm(); n != 1 || r.Header.Get("Idempotent-Replayed") != "" || again.ID == first.ID {
		t.Fatalf("%d busy commits, header %v", n, r.Header)
	}
}

// TestWebhookFinishSurvivesABusyCommit: the outcome of a delivery attempt is
// decided by the transaction that commits, also when the item was trashed or
// restored between its two runs, and is recorded once.
func TestWebhookFinishSurvivesABusyCommit(t *testing.T) {
	for _, tc := range []struct {
		name            string
		before, between string // the item's trashed_at
		status, err     string
	}{
		{"trashed", "1", "1", "dead", "trash"},
		{"restored between the runs", "1", "NULL", "pending", "HTTP 500"},
		{"trashed between the runs", "NULL", "1", "dead", "trash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			busy, opt := newBusy()
			e, logs := webhookEnv(t, opt)
			rcv := newReceiver(t)
			rcv.status.Store(500)
			createPersona(t, e.Admin, map[string]any{"handle": "flaky", "url": rcv.URL})
			it := createItem(t, e.Admin, map[string]any{"title": "Ping", "mentions": []string{"flaky"}})
			id := deliveries(t, e.Admin, nil)[0].ID
			trash := func(at string) {
				if _, err := e.App.DB.W.Exec(`UPDATE items SET trashed_at = `+at+` WHERE id = ?`, it.ID); err != nil {
					t.Error(err)
				}
			}
			// The attempt is in flight when the item changes: arm there.
			rcv.during = func() {
				trash(tc.before)
				busy.Arm(func() { trash(tc.between) })
			}
			rows := recorded(t, e, func() { deliver(t, e) })
			if n := busy.Disarm(); n == 0 {
				t.Fatal("no commit was refused")
			}
			var status, msg string
			var attempts int
			if err := e.App.DB.R.QueryRow(`SELECT status, error, attempts FROM webhook_deliveries WHERE id = ?`, id).Scan(&status, &msg, &attempts); err != nil {
				t.Fatal(err)
			}
			if status != tc.status || !strings.Contains(msg, tc.err) || attempts != 1 {
				t.Errorf("%s after %d attempts: %q", status, attempts, msg)
			}
			dead := 0
			if tc.status == "dead" {
				dead = 1
			}
			if n := strings.Count(logs.String(), "webhooks.delivery_dead"); n != dead {
				t.Errorf("logged as dead %d times", n)
			}
			if rows[1] != 2 { // sending, then the outcome
				t.Errorf("%d change rows", rows[1])
			}
		})
	}
}

// TestCalendarFinishSurvivesABusyCommit: a failed calendar write is logged
// and recorded once.
func TestCalendarFinishSurvivesABusyCommit(t *testing.T) {
	busy, opt := newBusy()
	e, logs := calendarEnv(t, nil, opt)
	dav := newFakeCalDAV(t)
	createDAVAccount(t, e.Admin, dav)
	run := func(armed bool) (rows [3]int64) {
		it := createItem(t, e.Admin, map[string]any{"title": "Dinner", "start_at": "2026-11-20T17:00:00Z"})
		e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/calendar", map[string]any{}, 200, nil)
		dav.failNext(http.MethodPut, http.StatusBadRequest)
		if armed {
			busy.Arm(nil)
		}
		rows = recorded(t, e, func() { syncCalendar(t, e) })
		if n := busy.Disarm(); armed != (n > 0) {
			t.Fatalf("%d busy commits", n)
		}
		if got := getCalItem(t, e.Admin, it.ID); got.Calendar == nil || got.Calendar.State != "error" {
			t.Fatalf("calendar %+v", got.Calendar)
		}
		return rows
	}
	plain := run(false)
	if rows := run(true); rows != plain || !slices.Contains(rows[:], 1) {
		t.Fatalf("audit, change and outbox rows %v, without a busy commit %v", rows, plain)
	}
	if n := strings.Count(logs.String(), "calendar.write_failed"); n != 2 {
		t.Fatalf("logged %d times for 2 failures:\n%s", n, logs)
	}
}
