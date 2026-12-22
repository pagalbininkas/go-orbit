package acceptance_test

import (
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/internal/store/storetest/v040"
	"github.com/aurimasniekis/go-orbit/internal/webhooks"
)

// TestUpgradeSendsWebhooksOf04: deliveries that 0.4.0 had queued, or had
// claimed when it stopped, reach the receiver after the upgrade, once each,
// with the body, ids and signatures that 0.4.0 would have sent.
func TestUpgradeSendsWebhooksOf04(t *testing.T) {
	rcv := newReceiver(t)
	bodies := map[string]string{
		"whd_queued":  `{"id":"evt_1","type":"orbit.item.mentioned.v1","data":{"title":"Žalia & 茶",  "n":1.0}}`,
		"whd_claimed": "{\"id\":\"evt_2\",\n \"type\": \"orbit.item.mentioned.v1\"}\n",
	}
	e, _ := webhookEnv(t, apptest.WithConfig(func(c *config.Config) {
		v040.WriteSecrets(t, c.Database.Path)
		c.Secrets.Key = v040.Key
		db, err := store.OpenFile(c.Database.Path, "mode=rw")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`DELETE FROM webhook_deliveries`, nil},
			{`UPDATE people SET webhook_url = ?, webhook_enabled = 1 WHERE id = ?`, []any{rcv.URL + "/hook", v040.WebhookID}},
			{`INSERT INTO webhook_deliveries (id, person_id, event_id, event_type, body, status, attempts, max_attempts, next_attempt_at, lease_until, claim_id,
				created_at, updated_at) VALUES ('whd_queued', ?1, 'evt_1', 'orbit.item.mentioned.v1', ?2, 'pending', 0, 10, 1, NULL, NULL, 1, 1),
				('whd_claimed', ?1, 'evt_2', 'orbit.item.mentioned.v1', ?3, 'sending', 1, 10, 1, 2, 'claim', 2, 2)`,
				[]any{v040.WebhookID, bodies["whd_queued"], bodies["whd_claimed"]}},
		} {
			if _, err := db.Exec(q.sql, q.args...); err != nil {
				t.Fatal(err)
			}
		}
	}))
	deliver(t, e)
	e.Clock.Advance(time.Hour)
	deliver(t, e)
	got := map[string]received{}
	for _, r := range rcv.received() {
		id := r.Header.Get("Orbit-Delivery")
		if _, twice := got[id]; twice {
			t.Errorf("%s was sent twice", id)
		}
		got[id] = r
	}
	if len(got) != len(bodies) {
		t.Fatalf("received %d deliveries, want %d", len(got), len(bodies))
	}
	for id, body := range bodies {
		r := got[id]
		if string(r.Body) != body || r.Header.Get("Orbit-Event") != "orbit.item.mentioned.v1" || r.Header.Get("X-Api-Key") != "header value" {
			t.Errorf("%s: %v %q", id, r.Header, r.Body)
		}
		at := e.Clock.Now().Add(-time.Hour)
		if sig := r.Header.Get("Orbit-Signature"); sig != webhooks.Sign([]byte(body), at, "whsec_current", "whsec_previous") ||
			!webhooks.Verify(sig, []byte(body), "whsec_current", at, time.Minute) {
			t.Errorf("%s: signature %q", id, sig)
		}
	}
	var delivered int
	if err := e.App.DB.R.QueryRow(`SELECT count(*) FROM webhook_deliveries WHERE status = 'delivered'`).Scan(&delivered); err != nil || delivered != len(bodies) {
		t.Errorf("%d deliveries are recorded as delivered (%v), want %d", delivered, err, len(bodies))
	}
}
