package acceptance_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/pulsetest"
	"github.com/aurimasniekis/go-orbit/internal/rules"
)

const pulseClient = "orbit0001"

type pulseRule struct {
	ID          string            `json:"id"`
	Subject     string            `json:"subject"`
	Enabled     bool              `json:"enabled"`
	DurableName string            `json:"durable_name"`
	Fields      map[string]string `json:"fields"`
	Revision    int64             `json:"revision"`
}

type pulseLog struct {
	Items []struct {
		ID      string `json:"id"`
		RuleID  string `json:"rule_id"`
		EventID string `json:"event_id"`
		Outcome string `json:"outcome"`
		Action  string `json:"action"`
		ItemID  string `json:"item_id"`
		Error   string `json:"error"`
	} `json:"items"`
}

// rulesEnv starts Orbit connected to an embedded Pulse whose client holds
// publish:evt.orbit.> and a durable grant for each filter.
func rulesEnv(t *testing.T, srv *pulsetest.Server, filters []string, cfg ...func(*config.Config)) *apptest.Env {
	t.Helper()
	g := pulsetest.Grants{Publish: []string{"evt.orbit.>"}}
	for _, f := range filters {
		g.Durables = append(g.Durables, pulsetest.Durable{Name: rules.DurableName(f), Filter: f})
	}
	creds := srv.CredsFile(pulseClient, g)
	return start(t, apptest.WithConfig(func(c *config.Config) {
		c.Events.Pulse = config.Pulse{Enabled: true, URL: srv.URL, CredsFile: creds, Source: "orbit-test", PollInterval: time.Hour,
			MaxAttempts: 3, Retention: time.Hour, LogKeep: 1000, LogPayload: 16 << 10}
		for _, f := range cfg {
			f(c)
		}
	}))
}

