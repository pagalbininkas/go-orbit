package acceptance_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

type webhookT struct {
	URL            string   `json:"url"`
	Enabled        bool     `json:"enabled"`
	When           string   `json:"when"`
	HeaderNames    []string `json:"header_names"`
	DisabledReason string   `json:"disabled_reason"`
}

type personT struct {
	ID          string    `json:"id"`
	Handle      string    `json:"handle"`
	DisplayName string    `json:"display_name"`
	Kind        string    `json:"kind"`
	UserID      string    `json:"user_id"`
	Color       string    `json:"color"`
	Webhook     *webhookT `json:"webhook"`
	Revision    int64     `json:"revision"`
	Secret      string    `json:"secret"`
}

type deliveryT struct {
	ID             string `json:"id"`
	PersonID       string `json:"person_id"`
	Handle         string `json:"handle"`
	ItemID         string `json:"item_id"`
	EventID        string `json:"event_id"`
	Status         string `json:"status"`
	Attempts       int    `json:"attempts"`
	ResponseStatus *int   `json:"response_status"`
	Error          string `json:"error"`
	RedeliveryOf   string `json:"redelivery_of"`
	ResponseBody   string `json:"response_body"`
	Request        struct {
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	} `json:"request"`
	AttemptLog []struct {
		Status int    `json:"status"`
		Error  string `json:"error"`
	} `json:"attempt_log"`
}

type deliveryPage struct {
	Items      []deliveryT `json:"items"`
	NextCursor string      `json:"next_cursor"`
}

type envelopeT struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Test   bool   `json:"test"`
	Person struct {
		ID     string `json:"id"`
		Handle string `json:"handle"`
	} `json:"person"`
	Actor struct {
		Kind   string `json:"kind"`
		UserID string `json:"user_id"`
		Handle string `json:"handle"`
		Via    string `json:"via"`
	} `json:"actor"`
	Item struct {
		ID          string            `json:"id"`
		Title       string            `json:"title"`
		Labels      map[string]string `json:"labels"`
		Attachments []struct {
			URL      string  `json:"url"`
			ThumbURL *string `json:"thumb_url"`
		} `json:"attachments"`
	} `json:"item"`
}

// receiver is a webhook endpoint that records requests.
type receiver struct {
	*httptest.Server
	status atomic.Int32
	during func() // when set, runs while a request is being answered
	mu     sync.Mutex
	reqs   []received
}

type received struct {
	Header http.Header
	Body   []byte
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.status.Store(200)
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.reqs = append(r.reqs, received{Header: req.Header.Clone(), Body: b})
		r.mu.Unlock()
		if r.during != nil {
			r.during()
		}
		w.WriteHeader(int(r.status.Load()))
		_, _ = w.Write([]byte(`{"seen":true}`))
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) received() []received {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reqs)
}

// lockedBuffer collects log output from concurrent handlers.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// webhookEnv starts an instance whose webhooks may reach loopback receivers,
// with 3 attempts per delivery and logs captured.
func webhookEnv(t *testing.T, opts ...apptest.Option) (*apptest.Env, *lockedBuffer) {
	logs := &lockedBuffer{}
	e := start(t, append(opts, apptest.WithOptions(func(o *app.Options) {
		o.FetchPolicy = netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
		o.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}), apptest.WithConfig(func(c *config.Config) { c.Webhooks.MaxAttempts = 3 }))...)
	return e, logs
}

func createPersona(t *testing.T, c *apptest.Client, body map[string]any) personT {
	t.Helper()
	var p personT
	c.MustDo(http.MethodPost, "/people", body, 201, &p)
	return p
}

func deliver(t *testing.T, e *apptest.Env) {
	t.Helper()
	if err := e.App.RunJob(context.Background(), "webhooks.deliver"); err != nil {
		t.Fatal(err)
	}
}

func deliveries(t *testing.T, c *apptest.Client, q url.Values) []deliveryT {
	t.Helper()
	var p deliveryPage
	c.MustDo(http.MethodGet, "/webhook-deliveries?"+q.Encode(), nil, 200, &p)
	return p.Items
}

func getDelivery(t *testing.T, c *apptest.Client, id string) deliveryT {
	t.Helper()
	var d deliveryT
	c.MustDo(http.MethodGet, "/webhook-deliveries/"+id, nil, 200, &d)
	return d
}

