package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-x/clock"
	"github.com/aurimasniekis/go-x/outbox"

	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/internal/store/storetest/v040"
	"github.com/aurimasniekis/go-orbit/migrations"
)

// flakySink fails the first publishes of chosen ids and records what it got.
type flakySink struct {
	fails map[string]int
	tried []string
	order []string
	got   map[string]string // "subject type time data" by id
}

func (f *flakySink) Publish(_ context.Context, subject, typ string, data json.RawMessage, id string, at time.Time) (bool, error) {
	f.tried = append(f.tried, id)
	if f.fails[id] > 0 {
		f.fails[id]--
		return false, errors.New("bus unavailable at tls://secret@pulse")
	}
	f.order = append(f.order, id)
	if f.got == nil {
		f.got = map[string]string{}
	}
	f.got[id] = strings.Join([]string{subject, typ, at.Format(time.RFC3339Nano), string(data)}, " ")
	return false, nil
}

type env struct {
	db   *store.DB
	clk  *clock.Fake
	sink *flakySink
	pub  *Publisher
}

func newEnv(t *testing.T, path string) *env {
	t.Helper()
	db, err := store.Open(t.Context(), store.Options{Path: path, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e := &env{db: db, clk: clock.NewFake(time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)), sink: &flakySink{fails: map[string]int{}}}
	e.pub = &Publisher{DB: db, Connect: func() (Sink, error) { return e.sink, nil }, Clock: e.clk, MaxAttempts: 10, Log: slog.New(slog.DiscardHandler)}
	return e
}

func (e *env) drain(t *testing.T) {
	t.Helper()
	if _, err := e.pub.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (e *env) list(t *testing.T, q string) []string {
	t.Helper()
	out, err := store.Query(t.Context(), e.db.R, func(sc store.Scanner) (string, error) {
		var s string
		return s, sc.Scan(&s)
	}, q)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *env) enqueue(t *testing.T, id, payload string) {
	t.Helper()
	if _, err := outbox.Enqueue(t.Context(), enqueuer{e.db.W, e.clk.Now()}, outbox.Message{ID: id, Subject: "evt.orbit.item.x", Type: "orbit.item.x.v1",
		Payload: []byte(payload)}); err != nil {
		t.Fatal(err)
	}
}

func newDB(t *testing.T) string { return filepath.Join(t.TempDir(), "orbit.db") }

// TestDrainKeepsOrderAcrossBackoff (QRY-08): while the oldest unpublished
// event backs off, later events wait instead of overtaking it.
func TestDrainKeepsOrderAcrossBackoff(t *testing.T) {
	e := newEnv(t, newDB(t))
	want := []string{"evt_created", "evt_updated", "evt_completed"}
	for i, id := range want {
		e.enqueue(t, id, fmt.Sprintf(`{"data":{"n":%d}}`, i))
	}
	e.sink.fails["evt_created"] = 2
	e.drain(t) // first failure: backoff 2s
	e.clk.Advance(2 * time.Second)
	e.drain(t) // second failure: backoff 4s
	for range 3 {
		e.clk.Advance(time.Second) // polls inside the backoff
		e.drain(t)
		if len(e.sink.order) != 0 {
			t.Fatalf("later events overtook the backing-off one: %v", e.sink.order)
		}
	}
	if got := e.list(t, `SELECT last_error FROM event_outbox WHERE attempts > 0`); !slices.Equal(got, []string{"publish failed"}) {
		t.Fatalf("stored errors %q", got)
	}
	e.clk.Advance(2 * time.Second)
	e.drain(t)
	if !slices.Equal(e.sink.order, want) {
		t.Fatalf("order %v, want %v", e.sink.order, want)
	}
}

// TestAppendKeepsCommitOrder: a transaction that took its time earlier but
// committed later, or a clock that was set back, does not move an event ahead.
func TestAppendKeepsCommitOrder(t *testing.T) {
	e := newEnv(t, newDB(t))
	kind := Kind{Entity: "order_test", Action: "created", Version: 1, Trigger: "test"}
	catalog[kind.Type()] = kind
	defer delete(catalog, kind.Type())
	rec := &Recorder{Enabled: true, Source: "test"}
	at := e.clk.Now()
	for i, back := range []time.Duration{0, 5 * time.Millisecond, time.Second, 2 * time.Millisecond} {
		if err := e.db.Tx(t.Context(), func(tx *store.Tx) error {
			return rec.Append(t.Context(), tx, at.Add(-back), kind, fmt.Sprint(i), map[string]int{"n": i})
		}); err != nil {
			t.Fatal(err)
		}
	}
	e.drain(t)
	var got []string
	for _, id := range e.sink.order {
		got = append(got, e.sink.got[id])
	}
	want := []string{
		`evt.orbit.order_test.created.0 orbit.order_test.created.v1 2026-11-15T09:00:00Z {"n":0}`,
		`evt.orbit.order_test.created.1 orbit.order_test.created.v1 2026-11-15T08:59:59.995Z {"n":1}`,
		`evt.orbit.order_test.created.2 orbit.order_test.created.v1 2026-11-15T08:59:59Z {"n":2}`,
		`evt.orbit.order_test.created.3 orbit.order_test.created.v1 2026-11-15T08:59:59.998Z {"n":3}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("published\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestOutageUsesNoAttempts: events wait for a connection as long as it takes.
func TestOutageUsesNoAttempts(t *testing.T) {
	e := newEnv(t, newDB(t))
	e.enqueue(t, "evt_1", `{"data":{}}`)
	up := e.pub.Connect
	e.pub.Connect = func() (Sink, error) { return nil, ErrNotConnected }
	for range 30 {
		e.clk.Advance(24 * time.Hour)
		if _, err := e.pub.Drain(t.Context()); !errors.Is(err, ErrNotConnected) {
			t.Fatalf("drain without a connection: %v", err)
		}
	}
	e.pub.Connect = up
	// A month old, it still gets its retries.
	e.sink.fails["evt_1"] = 1
	e.drain(t)
	if got := e.list(t, `SELECT attempts || ' ' || (dead_at IS NULL) FROM event_outbox`); !slices.Equal(got, []string{"1 1"}) {
		t.Fatalf("after one failure: %q", got)
	}
	e.clk.Advance(2 * time.Second)
	e.drain(t)
	if !slices.Equal(e.sink.order, []string{"evt_1"}) {
		t.Fatalf("published %v", e.sink.order)
	}
}

// TestDrainGivesUp: an unreadable payload is dead at once and does not hold
// up the events behind it, max_attempts ends the retries, and dead events
// outlive the retention of published ones.
func TestDrainGivesUp(t *testing.T) {
	e := newEnv(t, newDB(t))
	e.pub.MaxAttempts, e.pub.Retention = 2, time.Hour
	e.enqueue(t, "evt_broken", `{`)
	e.enqueue(t, "evt_refused", `{"data":{}}`)
	e.enqueue(t, "evt_fine", `{"data":{}}`)
	e.sink.fails["evt_refused"] = 5
	e.drain(t)
	if !slices.Equal(e.sink.tried, []string{"evt_refused"}) {
		t.Fatalf("tried %v", e.sink.tried)
	}
	e.clk.Advance(2 * time.Second)
	e.drain(t) // the last attempt
	e.drain(t)
	if !slices.Equal(e.sink.order, []string{"evt_fine"}) {
		t.Fatalf("published %v", e.sink.order)
	}
	e.clk.Advance(48 * time.Hour)
	e.drain(t)
	if got, want := e.list(t, `SELECT id || ' ' || attempts || ' ' || last_error FROM event_outbox ORDER BY rowid`),
		[]string{"evt_broken 1 invalid stored payload", "evt_refused 2 publish failed"}; !slices.Equal(got, want) {
		t.Fatalf("left %q, want %q", got, want)
	}
}

// TestUpgradeV040Outbox: the outbox of a 0.4.0 database keeps its events with
// their ids and order: published, failed for good, waiting, backing off, and
// sent just before a shutdown that left no record of it.
func TestUpgradeV040Outbox(t *testing.T) {
	path := newDB(t)
	v040.Write(t, path)
	at := time.Date(2026, 11, 15, 8, 0, 0, 0, time.UTC)
	old, err := store.OpenFile(path, "mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	// Rows as the recorder and the publisher of 0.4.0 wrote them.
	add := func(id string, after time.Duration, attempts int, next int64, lastErr, published, failed any) {
		t.Helper()
		env, _ := json.Marshal(Envelope{SpecVersion: "1.0", ID: id, Type: "orbit.item.created.v1", Source: "orbit", Subject: "evt.orbit.item.created." + id,
			Time: at.Add(after + 456*time.Microsecond), ContentType: "application/json", Data: json.RawMessage(`{"title":"Žalia <&> 茶"}`)})
		if _, err := old.Exec(`INSERT INTO event_outbox(id, type, subject, occurred_at, payload, attempts, next_attempt, last_error, published_at, failed_at)
			VALUES (?, 'orbit.item.created.v1', ?, ?, ?, ?, ?, ?, ?, ?)`, id, "evt.orbit.item.created."+id, at.Add(after).UnixMilli(), string(env),
			attempts, next, lastErr, published, failed); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	add("evt_published", 0, 1, 0, nil, at.UnixMilli(), nil)
	add("evt_dead1", time.Second, 20, 7, "publish failed", nil, at.UnixMilli()+1)
	add("evt_dead2", 2*time.Second, 1, 0, "invalid stored payload", nil, at.UnixMilli()+2)
	add("evt_z_backing_off", 9*time.Second, 3, now.Add(5*time.Second).UnixMilli(), "publish timed out", nil, nil)
	add("evt_y_sent", 5*time.Second, 0, 0, nil, nil, nil) // its time is before the one it follows
	add("evt_x", 7*time.Second, 0, 0, nil, nil, nil)
	add("evt_a", 7*time.Second, 0, 0, nil, nil, nil)
	payloads := `SELECT id || ' ' || hex(payload) FROM event_outbox ORDER BY id`
	before, err := store.Query(t.Context(), old, func(sc store.Scanner) (string, error) {
		var s string
		return s, sc.Scan(&s)
	}, payloads)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	e := newEnv(t, path)
	if err := outbox.Verify(t.Context(), e.db.R); err != nil {
		t.Fatal(err)
	}
	if after := e.list(t, payloads); !slices.Equal(before, after) {
		t.Fatalf("payloads changed:\n%q\n%q", before, after)
	}
	// The upgrade rewrites the file afterwards, which may renumber rows.
	if _, err := e.db.W.Exec(`VACUUM`); err != nil {
		t.Fatal(err)
	}
	e.drain(t)
	if len(e.sink.tried) != 0 {
		t.Fatalf("published %v while the oldest event backs off", e.sink.tried)
	}
	e.clk.Advance(5 * time.Second)
	e.drain(t)
	if want := []string{"evt_z_backing_off", "evt_y_sent", "evt_x", "evt_a"}; !slices.Equal(e.sink.order, want) {
		t.Fatalf("order %v, want %v", e.sink.order, want)
	}
	if got, want := e.sink.got["evt_y_sent"], `evt.orbit.item.created.evt_y_sent orbit.item.created.v1 2026-11-15T08:00:05Z {"title":"Žalia \u003c\u0026\u003e 茶"}`; got != want {
		t.Fatalf("published %s\nwant      %s", got, want)
	}
	if got, want := e.list(t, `SELECT id || ' ' || attempts || ' ' || last_error || ' ' || dead_at FROM event_outbox WHERE dead_at IS NOT NULL ORDER BY rowid`),
		[]string{fmt.Sprintf("evt_dead1 20 publish failed %d", at.UnixMilli()+1), fmt.Sprintf("evt_dead2 1 invalid stored payload %d", at.UnixMilli()+2)}; !slices.Equal(got, want) {
		t.Fatalf("dead events %q, want %q", got, want)
	}
	if n, err := e.pub.relay.RequeueDead(t.Context()); err != nil || n != 2 {
		t.Fatalf("requeue: %d %v", n, err)
	}
	e.drain(t)
	if want := []string{"evt_dead1", "evt_dead2"}; !slices.Equal(e.sink.order[4:], want) {
		t.Fatalf("requeued %v, want %v", e.sink.order[4:], want)
	}
}

// registerTestKind makes an event kind the recorder accepts, for this test only.
func registerTestKind(t *testing.T) Kind {
	t.Helper()
	kind := Kind{Entity: "clock_test", Action: "created", Version: 1, Trigger: "test"}
	catalog[kind.Type()] = kind
	t.Cleanup(func() { delete(catalog, kind.Type()) })
	return kind
}

// appendAt records one event the way a transaction does, at the given time.
func (e *env) appendAt(t *testing.T, kind Kind, n int, at time.Time) {
	t.Helper()
	rec := &Recorder{Enabled: true, Source: "test"}
	if err := e.db.Tx(t.Context(), func(tx *store.Tx) error {
		return rec.Append(t.Context(), tx, at, kind, fmt.Sprint(n), map[string]int{"n": n})
	}); err != nil {
		t.Fatal(err)
	}
}

// rowIDs are the ids of the unpublished events in the order they were written.
func (e *env) rowIDs(t *testing.T) []string {
	t.Helper()
	return e.list(t, `SELECT id FROM event_outbox ORDER BY rowid`)
}

// TestClockAheadDoesNotHoldEvents: a clock set ahead writes events with future
// times. Once the clock is corrected, they must not hold back the events
// behind them, and the order is kept.
func TestClockAheadDoesNotHoldEvents(t *testing.T) {
	kind := registerTestKind(t)
	start := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	for _, ahead := range []time.Duration{time.Hour, 365 * 24 * time.Hour} {
		t.Run(ahead.String(), func(t *testing.T) {
			t.Run("corrected before publish", func(t *testing.T) {
				e := newEnv(t, newDB(t))
				e.clk.Set(start.Add(ahead))
				e.appendAt(t, kind, 1, e.clk.Now())
				e.appendAt(t, kind, 2, e.clk.Now())
				e.clk.Set(start)
				e.appendAt(t, kind, 3, e.clk.Now())
				e.drain(t)
				if want := e.rowIDs(t); !slices.Equal(e.sink.order, want) || len(want) != 3 {
					t.Fatalf("published %v, want %v", e.sink.order, want)
				}
			})
			t.Run("corrected while Pulse is down", func(t *testing.T) {
				e := newEnv(t, newDB(t))
				e.clk.Set(start.Add(ahead))
				e.appendAt(t, kind, 1, e.clk.Now())
				e.clk.Set(start)
				up := e.pub.Connect
				e.pub.Connect = func() (Sink, error) { return nil, ErrNotConnected }
				if _, err := e.pub.Drain(t.Context()); !errors.Is(err, ErrNotConnected) {
					t.Fatalf("drain without a connection: %v", err)
				}
				e.pub.Connect = up
				e.appendAt(t, kind, 2, e.clk.Now())
				e.drain(t)
				if want := e.rowIDs(t); !slices.Equal(e.sink.order, want) || len(want) != 2 {
					t.Fatalf("published %v, want %v", e.sink.order, want)
				}
			})
			t.Run("failed send while ahead", func(t *testing.T) {
				e := newEnv(t, newDB(t))
				e.clk.Set(start.Add(ahead))
				e.appendAt(t, kind, 1, e.clk.Now())
				id := e.rowIDs(t)[0]
				e.sink.fails[id] = 1
				e.drain(t) // fails: the retry is due after the backoff, which is ahead of the clock
				e.clk.Set(start)
				e.appendAt(t, kind, 2, e.clk.Now())
				e.drain(t)
				if want := e.rowIDs(t); !slices.Equal(e.sink.order, want) || len(want) != 2 {
					t.Fatalf("published %v, want %v", e.sink.order, want)
				}
			})
			t.Run("waiting event with a future time from before", func(t *testing.T) {
				e := newEnv(t, newDB(t))
				e.enqueue(t, "evt_migrated", `{"data":{}}`)
				future := start.Add(ahead).UnixMilli()
				if _, err := e.db.W.Exec(`UPDATE event_outbox SET created_at = ?, next_attempt_at = ? WHERE id = 'evt_migrated'`, future, future); err != nil {
					t.Fatal(err)
				}
				e.appendAt(t, kind, 2, start) // the clock is not ahead any more
				e.drain(t)
				if want := e.rowIDs(t); !slices.Equal(e.sink.order, want) || len(want) != 2 || want[0] != "evt_migrated" {
					t.Fatalf("published %v, want %v", e.sink.order, want)
				}
			})
			t.Run("dead events keep their times", func(t *testing.T) {
				e := newEnv(t, newDB(t))
				e.pub.MaxAttempts = 1
				e.clk.Set(start.Add(ahead))
				e.appendAt(t, kind, 1, e.clk.Now())
				e.sink.fails[e.rowIDs(t)[0]] = 1
				e.drain(t) // one attempt is all it gets: dead
				before := e.list(t, `SELECT next_attempt_at || ' ' || (dead_at IS NOT NULL) FROM event_outbox`)
				e.clk.Set(start)
				e.drain(t)
				if after := e.list(t, `SELECT next_attempt_at || ' ' || (dead_at IS NOT NULL) FROM event_outbox`); !slices.Equal(before, after) || len(after) != 1 {
					t.Fatalf("dead event changed: %q, was %q", after, before)
				}
				if len(e.sink.order) != 0 {
					t.Fatalf("published a dead event: %v", e.sink.order)
				}
			})
		})
	}
}