func reconcile(t *testing.T, e *apptest.Env) {
	t.Helper()
	if err := e.App.RunJob(t.Context(), "pulse.rules.reconcile"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func pulseEvents(t *testing.T, c *apptest.Client, q string) pulseLog {
	t.Helper()
	var l pulseLog
	c.MustDo(http.MethodGet, "/pulse/events?"+q, nil, 200, &l)
	return l
}

func waitOutcomes(t *testing.T, c *apptest.Client, q string, n int) pulseLog {
	t.Helper()
	var l pulseLog
	eventually(t, q, func() bool { l = pulseEvents(t, c, q); return len(l.Items) >= n })
	return l
}

// republishUntil publishes before every check until the query matches an outcome, so the test does not
// depend on when the bus stops treating the event id as a duplicate.
func republishUntil(t *testing.T, c *apptest.Client, q string, publish func()) pulseLog {
	t.Helper()
	var l pulseLog
	eventually(t, q, func() bool { publish(); l = pulseEvents(t, c, q); return len(l.Items) >= 1 })
	return l
}

var githubRule = map[string]any{
	"name": "Review requests", "subject": "evt.github.pr.>", "action": "create_item",
	"when": `type == "github.pr.review_requested.v1" && payload.requested_reviewer == "me"`,
	"fields": map[string]string{
		"title":  `"Review: " + payload.pull_request.title`,
		"body":   `payload.pull_request.html_url`,
		"labels": `{"source": "github", "repo": slug(payload.repository), "url": payload.pull_request.html_url}`,
		"tags":   `["review"]`,
		"due_at": `time + duration("24h")`,
	},
}

func prPayload(title string) map[string]any {
	return map[string]any{"requested_reviewer": "me", "repository": "Owner/Repo", "pull_request": map[string]any{"title": title,
		"html_url": "https://github.example/owner/repo/pull/7"}}
}

func TestPulseRuleValidation(t *testing.T) {
	e := start(t)
	for _, tc := range []struct {
		name    string
		patch   map[string]any
		code    string
		problem string
	}{
		{"not under evt", map[string]any{"subject": "foo.bar.baz.qux"}, "validation_failed", "evt."},
		{"own events", map[string]any{"subject": "evt.orbit.item.>"}, "validation_failed", "evt.orbit"},
		{"wildcard domain", map[string]any{"subject": "evt.*.item.created"}, "validation_failed", "domain"},
		{"everything", map[string]any{"subject": "evt.>"}, "validation_failed", "domain"},
		{"bad token", map[string]any{"subject": "evt.GitHub.>"}, "validation_failed", "filter"},
		{"unknown field", map[string]any{"fields": map[string]string{"title": `"x"`, "owner": `"y"`}}, "validation_failed", "owner"},
		{"no title", map[string]any{"fields": map[string]string{"body": `"x"`}}, "validation_failed", "title"},
		{"update without target", map[string]any{"action": "update_item"}, "validation_failed", "target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{}
			for k, v := range githubRule {
				body[k] = v
			}
			for k, v := range tc.patch {
				body[k] = v
			}
			r := e.Admin.Do(http.MethodPost, "/pulse/rules", body)
			if r.Status != 422 || r.Code != tc.code || !strings.Contains(string(r.Body), tc.problem) {
				t.Fatalf("%d %s %s", r.Status, r.Code, r.Body)
			}
		})
	}

	// A compile error names the field and the position.
	body := map[string]any{"name": "x", "subject": "evt.github.>", "action": "create_item",
		"when": `payload.x ==`, "fields": map[string]string{"title": `"ok"`, "labels": `{"a": nope}`}}
	r := e.Admin.Do(http.MethodPost, "/pulse/rules", body)
	var env struct {
		Position    int `json:"position"`
		Expressions []struct {
			Field    string `json:"field"`
			Message  string `json:"message"`
			Position int    `json:"position"`
		} `json:"expressions"`
	}
	_ = json.Unmarshal(r.Body, &env)
	ex := env.Expressions
	if r.Status != 422 || r.Code != "invalid_expression" || env.Position != 12 || len(ex) != 2 || ex[0].Field != "when" || ex[0].Position != 12 ||
		ex[1].Field != "fields.labels" || ex[1].Position != 6 || !strings.Contains(ex[1].Message, "nope") {
		t.Fatalf("compile errors: %d %s", r.Status, r.Body)
	}

	// Rules need automations.manage.
	member := e.NewMember("bob")
	if r := member.Do(http.MethodGet, "/pulse/rules", nil); r.Status != 403 {
		t.Fatalf("member listed rules: %d", r.Status)
	}
	tok := e.CreateToken("items", false, auth.PermItemsRead, auth.PermItemsWrite)
	if r := e.WithToken(tok).Do(http.MethodPost, "/pulse/rules", githubRule); r.Status != 403 {
		t.Fatalf("token without automations.manage created a rule: %d", r.Status)
	}
}

func TestPulseRulesWorkWhileDisabled(t *testing.T) {
	e := start(t)
	var rl pulseRule
	r := e.Admin.MustDo(http.MethodPost, "/pulse/rules", githubRule, 201, &rl)
	if r.Header.Get("ETag") != `"r1"` || rl.DurableName != rules.DurableName("evt.github.pr.>") || !rl.Enabled {
		t.Fatalf("created %s", r.Body)
	}
	reconcile(t, e)
	var st struct {
		Enabled   bool   `json:"enabled"`
		State     string `json:"state"`
		Connected bool   `json:"connected"`
		Consumers []any  `json:"consumers"`
		Rules     struct {
			Total, Enabled int
		} `json:"rules"`
	}
	e.Admin.MustDo(http.MethodGet, "/pulse/status", nil, 200, &st)
	if st.Enabled || st.State != "not_connected" || st.Connected || len(st.Consumers) != 0 || st.Rules.Total != 1 || st.Rules.Enabled != 1 {
		t.Fatalf("status %+v", st)
	}
	// Dry run still works.
	var dr struct {
		Outcome string `json:"outcome"`
	}
	e.Admin.MustDo(http.MethodPost, "/pulse/rules/dry-run", map[string]any{"rule_id": rl.ID, "event": map[string]any{
		"subject": "evt.github.pr.review_requested", "type": "github.pr.review_requested.v1", "payload": prPayload("Docs")}}, 200, &dr)
	if dr.Outcome != "would_create" {
		t.Fatalf("dry run %+v", dr)
	}
	// PUT needs If-Match; delete works.
	if r := e.Admin.Do(http.MethodPut, "/pulse/rules/"+rl.ID, githubRule); r.Status != 428 {
		t.Fatalf("put without If-Match: %d", r.Status)
	}
	e.Admin.MustDo(http.MethodPut, "/pulse/rules/"+rl.ID, githubRule, 200, &rl, "If-Match", `"r1"`)
	if r := e.Admin.Do(http.MethodPut, "/pulse/rules/"+rl.ID, githubRule, "If-Match", `"r1"`); r.Status != 412 {
		t.Fatalf("stale put: %d", r.Status)
	}
	e.Admin.MustDo(http.MethodDelete, "/pulse/rules/"+rl.ID, nil, 204, nil)
	// Audit ids of one millisecond are in creation order: newest first.
	var acts []string
	for _, a := range e.AuditActions() {
		if strings.HasPrefix(a, "pulse_rule.") {
			acts = append(acts, a)
		}
	}
	if got := strings.Join(acts, ","); got != "pulse_rule.delete:success,pulse_rule.update:success,pulse_rule.create:success" {
		t.Fatalf("audit %s", got)
	}
}

func TestPulseRuleCreatesItemsEndToEnd(t *testing.T) {
	srv := pulsetest.Start(t)
	e := rulesEnv(t, srv, []string{"evt.github.pr.>"})
	var rl pulseRule
	e.Admin.MustDo(http.MethodPost, "/pulse/rules", githubRule, 201, &rl)
	reconcile(t, e)

	var st struct {
		State     string `json:"state"`
		Server    string `json:"server"`
		Consumers []struct {
			Filter      string  `json:"filter"`
			DurableName string  `json:"durable_name"`
			Running     bool    `json:"running"`
			Pending     *uint64 `json:"pending"`
		} `json:"consumers"`
	}
	r := e.Admin.MustDo(http.MethodGet, "/pulse/status", nil, 200, &st)
	if st.State != "connected" || st.Server != "127.0.0.1" || len(st.Consumers) != 1 || !st.Consumers[0].Running || st.Consumers[0].Pending == nil ||
		st.Consumers[0].DurableName != rl.DurableName {
		t.Fatalf("status %s", r.Body)
	}
	if strings.Contains(string(r.Body), pulseClient) || strings.Contains(string(r.Body), ".creds") {
		t.Fatalf("status leaks the client id or creds path: %s", r.Body)
	}

	w := openWatch(t, e.Admin)
	if ev := w.next(); ev.Event != "position" {
		t.Fatalf("first event %+v", ev)
	}
	srv.Publish("evt.github.pr.review_requested", "01JEVT0000000000000000000A", "github.pr.review_requested.v1", "pulse-github", prPayload("Fix login"))
	l := waitOutcomes(t, e.Admin, "rule_id="+rl.ID, 1)
	if l.Items[0].Outcome != "matched" || l.Items[0].Action != "created" || l.Items[0].ItemID == "" {
		t.Fatalf("log %+v", l.Items)
	}
	// The log row reached the live stream.
	sawLog := false
	for range 6 {
		ev := w.next()
		if strings.Contains(ev.Data, `"type":"pulse_event"`) && strings.Contains(ev.Data, l.Items[0].ID) {
			sawLog = true
			break
		}
	}
	if !sawLog {
		t.Fatal("no pulse_event change on /watch")
	}
	var it struct {
		Title         string            `json:"title"`
		BodyMD        string            `json:"body_md"`
		Source        string            `json:"source"`
		SourceEventID string            `json:"source_event_id"`
		SourceMeta    map[string]any    `json:"source_meta"`
		TriagedAt     *time.Time        `json:"triaged_at"`
		DueAt         *time.Time        `json:"due_at"`
		Labels        map[string]string `json:"labels"`
		Tags          []string          `json:"tags"`
		OwnerID       string            `json:"owner_id"`
	}
	e.Admin.MustDo(http.MethodGet, "/items/"+l.Items[0].ItemID, nil, 200, &it)
	if it.Title != "Review: Fix login" || it.Source != "pulse" || it.TriagedAt != nil || it.DueAt == nil || it.Labels["source"] != "github" ||
		it.Labels["repo"] != "owner-repo" || it.Labels["url"] != "https://github.example/owner/repo/pull/7" || len(it.Tags) != 1 ||
		it.SourceEventID != "pulse:"+rl.ID+":01JEVT0000000000000000000A" || it.SourceMeta["event_id"] != "01JEVT0000000000000000000A" {
		t.Fatalf("item %+v", it)
	}
	// The item is the rule owner's and its creation is audited for them via pulse.
	var via, actor string
	_ = e.App.DB.R.QueryRow(`SELECT via, actor_id FROM audit_log WHERE action = 'item.create' AND target_id = ?`, l.Items[0].ItemID).Scan(&via, &actor)
	if via != "pulse" || actor != it.OwnerID {
		t.Fatalf("audit via=%s actor=%s owner=%s", via, actor, it.OwnerID)
	}

	// when=false is logged as skipped.
	other := prPayload("Not mine")
	other["requested_reviewer"] = "someone"
	srv.Publish("evt.github.pr.review_requested", "01JEVT0000000000000000000B", "github.pr.review_requested.v1", "pulse-github", other)
	l = waitOutcomes(t, e.Admin, "outcome=skipped", 1)
	if l.Items[0].EventID != "01JEVT0000000000000000000B" {
		t.Fatalf("skipped %+v", l.Items)
	}

	// A field that fails is a terminal error: logged once, not redelivered.
	bad := prPayload("Bad")
	bad["pull_request"] = "not an object"
	srv.Publish("evt.github.pr.review_requested", "01JEVT0000000000000000000C", "github.pr.review_requested.v1", "pulse-github", bad)
	l = waitOutcomes(t, e.Admin, "outcome=error", 1)
	if !strings.Contains(l.Items[0].Error, "fields.") {
		t.Fatalf("error %+v", l.Items)
	}
	time.Sleep(1500 * time.Millisecond) // a nak would redeliver after 1 s
	if n := len(pulseEvents(t, e.Admin, "outcome=error").Items); n != 1 {
		t.Fatalf("terminal error handled %d times", n)
	}
	cons, err := srv.JS().Consumer(t.Context(), pulsetest.Stream, pulseClient+"_"+rl.DurableName)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := cons.Info(t.Context())
	if info.NumAckPending != 0 || info.NumPending != 0 {
		t.Fatalf("consumer pending %d ack pending %d", info.NumPending, info.NumAckPending)
	}

	// Only one item was created.
	var n int
	_ = e.App.DB.R.QueryRow(`SELECT count(*) FROM items WHERE source = 'pulse'`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d pulse items", n)
	}
	// The log keeps the newest log_keep rows.
	e.App.Svc.Pulse.Log.Keep = 2
	if err := e.App.RunJob(t.Context(), "pulse.log.prune"); err != nil {
		t.Fatal(err)
	}
	if l := pulseEvents(t, e.Admin, ""); len(l.Items) != 2 || l.Items[0].EventID != "01JEVT0000000000000000000C" {
		t.Fatalf("after prune %+v", l.Items)
	}
}

func TestPulseRedeliveryDoesNotDuplicate(t *testing.T) {
	srv := pulsetest.StartWithWindow(t, 200*time.Millisecond)
	e := rulesEnv(t, srv, []string{"evt.github.pr.>"})
	var rl pulseRule
	e.Admin.MustDo(http.MethodPost, "/pulse/rules", githubRule, 201, &rl)
	reconcile(t, e)
	const id = "01JEVT00000000000000000REDL"
	srv.Publish("evt.github.pr.review_requested", id, "github.pr.review_requested.v1", "pulse-github", prPayload("Once"))
	waitOutcomes(t, e.Admin, "outcome=matched", 1)
	// The bus drops a publish inside its duplicate window and its expiry is not exact under load, so
	// republish until the same event id is accepted and delivered again.
	l := republishUntil(t, e.Admin, "outcome=duplicate", func() {
		srv.Publish("evt.github.pr.review_requested", id, "github.pr.review_requested.v1", "pulse-github", prPayload("Once"))
	})
	if l.Items[0].EventID != id {
		t.Fatalf("duplicate %+v", l.Items)
	}
	var n int
	_ = e.App.DB.R.QueryRow(`SELECT count(*) FROM items WHERE source = 'pulse'`).Scan(&n)
	if n != 1 {
		t.Fatalf("redelivery created %d items", n)
	}
}

func TestPulseUpdateRuleByCorrelationLabel(t *testing.T) {
	srv := pulsetest.StartWithWindow(t, 200*time.Millisecond)
	e := rulesEnv(t, srv, []string{"evt.shop.package.shipped", "evt.shop.package.delivered"})
	var shipped, delivered pulseRule
	e.Admin.MustDo(http.MethodPost, "/pulse/rules", map[string]any{"name": "Shipped", "subject": "evt.shop.package.shipped", "action": "create_item",
		"fields": map[string]string{"title": `"Package: " + payload.item`, "labels": `{"tracking": payload.tracking}`}}, 201, &shipped)
	e.Admin.MustDo(http.MethodPost, "/pulse/rules", map[string]any{"name": "Delivered", "subject": "evt.shop.package.delivered",
		"action": "update_item", "target": map[string]any{"by": "label", "label_key": "tracking", "expr": "payload.tracking"},
		"fields": map[string]string{"status": `"done"`, "tags": `["delivered"]`, "triaged": "true"}}, 201, &delivered)
	reconcile(t, e)

	// Not found and no fallback: skipped.
	srv.Publish("evt.shop.package.delivered", "01JEVT00000000000000000D00", "shop.package.delivered.v1", "shop", map[string]any{"tracking": "ZZZ"})
	l := waitOutcomes(t, e.Admin, "rule_id="+delivered.ID, 1)
	if l.Items[0].Outcome != "skipped" || !strings.Contains(l.Items[0].Error, "no item") {
		t.Fatalf("missing target %+v", l.Items)
	}

	srv.Publish("evt.shop.package.shipped", "01JEVT00000000000000000S01", "shop.package.shipped.v1", "shop", map[string]any{"tracking": "1Z9", "item": "Boots"})
	l = waitOutcomes(t, e.Admin, "rule_id="+shipped.ID, 1)
	itemID := l.Items[0].ItemID
	srv.Publish("evt.shop.package.delivered", "01JEVT00000000000000000D01", "shop.package.delivered.v1", "shop", map[string]any{"tracking": "1Z9"})
	l = waitOutcomes(t, e.Admin, "rule_id="+delivered.ID+"&outcome=matched", 1)
	if l.Items[0].ItemID != itemID || l.Items[0].Action != "updated" {
		t.Fatalf("update %+v", l.Items)
	}
	var it struct {
		Status    string     `json:"status"`
		Tags      []string   `json:"tags"`
		TriagedAt *time.Time `json:"triaged_at"`
		Revision  int64      `json:"revision"`
	}
	e.Admin.MustDo(http.MethodGet, "/items/"+itemID, nil, 200, &it)
	if it.Status != "done" || len(it.Tags) != 1 || it.TriagedAt == nil {
		t.Fatalf("updated item %+v", it)
	}
	// Redelivery of the update is a duplicate and leaves the item alone.
	republishUntil(t, e.Admin, "rule_id="+delivered.ID+"&outcome=duplicate", func() {
		srv.Publish("evt.shop.package.delivered", "01JEVT00000000000000000D01", "shop.package.delivered.v1", "shop", map[string]any{"tracking": "1Z9"})
	})
	rev := it.Revision
	e.Admin.MustDo(http.MethodGet, "/items/"+itemID, nil, 200, &it)
	if it.Revision != rev {
		t.Fatalf("duplicate changed the item: r%d -> r%d", rev, it.Revision)
	}
}

func TestPulseConsumersFollowRuleChanges(t *testing.T) {
	srv := pulsetest.Start(t)
	e := rulesEnv(t, srv, []string{"evt.github.pr.>", "evt.github.issue.>"})
	consumerExists := func(filter string) bool {
		_, err := srv.JS().Consumer(t.Context(), pulsetest.Stream, pulseClient+"_"+rules.DurableName(filter))
		if err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
	var rl pulseRule
	e.Admin.MustDo(http.MethodPost, "/pulse/rules", githubRule, 201, &rl)
	// A second rule on the same filter shares the consumer.
	var twin pulseRule
	e.Admin.MustDo(http.MethodPost, "/pulse/rules", githubRule, 201, &twin)
	reconcile(t, e)
	if !consumerExists("evt.github.pr.>") {
		t.Fatal("no consumer for an enabled rule")
	}
	stream, err := srv.JS().Stream(t.Context(), pulsetest.Stream)
	if err != nil {
		t.Fatal(err)
	}
	names := stream.ConsumerNames(t.Context())
	count := 0
	for range names.Name() {
		count++
	}
	if count != 1 {
		t.Fatalf("%d consumers for one filter", count)
	}

	disabled := map[string]any{}
	for k, v := range githubRule {
		disabled[k] = v
	}
	disabled["enabled"] = false
	e.Admin.MustDo(http.MethodPut, "/pulse/rules/"+rl.ID, disabled, 200, nil, "If-Match", "*")
	reconcile(t, e)
	if !consumerExists("evt.github.pr.>") {
		t.Fatal("consumer removed while another enabled rule uses it")
	}
	e.Admin.MustDo(http.MethodDelete, "/pulse/rules/"+twin.ID, nil, 204, nil)
	reconcile(t, e)
	if consumerExists("evt.github.pr.>") {
		t.Fatal("consumer kept without enabled rules")
	}
	e.Admin.MustDo(http.MethodPut, "/pulse/rules/"+rl.ID, githubRule, 200, nil, "If-Match", "*")
	reconcile(t, e)
	if !consumerExists("evt.github.pr.>") {
		t.Fatal("consumer not recreated on enable")
	}
	moved := map[string]any{}
	for k, v := range githubRule {
		moved[k] = v
	}
	moved["subject"] = "evt.github.issue.>"
	e.Admin.MustDo(http.MethodPut, "/pulse/rules/"+rl.ID, moved, 200, nil, "If-Match", "*")
	reconcile(t, e)
	if consumerExists("evt.github.pr.>") || !consumerExists("evt.github.issue.>") {
		t.Fatal("filter change did not move the consumer")
	}
}

func TestPulseConsumerFailsClosedWithoutGrant(t *testing.T) {
	srv := pulsetest.Start(t)
	e := rulesEnv(t, srv, nil) // no durable grants
	e.App.Svc.Pulse.Manager.SubscribeTimeout = time.Second
	e.Admin.MustDo(http.MethodPost, "/pulse/rules", githubRule, 201, nil)
	if err := e.App.RunJob(t.Context(), "pulse.rules.reconcile"); err == nil {
		t.Fatal("subscribing without a grant succeeded")
	}
	var st struct {
		LastError string `json:"last_error"`
		Consumers []struct {
			Running bool   `json:"running"`
			Error   string `json:"error"`
		} `json:"consumers"`
	}
	r := e.Admin.MustDo(http.MethodGet, "/pulse/status", nil, 200, &st)
	if len(st.Consumers) != 1 || st.Consumers[0].Running || st.Consumers[0].Error == "" || st.LastError == "" {
		t.Fatalf("status %s", r.Body)
	}
	if strings.Contains(string(r.Body), pulseClient) || strings.Contains(string(r.Body), "$JS") {
		t.Fatalf("status leaks internals: %s", r.Body)
	}
}

func TestPulseDryRun(t *testing.T) {
	srv := pulsetest.Start(t)
	e := rulesEnv(t, srv, []string{"evt.github.pr.>"})
	type result struct {
		SubjectMatch bool  `json:"subject_match"`
		When         *bool `json:"when"`
		Fields       map[string]struct {
			Value any `json:"value"`
			Error *struct {
				Message  string `json:"message"`
				Position int    `json:"position"`
			} `json:"error"`
		} `json:"fields"`
		Outcome string `json:"outcome"`
		Item    *struct {
			Title   string            `json:"title"`
			Labels  map[string]string `json:"labels"`
			Triaged bool              `json:"triaged"`
			Source  string            `json:"source"`
		} `json:"item"`
		Expressions []struct {
			Field    string `json:"field"`
			Position int    `json:"position"`
		} `json:"expressions"`
	}
	event := map[string]any{"subject": "evt.github.pr.review_requested", "type": "github.pr.review_requested.v1", "payload": prPayload("Docs")}
	var res result
	e.Admin.MustDo(http.MethodPost, "/pulse/rules/dry-run", map[string]any{"rule": githubRule, "event": event}, 200, &res)
	if !res.SubjectMatch || res.When == nil || !*res.When || res.Outcome != "would_create" || res.Item == nil || res.Item.Title != "Review: Docs" ||
		res.Item.Labels["source"] != "github" || res.Item.Triaged || res.Item.Source != "pulse" || res.Fields["title"].Value != "Review: Docs" {
		t.Fatalf("dry run %+v", res)
	}
	// Per-field errors with positions; nothing is written.
	draft := map[string]any{"name": "x", "subject": "evt.github.>", "action": "create_item",
		"fields": map[string]string{"title": `payload.nope.deeper`, "tags": `["ok"`, "due_at": `"tomorrow-ish"`}}
	res = result{}
	e.Admin.MustDo(http.MethodPost, "/pulse/rules/dry-run", map[string]any{"rule": draft, "event": event}, 200, &res)
	if res.Outcome != "error" || res.Fields["title"].Error == nil || res.Fields["tags"].Error == nil || res.Fields["due_at"].Error == nil ||
		len(res.Expressions) != 1 || res.Expressions[0].Field != "fields.tags" || res.Expressions[0].Position != 5 {
		t.Fatalf("dry run errors %+v", res)
	}
	// A subject that does not match.
	res = result{}
	other := map[string]any{"subject": "evt.gitlab.mr.opened", "payload": prPayload("x")}
	e.Admin.MustDo(http.MethodPost, "/pulse/rules/dry-run", map[string]any{"rule": githubRule, "event": other}, 200, &res)
	if res.SubjectMatch || res.Outcome != "no_match" {
		t.Fatalf("no match %+v", res)
	}
	var n int
	_ = e.App.DB.R.QueryRow(`SELECT (SELECT count(*) FROM items) + (SELECT count(*) FROM pulse_event_log) + (SELECT count(*) FROM pulse_rules)`).Scan(&n)
	if n != 0 {
		t.Fatalf("dry run wrote %d rows", n)
	}

	// From the event log, with a saved rule.
	var rl pulseRule
	e.Admin.MustDo(http.MethodPost, "/pulse/rules", githubRule, 201, &rl)
	reconcile(t, e)
	srv.Publish("evt.github.pr.review_requested", "01JEVT00000000000000000DRY", "github.pr.review_requested.v1", "pulse-github", prPayload("Logged"))
	l := waitOutcomes(t, e.Admin, "rule_id="+rl.ID, 1)
	var fromLog struct {
		Outcome        string `json:"outcome"`
		AlreadyHandled bool   `json:"already_handled"`
		Item           struct {
			Title string `json:"title"`
		} `json:"item"`
	}
	e.Admin.MustDo(http.MethodPost, "/pulse/rules/dry-run", map[string]any{"rule_id": rl.ID, "event_log_id": l.Items[0].ID}, 200, &fromLog)
	if fromLog.Outcome != "would_create" || !fromLog.AlreadyHandled || fromLog.Item.Title != "Review: Logged" {
		t.Fatalf("dry run from log %+v", fromLog)
	}
	var detail struct {
		Payload string `json:"payload"`
		Subject string `json:"subject"`
	}
	e.Admin.MustDo(http.MethodGet, "/pulse/events/"+url.PathEscape(l.Items[0].ID), nil, 200, &detail)
	if !strings.Contains(detail.Payload, "Logged") || detail.Subject != "evt.github.pr.review_requested" {
		t.Fatalf("log detail %+v", detail)
	}
}

func TestItemEventsIncludeBodyWhenConfigured(t *testing.T) {
	sink := &recordingSink{}
	e := start(t, apptest.WithConfig(func(c *config.Config) {
		c.Events.Pulse = config.Pulse{Enabled: true, URL: "tls://pulse.invalid:4222", CredsFile: "/nonexistent.creds", Source: "orbit-test",
			PollInterval: time.Hour, MaxAttempts: 3, Retention: time.Hour, IncludeBody: true, LogKeep: 10}
	}))
	e.App.PulseSink = sink
	createItem(t, e.Admin, map[string]any{"title": "Notes", "body_md": "the notes"})
	if _, err := e.App.Publisher.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	found := false
	for i, ty := range sink.types {
		if strings.HasPrefix(ty, "orbit.item.created.v1 ") {
			var p map[string]any
			_ = json.Unmarshal(sink.data[i], &p)
			found = p["body_md"] == "the notes"
		}
	}
	if !found {
		t.Fatalf("body not included: %v", sink.types)
	}
}