// verifySignature checks Orbit-Signature with an independent HMAC
// implementation of the documented scheme.
func verifySignature(t *testing.T, header string, body []byte, secret string, now time.Time) {
	t.Helper()
	var ts string
	var sigs []string
	for _, p := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(p, "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || now.Sub(time.Unix(sec, 0)).Abs() > 5*time.Minute {
		t.Fatalf("signature timestamp %q (now %d)", ts, now.Unix())
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(body)
	want := hex.EncodeToString(m.Sum(nil))
	if !slices.Contains(sigs, want) {
		t.Fatalf("no v1 signature matches: %q", header)
	}
}

func TestPeopleCRUDAndPermissions(t *testing.T) {
	e, _ := webhookEnv(t)
	bob := e.NewMember("bob")

	// Every user has a human person.
	var list struct{ Items []personT }
	bob.MustDo(http.MethodGet, "/people", nil, 200, &list)
	if len(list.Items) != 2 || list.Items[0].Handle != "admin" || list.Items[1].Handle != "bob" || list.Items[1].Kind != "human" ||
		list.Items[1].UserID == "" || list.Items[1].Webhook != nil {
		t.Fatalf("people %+v", list.Items)
	}
	var me personT
	bob.MustDo(http.MethodGet, "/people/me", nil, 200, &me)
	if me.Handle != "bob" {
		t.Fatalf("me %+v", me)
	}

	// Members cannot create personas.
	body := map[string]any{"handle": "@Home-Bot", "url": "https://hooks.example.com/orbit/abc?token=x", "headers": map[string]string{"x-api-key": "k1"}}
	if r := bob.Do(http.MethodPost, "/people", body); r.Status != 403 {
		t.Fatalf("member created a persona: %d %s", r.Status, r.Body)
	}
	p := createPersona(t, e.Admin, body)
	if p.Handle != "home-bot" || p.Kind != "webhook" || !strings.HasPrefix(p.Secret, "whsec_") || !p.Webhook.Enabled || p.Color != "mcp" ||
		!slices.Equal(p.Webhook.HeaderNames, []string{"X-Api-Key"}) {
		t.Fatalf("created %+v", p)
	}
	// Members see only the origin of the URL; managers see it all.
	var seen personT
	bob.MustDo(http.MethodGet, "/people/@home-bot", nil, 200, &seen)
	if seen.Webhook.URL != "https://hooks.example.com/…" || seen.Secret != "" {
		t.Fatalf("member view %+v", seen.Webhook)
	}
	e.Admin.MustDo(http.MethodGet, "/people/"+p.ID, nil, 200, &seen)
	if seen.Webhook.URL != body["url"] {
		t.Fatalf("admin view %+v", seen.Webhook)
	}

	// Validation.
	for _, tc := range []struct {
		name string
		body map[string]any
		code string
	}{
		{"duplicate handle", map[string]any{"handle": "bob", "url": "https://x.example.com/"}, "validation_failed"},
		{"reserved handle", map[string]any{"handle": "me", "url": "https://x.example.com/"}, "validation_failed"},
		{"bad handle", map[string]any{"handle": "a b", "url": "https://x.example.com/"}, "validation_failed"},
		{"bad filter", map[string]any{"handle": "x1", "url": "https://x.example.com/", "when": "status ==="}, "invalid_filter"},
		{"reserved header", map[string]any{"handle": "x2", "url": "https://x.example.com/", "headers": map[string]string{"Orbit-Signature": "x"}}, "validation_failed"},
		{"credentials in url", map[string]any{"handle": "x3", "url": "https://u:p@x.example.com/"}, "validation_failed"},
		{"not http", map[string]any{"handle": "x4", "url": "ftp://x.example.com/"}, "validation_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := e.Admin.Do(http.MethodPost, "/people", tc.body)
			if r.Status != 422 || r.Code != tc.code {
				t.Fatalf("%d %s %s", r.Status, r.Code, r.Body)
			}
		})
	}

	// Updates need If-Match and automations.manage; members change their own person.
	if r := e.Admin.Do(http.MethodPatch, "/people/"+p.ID, map[string]any{"enabled": false}); r.Status != 428 {
		t.Fatalf("no If-Match: %d", r.Status)
	}
	var upd personT
	e.Admin.MustDo(http.MethodPatch, "/people/"+p.ID, map[string]any{"enabled": false, "when": `"home" in tags`, "display_name": "Home bot"}, 200, &upd,
		"If-Match", `"r1"`)
	if upd.Webhook.Enabled || upd.Webhook.When != `"home" in tags` || upd.DisplayName != "Home bot" || upd.Revision != 2 {
		t.Fatalf("updated %+v", upd)
	}
	if r := e.Admin.Do(http.MethodPatch, "/people/"+p.ID, map[string]any{"enabled": true}, "If-Match", `"r1"`); r.Status != 412 {
		t.Fatalf("stale If-Match: %d", r.Status)
	}
	if r := e.Admin.Do(http.MethodPatch, "/people/bob", map[string]any{"url": "https://x.example.com/"}, "If-Match", "*"); r.Status != 422 {
		t.Fatalf("webhook field on a human: %d", r.Status)
	}
	if r := bob.Do(http.MethodPatch, "/people/"+p.ID, map[string]any{"enabled": true}, "If-Match", "*"); r.Status != 403 {
		t.Fatalf("member changed a persona: %d", r.Status)
	}
	bob.MustDo(http.MethodPatch, "/people/me", map[string]any{"display_name": "Bob B.", "color": "time"}, 200, &me, "If-Match", "*")
	if me.DisplayName != "Bob B." || me.Color != "time" || me.Handle != "bob" {
		t.Fatalf("own update %+v", me)
	}

	// list-mentions merges people with other handles in use.
	createItem(t, e.Admin, map[string]any{"title": "Ask the plumber", "mentions": []string{"plumber"}})
	var ments struct {
		Items []struct {
			Handle      string `json:"handle"`
			Kind        string `json:"kind"`
			DisplayName string `json:"display_name"`
			Count       int    `json:"count"`
		}
	}
	e.Admin.MustDo(http.MethodGet, "/mentions", nil, 200, &ments)
	var got []string
	for _, m := range ments.Items {
		got = append(got, m.Handle+":"+m.Kind+":"+strconv.Itoa(m.Count))
	}
	if !slices.Equal(got, []string{"admin:human:0", "bob:human:0", "home-bot:webhook:0", "plumber::1"}) {
		t.Fatalf("mentions %v", got)
	}
	e.Admin.MustDo(http.MethodGet, "/mentions?prefix=ho", nil, 200, &ments)
	if len(ments.Items) != 1 || ments.Items[0].DisplayName != "Home bot" {
		t.Fatalf("mentions by prefix %+v", ments.Items)
	}

	// Humans cannot be deleted on their own; personas can.
	if r := e.Admin.Do(http.MethodDelete, "/people/bob", nil); r.Status != 409 {
		t.Fatalf("deleted a human: %d", r.Status)
	}
	if r := bob.Do(http.MethodDelete, "/people/"+p.ID, nil); r.Status != 403 {
		t.Fatalf("member deleted a persona: %d", r.Status)
	}
	e.Admin.MustDo(http.MethodDelete, "/people/"+p.ID, nil, 204, nil)
	if r := e.Admin.Do(http.MethodGet, "/people/"+p.ID, nil); r.Status != 404 {
		t.Fatalf("deleted persona: %d", r.Status)
	}
	// A new user gets a person with a free handle.
	ctx := auth.WithPrincipal(context.Background(), auth.System)
	if _, err := e.App.Auth.CreateUser(ctx, auth.CreateUserInput{Username: "Bob@Home", Role: auth.RoleMember}); err != nil {
		t.Fatal(err)
	}
	e.Admin.MustDo(http.MethodGet, "/people/bob-home", nil, 200, &seen)
	if seen.Kind != "human" || seen.DisplayName != "Bob@Home" {
		t.Fatalf("new user's person %+v", seen)
	}
}

