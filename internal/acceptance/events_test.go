package acceptance_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/pkg/pulse"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/events"
)

type recordingSink struct {
	mu    sync.Mutex
	ids   []string
	types []string
	data  []json.RawMessage
	fail  int
}

func (s *recordingSink) Publish(_ context.Context, subject, typ string, data json.RawMessage, id string, _ time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids = append(s.ids, id)
	if s.fail > 0 {
		s.fail--
		return false, errors.New("bus unavailable")
	}
	s.types = append(s.types, typ+" "+subject)
	s.data = append(s.data, data)
	return false, nil
}

func pulseEnv(t *testing.T, sink events.Sink, opts ...apptest.Option) *apptest.Env {
	e := start(t, append(opts, apptest.WithConfig(func(c *config.Config) {
		c.Events.Pulse = config.Pulse{Enabled: true, URL: "tls://pulse.invalid:4222", CredsFile: "/nonexistent.creds", Source: "orbit-test",
			PollInterval: time.Hour, MaxAttempts: 3, Retention: time.Hour}
	}))...)
	e.App.PulseSink = sink
	return e
}

func outboxTypes(t *testing.T, e *apptest.Env) []string {
	t.Helper()
	rows, err := e.App.DB.R.Query(`SELECT type FROM event_outbox ORDER BY created_at, rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestItemEventsAreAtomicWithTheChange(t *testing.T) {
	sink := &recordingSink{}
	e := pulseEnv(t, sink)
	it := createItem(t, e.Admin, map[string]any{"title": "Water plants", "body_md": "private notes", "labels": map[string]string{"room": "kitchen"},
		"tags": []string{"home"}})
	want := []string{"orbit.item.created.v1", "orbit.label_key.created.v1"}
	if got := outboxTypes(t, e); !slices.Equal(slices.Sorted(slices.Values(got)), want) {
		t.Fatalf("outbox %v", got)
	}
	// A rejected change records nothing.
	if r := e.Admin.Do(http.MethodPost, "/items", map[string]any{"title": "x", "tags": []string{"not valid!"}}); r.Status != 422 {
		t.Fatalf("invalid item: %d", r.Status)
	}
	if r := e.Admin.Do(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "y"}, "If-Match", `"r9"`); r.Status != 412 {
		t.Fatalf("stale patch: %d", r.Status)
	}
	if n := len(outboxTypes(t, e)); n != 2 {
		t.Fatalf("rolled-back changes recorded %d events", n)
	}
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "Water the plants"}, 200, nil, "If-Match", "*")
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/complete", nil, 200, nil)
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/restore", nil, 200, nil)
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	e.Admin.MustDo(http.MethodDelete, "/trash/"+it.ID, nil, 204, nil)
	if got := outboxTypes(t, e)[2:]; !slices.Equal(got, []string{"orbit.item.updated.v1", "orbit.item.completed.v1", "orbit.item.trashed.v1",
		"orbit.item.restored.v1", "orbit.item.trashed.v1", "orbit.item.deleted.v1"}) {
		t.Fatalf("outbox %v", got)
	}

	if _, err := e.App.Publisher.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sink.types) != 8 {
		t.Fatalf("published %v", sink.types)
	}
	var created string
	var payload map[string]any
	for i, ty := range sink.types {
		if strings.HasPrefix(ty, "orbit.item.created.v1 ") {
			created = ty
			_ = json.Unmarshal(sink.data[i], &payload)
		}
	}
	if created != "orbit.item.created.v1 evt.orbit.item.created."+it.ID {
		t.Fatalf("type/subject %q", created)
	}
	if payload["id"] != it.ID || payload["title"] != "Water plants" || payload["status"] != "open" || payload["source"] != "user" {
		t.Fatalf("payload %v", payload)
	}
	if _, ok := payload["body_md"]; ok || strings.Contains(string(mustJSON(payload)), "private notes") {
		t.Fatalf("payload leaks notes: %v", payload)
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestRetriesReuseTheEventID(t *testing.T) {
	sink := &recordingSink{fail: 1}
	e := pulseEnv(t, sink)
	createItem(t, e.Admin, map[string]any{"title": "once"})
	if _, err := e.App.Publisher.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.Clock.Advance(10 * time.Second) // past the backoff
	if _, err := e.App.Publisher.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sink.ids) < 2 || sink.ids[0] != sink.ids[1] {
		t.Fatalf("retry changed the id: %v", sink.ids)
	}
	var pending int
	_ = e.App.DB.R.QueryRow(`SELECT count(*) FROM event_outbox WHERE published_at IS NULL`).Scan(&pending)
	if pending != 0 {
		t.Fatalf("%d events still pending", pending)
	}
}

func TestDisabledPulsePublishesNothing(t *testing.T) {
	e := start(t)
	createItem(t, e.Admin, map[string]any{"title": "x"})
	if len(outboxTypes(t, e)) != 0 || e.App.Publisher != nil {
		t.Fatal("events recorded while Pulse is disabled")
	}
}

// TestPulseDeduplicatesRetriedIDs publishes through the real Pulse client to
// an embedded JetStream server: a retry with the same id is stored once.
func TestPulseDeduplicatesRetriedIDs(t *testing.T) {
	ns, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats not ready")
	}
	t.Cleanup(ns.Shutdown)
	nc, err := nats.Connect(ns.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, _ := jetstream.New(nc)
	if _, err := js.CreateStream(t.Context(), jetstream.StreamConfig{Name: pulse.DefaultStream, Subjects: []string{"evt.>"}, Duplicates: 2 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	c, err := pulse.New(nc, "orbit-test")
	if err != nil {
		t.Fatal(err)
	}
	sink := events.PulseSink{C: c}
	e := pulseEnv(t, sink)
	createItem(t, e.Admin, map[string]any{"title": "dedupe"})
	if _, err := e.App.Publisher.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	var id, subject string
	_ = e.App.DB.R.QueryRow(`SELECT id, subject FROM event_outbox ORDER BY rowid DESC LIMIT 1`).Scan(&id, &subject)
	dup, err := sink.Publish(t.Context(), subject, "orbit.item.created.v1", json.RawMessage(`{}`), id, time.Now())
	if err != nil || !dup {
		t.Fatalf("republish with the same id not deduplicated: dup=%v err=%v", dup, err)
	}
	info, _ := js.Stream(t.Context(), pulse.DefaultStream)
	si, _ := info.Info(t.Context())
	if si.State.Msgs != 1 {
		t.Fatalf("stream holds %d messages", si.State.Msgs)
	}
}