func TestMentionDeliversSignedWebhook(t *testing.T) {
	e, logs := webhookEnv(t)
	rcv := newReceiver(t)
	p := createPersona(t, e.Admin, map[string]any{"handle": "home-bot", "url": rcv.URL + "/hook?k=v", "headers": map[string]string{"X-Api-Key": "static-header-value"}})

	// An item with an attachment mentions the persona in its text.
	var at attachment
	e.Admin.MustDo(http.MethodPost, "/attachments/upload", map[string]any{"filename": "a.png",
		"content_base64": base64.StdEncoding.EncodeToString(testPNG(t, 8, 8))}, 201, &at)
	it := createItem(t, e.Admin, map[string]any{"title": "Water the plants @home-bot", "body_md": "kitchen first", "attachment_ids": []string{at.ID}})
	if len(rcv.received()) != 0 {
		t.Fatal("sent before the worker ran")
	}
	list := deliveries(t, e.Admin, url.Values{"person": {"home-bot"}})
	if len(list) != 1 || list[0].Status != "pending" || list[0].ItemID != it.ID || list[0].PersonID != p.ID {
		t.Fatalf("queued %+v", list)
	}
	deliver(t, e)
	reqs := rcv.received()
	if len(reqs) != 1 {
		t.Fatalf("received %d", len(reqs))
	}
	r := reqs[0]
	verifySignature(t, r.Header.Get("Orbit-Signature"), r.Body, p.Secret, e.Clock.Now())
	if r.Header.Get("Orbit-Delivery") != list[0].ID || r.Header.Get("Orbit-Event") != "orbit.item.mentioned.v1" ||
		r.Header.Get("User-Agent") != "orbit/test" || r.Header.Get("X-Api-Key") != "static-header-value" ||
		r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("headers %v", r.Header)
	}
	var env envelopeT
	if err := json.Unmarshal(r.Body, &env); err != nil {
		t.Fatal(err)
	}
	if env.Type != "orbit.item.mentioned.v1" || !strings.HasPrefix(env.ID, "evt_") || env.Person.Handle != "home-bot" || env.Item.ID != it.ID ||
		env.Item.Title != "Water the plants @home-bot" || env.Actor.Handle != "admin" || env.Actor.Kind != "user" || env.Test {
		t.Fatalf("envelope %s", r.Body)
	}
	if len(env.Item.Attachments) != 1 || !strings.HasPrefix(env.Item.Attachments[0].URL, e.Cfg.HTTP.PublicURL+"/api/v1/attachments/") ||
		env.Item.Attachments[0].ThumbURL == nil || !strings.HasPrefix(*env.Item.Attachments[0].ThumbURL, "http://") {
		t.Fatalf("attachments %+v", env.Item.Attachments)
	}
	d := getDelivery(t, e.Admin, list[0].ID)
	if d.Status != "delivered" || d.Attempts != 1 || d.ResponseStatus == nil || *d.ResponseStatus != 200 || d.ResponseBody != `{"seen":true}` ||
		d.Request.Body != string(r.Body) || d.Request.Headers["X-Api-Key"] != "[secret]" || d.Request.Headers["Orbit-Signature"] != "" ||
		len(d.AttemptLog) != 1 {
		t.Fatalf("delivery %+v", d)
	}

	// Unrelated edits do not fire again; a new mention elsewhere does.
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "Water the plants today @home-bot", "add_tags": []string{"home"}},
		200, nil, "If-Match", "*")
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/complete", nil, 200, nil)
	deliver(t, e)
	if n := len(deliveries(t, e.Admin, nil)); n != 1 || len(rcv.received()) != 1 {
		t.Fatalf("re-fired: %d deliveries", n)
	}
	// Removing the mention and adding it back is a new mention.
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "Water the plants"}, 200, nil, "If-Match", "*")
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"mentions": []string{"home-bot"}}, 200, nil, "If-Match", "*")
	if n := len(deliveries(t, e.Admin, nil)); n != 2 {
		t.Fatalf("re-mention: %d deliveries", n)
	}

	// Test sends and previews.
	var tr struct {
		OK         bool  `json:"ok"`
		StatusCode int   `json:"status_code"`
		LatencyMS  int64 `json:"latency_ms"`
	}
	e.Admin.MustDo(http.MethodPost, "/people/home-bot/test", map[string]any{}, 200, &tr)
	last := rcv.received()[len(rcv.received())-1]
	if !tr.OK || tr.StatusCode != 200 || !strings.Contains(string(last.Body), `"test":true`) || !strings.Contains(string(last.Body), "Sample:") {
		t.Fatalf("test send %+v %s", tr, last.Body)
	}
	verifySignature(t, last.Header.Get("Orbit-Signature"), last.Body, p.Secret, e.Clock.Now())
	var pv struct {
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	e.Admin.MustDo(http.MethodGet, "/people/home-bot/preview?item_id="+it.ID, nil, 200, &pv)
	if _, signed := pv.Headers["Orbit-Signature"]; signed || pv.Headers["X-Api-Key"] != "[secret]" || pv.Headers["Orbit-Event"] != "orbit.item.mentioned.v1" ||
		!strings.Contains(pv.Body, it.ID) {
		t.Fatalf("preview %+v", pv)
	}
	if r := e.NewMember("carol").Do(http.MethodGet, "/people/home-bot/preview", nil); r.Status != 403 {
		t.Fatalf("member preview: %d", r.Status)
	}

	// Rotation: the new secret signs, the previous one still signs during the grace period.
	var rot personT
	e.Admin.MustDo(http.MethodPost, "/people/home-bot/rotate-secret", nil, 200, &rot)
	if rot.Secret == p.Secret || !strings.HasPrefix(rot.Secret, "whsec_") {
		t.Fatalf("rotated %q", rot.Secret)
	}
	e.Admin.MustDo(http.MethodPost, "/people/home-bot/test", map[string]any{}, 200, &tr)
	last = rcv.received()[len(rcv.received())-1]
	verifySignature(t, last.Header.Get("Orbit-Signature"), last.Body, rot.Secret, e.Clock.Now())
	verifySignature(t, last.Header.Get("Orbit-Signature"), last.Body, p.Secret, e.Clock.Now())

	assertNoSecrets(t, e, logs, []string{p.Secret, rot.Secret, "static-header-value"})
}

// assertNoSecrets checks that no secret appears in any database row, in the
// logs, or in the API responses that describe the persona.
func assertNoSecrets(t *testing.T, e *apptest.Env, logs *lockedBuffer, secrets []string) {
	t.Helper()
	var bodies []string
	for _, path := range []string{"/people", "/people/home-bot", "/mentions", "/webhook-deliveries", "/people/home-bot/preview", "/audit?limit=500"} {
		r := e.Admin.Do(http.MethodGet, path, nil)
		if r.Status != 200 {
			t.Fatalf("GET %s: %d %s", path, r.Status, r.Body)
		}
		bodies = append(bodies, string(r.Body))
	}
	for _, d := range deliveries(t, e.Admin, nil) {
		bodies = append(bodies, string(e.Admin.Do(http.MethodGet, "/webhook-deliveries/"+d.ID, nil).Body))
	}
	for _, name := range tableNames(t, e) {
		for col, v := range tableText(e, name) {
			for _, sec := range secrets {
				if strings.Contains(v, sec) {
					t.Errorf("secret stored in plain text in %s.%s", name, col)
				}
			}
		}
	}
	var audits int
	_ = e.App.DB.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action LIKE 'person.%'`).Scan(&audits)
	if audits == 0 {
		t.Error("no person audit rows were checked")
	}
	for _, s := range secrets {
		for _, b := range bodies {
			if strings.Contains(b, s) {
				t.Errorf("secret in a response: %.200s", b)
			}
		}
		if strings.Contains(logs.String(), s) {
			t.Error("secret in the logs")
		}
	}
}

func TestWebhookWhenFilter(t *testing.T) {
	e, _ := webhookEnv(t)
	rcv := newReceiver(t)
	createPersona(t, e.Admin, map[string]any{"handle": "kitchen-bot", "url": rcv.URL, "when": `labels.room == "kitchen" && status != "done"`})
	other := createItem(t, e.Admin, map[string]any{"title": "Fix the porch @kitchen-bot", "labels": map[string]string{"room": "porch"}})
	match := createItem(t, e.Admin, map[string]any{"title": "Fix the sink @kitchen-bot", "labels": map[string]string{"room": "kitchen"}})
	list := deliveries(t, e.Admin, nil)
	if len(list) != 1 || list[0].ItemID != match.ID {
		t.Fatalf("deliveries %+v", list)
	}
	// The persona fires once the mentioning item starts to match.
	e.Admin.MustDo(http.MethodPatch, "/items/"+other.ID, map[string]any{"set_labels": map[string]string{"room": "kitchen"}}, 200, nil, "If-Match", "*")
	if got := deliveries(t, e.Admin, url.Values{"item_id": {other.ID}}); len(got) != 1 {
		t.Fatalf("after matching: %+v", got)
	}
	// Disabled personas never fire.
	e.Admin.MustDo(http.MethodPatch, "/people/kitchen-bot", map[string]any{"enabled": false}, 200, nil, "If-Match", "*")
	createItem(t, e.Admin, map[string]any{"title": "Clean the oven @kitchen-bot", "labels": map[string]string{"room": "kitchen"}})
	if n := len(deliveries(t, e.Admin, nil)); n != 2 {
		t.Fatalf("disabled persona fired: %d", n)
	}
}

func TestWebhookRetriesDeadRedeliverAndGone(t *testing.T) {
	e, _ := webhookEnv(t)
	rcv := newReceiver(t)
	rcv.status.Store(500)
	createPersona(t, e.Admin, map[string]any{"handle": "flaky", "url": rcv.URL})
	createItem(t, e.Admin, map[string]any{"title": "Ping", "mentions": []string{"flaky"}})
	id := deliveries(t, e.Admin, nil)[0].ID

	deliver(t, e)
	d := getDelivery(t, e.Admin, id)
	if d.Status != "pending" || d.Attempts != 1 || d.Error != "HTTP 500" {
		t.Fatalf("after 1: %+v", d)
	}
	deliver(t, e) // not due yet
	if d = getDelivery(t, e.Admin, id); d.Attempts != 1 {
		t.Fatalf("retried early: %+v", d)
	}
	e.Clock.Advance(40 * time.Second) // the first retry waits 30 s ± 20 %
	deliver(t, e)
	e.Clock.Advance(80 * time.Second) // then 60 s ± 20 %
	deliver(t, e)
	d = getDelivery(t, e.Admin, id)
	if d.Status != "dead" || d.Attempts != 3 || len(d.AttemptLog) != 3 || len(rcv.received()) != 3 {
		t.Fatalf("after max attempts: %+v (received %d)", d, len(rcv.received()))
	}
	if got := deliveries(t, e.Admin, url.Values{"status": {"dead"}}); len(got) != 1 {
		t.Fatalf("dead filter %+v", got)
	}

	// Redeliver sends the same body (and event id) again.
	rcv.status.Store(204)
	var re deliveryT
	e.Admin.MustDo(http.MethodPost, "/webhook-deliveries/"+id+"/redeliver", nil, 201, &re)
	if re.ID == id || re.RedeliveryOf != id || re.EventID != d.EventID || re.Status != "pending" || re.Request.Body != d.Request.Body {
		t.Fatalf("redelivery %+v", re)
	}
	deliver(t, e)
	if re = getDelivery(t, e.Admin, re.ID); re.Status != "delivered" {
		t.Fatalf("redelivered %+v", re)
	}

	// 410 Gone disables the persona; later mentions queue nothing.
	rcv.status.Store(410)
	again := createItem(t, e.Admin, map[string]any{"title": "Ping again", "mentions": []string{"flaky"}})
	deliver(t, e)
	// Newest first: ids of one millisecond are in creation order.
	gone := deliveries(t, e.Admin, nil)[0]
	if gone.ItemID != again.ID {
		t.Fatalf("newest delivery %+v is not the 410 item's", gone)
	}
	var p personT
	e.Admin.MustDo(http.MethodGet, "/people/flaky", nil, 200, &p)
	if gone.Status != "dead" || p.Webhook.Enabled || !strings.Contains(p.Webhook.DisabledReason, "410") {
		t.Fatalf("after 410: %+v %+v", gone, p.Webhook)
	}
	createItem(t, e.Admin, map[string]any{"title": "Ping once more", "mentions": []string{"flaky"}})
	if n := len(deliveries(t, e.Admin, nil)); n != 3 {
		t.Fatalf("disabled persona queued: %d", n)
	}
	if r := e.Admin.Do(http.MethodPost, "/webhook-deliveries/"+id+"/redeliver", nil); r.Status != 409 {
		t.Fatalf("redeliver to a disabled persona: %d", r.Status)
	}
	// Paging.
	page := deliveries(t, e.Admin, url.Values{"limit": {"2"}})
	var p2 deliveryPage
	e.Admin.MustDo(http.MethodGet, "/webhook-deliveries?limit=2&cursor="+url.QueryEscape(firstCursor(t, e)), nil, 200, &p2)
	if len(page) != 2 || len(p2.Items) != 1 || p2.Items[0].ID == page[0].ID || p2.Items[0].ID == page[1].ID {
		t.Fatalf("paging %v %v", page, p2.Items)
	}
}

func firstCursor(t *testing.T, e *apptest.Env) string {
	var p deliveryPage
	e.Admin.MustDo(http.MethodGet, "/webhook-deliveries?limit=2", nil, 200, &p)
	if p.NextCursor == "" {
		t.Fatal("no next cursor")
	}
	return p.NextCursor
}

func TestWebhookURLsAreGuarded(t *testing.T) {
	e := start(t) // default policy: public destinations only
	for _, u := range []string{"http://127.0.0.1:8080/hook", "http://169.254.169.254/latest/meta-data", "http://localhost/hook",
		"http://[::1]/hook", "http://10.0.0.5/hook", "http://[::ffff:127.0.0.1]/hook"} {
		r := e.Admin.Do(http.MethodPost, "/people", map[string]any{"handle": "evil", "url": u})
		if r.Status != 422 || !strings.Contains(r.Message, "url") {
			t.Fatalf("%s: %d %s", u, r.Status, r.Body)
		}
	}
	p := createPersona(t, e.Admin, map[string]any{"handle": "ok-bot", "url": "https://hooks.example.com/x"})
	if r := e.Admin.Do(http.MethodPatch, "/people/"+p.ID, map[string]any{"url": "http://127.0.0.1/x"}, "If-Match", "*"); r.Status != 422 {
		t.Fatalf("update to loopback: %d", r.Status)
	}
}

func tableNames(t *testing.T, e *apptest.Env) []string {
	t.Helper()
	rows, err := e.App.DB.R.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

// tableText yields every text value of a table with its column name. Tables
// that cannot be read directly (FTS internals) yield nothing.
func tableText(e *apptest.Env, name string) func(yield func(string, string) bool) {
	return func(yield func(string, string) bool) {
		rows, err := e.App.DB.R.Query(`SELECT * FROM "` + name + `"`)
		if err != nil {
			return
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]sql.NullString, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if rows.Scan(ptrs...) != nil {
				continue
			}
			for i, v := range vals {
				if !yield(cols[i], v.String) {
					return
				}
			}
		}
		_ = rows.Err()
	}
}

type recordingNotifier struct {
	mu   sync.Mutex
	sent []string
}

// Notify records the call once the transaction commits, so an attempt that was
// rolled back as busy is not counted, as with the real notifier's rows.
func (n *recordingNotifier) Notify(_ context.Context, tx *store.Tx, userID string, m domain.Notification) error {
	tx.AfterCommit(func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.sent = append(n.sent, userID+"|"+m.Kind+"|"+m.ItemID+"|"+m.Title+"|"+m.Body)
	})
	return nil
}

func TestHumanMentionGrantsAccessAndNotifies(t *testing.T) {
	e := start(t)
	fake := &recordingNotifier{}
	e.App.Svc.Deps.Notifier = fake
	bob := e.NewMember("bob")
	var bobP personT
	bob.MustDo(http.MethodGet, "/people/me", nil, 200, &bobP)

	it := createItem(t, e.Admin, map[string]any{"title": "Private plan"})
	if r := bob.Do(http.MethodGet, "/items/"+it.ID, nil); r.Status != 404 {
		t.Fatalf("bob sees a private item: %d", r.Status)
	}
	// Mentioning bob in the notes shares the item with him and notifies him once.
	before, _ := changes.Visible(context.Background(), e.App.DB.R, bobP.UserID, false, 0, 500)
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"body_md": "ask @bob and @admin about it"}, 200, nil, "If-Match", "*")
	bob.MustDo(http.MethodGet, "/items/"+it.ID, nil, 200, nil)
	if after, _ := changes.Visible(context.Background(), e.App.DB.R, bobP.UserID, false, 0, 500); len(after) <= len(before) ||
		after[len(after)-1].ID != it.ID {
		t.Fatalf("bob's stream missed the mention: %+v", after)
	}
	if got := titles(listItems(t, bob, nil)); !slices.Equal(got, []string{"Private plan"}) {
		t.Fatalf("bob lists %v", got)
	}
	if !slices.Equal(fake.sent, []string{bobP.UserID + "|mention|" + it.ID + "|admin mentioned you|Private plan"}) {
		t.Fatalf("notified %v", fake.sent)
	}
	// A mentioned user may work on the item; that does not notify anyone again.
	bob.MustDo(http.MethodPost, "/items/"+it.ID+"/complete", nil, 200, nil)
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "Private plan v2"}, 200, nil, "If-Match", "*")
	if len(fake.sent) != 1 {
		t.Fatalf("notified again %v", fake.sent)
	}
	// Removing the mention takes the access away.
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"body_md": "never mind"}, 200, nil, "If-Match", "*")
	if r := bob.Do(http.MethodGet, "/items/"+it.ID, nil); r.Status != 404 {
		t.Fatalf("bob still sees the item: %d", r.Status)
	}
	// Bob's change stream was told when he lost access.
	feed, err := changes.Visible(context.Background(), e.App.DB.R, bobP.UserID, false, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	if last := feed[len(feed)-1]; last.ID != it.ID || last.Action != "updated" {
		t.Fatalf("bob's last change %+v", last)
	}
	// Capture with an @mention also counts, and attachments follow the item.
	var at attachment
	e.Admin.MustDo(http.MethodPost, "/attachments/upload", map[string]any{"filename": "a.png",
		"content_base64": base64.StdEncoding.EncodeToString(testPNG(t, 8, 8))}, 201, &at)
	var cap item
	e.Admin.MustDo(http.MethodPost, "/items/capture", map[string]any{"text": "Buy flowers @bob", "attachment_ids": []string{at.ID}}, 201, &cap)
	bob.MustDo(http.MethodGet, "/items/"+cap.ID, nil, 200, nil)
	bob.MustDo(http.MethodGet, "/attachments/"+at.ID, nil, 200, nil)
	if len(fake.sent) != 2 {
		t.Fatalf("capture notified %v", fake.sent)
	}
	// Deleting the item tells bob too.
	e.Admin.MustDo(http.MethodDelete, "/items/"+cap.ID, nil, 204, nil)
	feed, _ = changes.Visible(context.Background(), e.App.DB.R, bobP.UserID, false, 0, 500)
	if last := feed[len(feed)-1]; last.ID != cap.ID || last.Action != "deleted" {
		t.Fatalf("bob's last change %+v", last)
	}
}

func TestMCPManagesPersonasAndReadsDeliveries(t *testing.T) {
	e, _ := webhookEnv(t)
	rcv := newReceiver(t)
	cs := mcpSession(t, e, e.CreateToken("assistant", false, auth.PermItemsRead, auth.PermItemsWrite, auth.PermAutomate))
	var p personT
	callTool(t, cs, "create_person", map[string]any{"body": map[string]any{"handle": "agent-bot", "url": rcv.URL}}, &p)
	if p.Kind != "webhook" || p.Secret != "" {
		t.Fatalf("created %+v", p)
	}
	// MCP never sees the signing secret (AUTH-04); the owner reads a new
	// one through the REST rotation.
	var rotated personT
	e.Admin.MustDo(http.MethodPost, "/people/"+p.ID+"/rotate-secret", nil, 200, &rotated)
	if !strings.HasPrefix(rotated.Secret, "whsec_") {
		t.Fatalf("rotated %+v", rotated)
	}
	p.Secret = rotated.Secret
	var it item
	callTool(t, cs, "capture", map[string]any{"body": map[string]any{"text": "Book a table @agent-bot"}}, &it)
	deliver(t, e)
	var page deliveryPage
	callTool(t, cs, "list_webhook_deliveries", map[string]any{"person": "agent-bot"}, &page)
	if len(page.Items) != 1 || page.Items[0].Status != "delivered" || page.Items[0].ItemID != it.ID {
		t.Fatalf("deliveries %+v", page.Items)
	}
	var d deliveryT
	callTool(t, cs, "get_webhook_delivery", map[string]any{"id": page.Items[0].ID}, &d)
	var env envelopeT
	if err := json.Unmarshal([]byte(d.Request.Body), &env); err != nil || env.Actor.Kind != "token" || env.Actor.Via != "mcp" {
		t.Fatalf("delivery body %s", d.Request.Body)
	}
	verifySignature(t, rcv.received()[0].Header.Get("Orbit-Signature"), rcv.received()[0].Body, p.Secret, e.Clock.Now())
	rr, err := cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: "orbit://people"})
	if err != nil || !strings.Contains(rr.Contents[0].Text, `"agent-bot"`) || strings.Contains(rr.Contents[0].Text, p.Secret) {
		t.Fatalf("people resource: %v", err)
	}
}
