// Package rules runs Pulse inbound rules: a rule subscribes to a Pulse subject
// filter and turns matching events into new or updated items for its owner.
//
// A rule is a subject filter, an optional `when` expression, an action
// (create_item or update_item) and a map of item field → expression, all
// expr-lang evaluated in a sandbox (expr.go) against the event. Expressions
// are compiled when a rule is saved (a compile error is a 422 with its
// position) and again, once per rule revision, by the consumer manager, which
// swaps the compiled rule set atomically.
//
// Every distinct subject filter of an enabled rule gets one durable Pulse
// consumer (manager.go). Delivery is at least once; processing is idempotent
// per rule and event id (process.go): items are created with a per-rule
// source_event_id, and every handled event is recorded in pulse_event_log,
// whose unique index rejects a second handling in the same transaction as
// the item write.
package rules

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/query"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Actions and target kinds.
const (
	ActionCreate = "create_item"
	ActionUpdate = "update_item"

	TargetItemID      = "item_id"
	TargetSourceEvent = "source_event_id"
	TargetLabel       = "label"
)

// FieldNames are the item fields a rule may set.
var FieldNames = []string{"title", "body", "status", "labels", "tags", "mentions", "due_at", "start_at", "end_at", "all_day", "place",
	"visibility", "triaged"}

// Events.
var (
	EvRuleCreated = events.Register(events.Kind{Entity: "pulse_rule", Action: "created", Version: 1,
		Trigger: "A Pulse inbound rule is created.", Example: RuleEvent{}})
	EvRuleUpdated = events.Register(events.Kind{Entity: "pulse_rule", Action: "updated", Version: 1,
		Trigger: "A Pulse inbound rule is changed (including enabled or disabled).", Example: RuleEvent{}})
	EvRuleDeleted = events.Register(events.Kind{Entity: "pulse_rule", Action: "deleted", Version: 1,
		Trigger: "A Pulse inbound rule is deleted.", Example: RuleEvent{}})
)

// RuleEvent is the payload of pulse_rule events (no expressions).
type RuleEvent struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
	Subject  string `json:"subject"`
	Action   string `json:"action" enum:"create_item,update_item"`
	Revision int64  `json:"revision"`
}

// Target finds the item an update_item rule changes.
type Target struct {
	By       string `json:"by" enum:"item_id,source_event_id,label" doc:"item_id: expr yields an item id; source_event_id: expr yields the id of the Pulse event that created the item; label: expr yields the value of label_key (a correlation key)."`
	Expr     string `json:"expr" minLength:"1" maxLength:"4096" doc:"Expression producing the id or label value."`
	LabelKey string `json:"label_key,omitempty" maxLength:"32" doc:"Label key holding the correlation value (by=label)."`
}

// RuleInput is the writable part of a rule.
type RuleInput struct {
	Name        string  `json:"name" minLength:"1" maxLength:"100"`
	Description string  `json:"description,omitempty" maxLength:"1000"`
	Enabled     *bool   `json:"enabled,omitempty" doc:"Defaults to true."`
	Subject     string  `json:"subject" minLength:"5" maxLength:"256" doc:"Pulse subject filter, e.g. evt.github.>; * and a final > are wildcards. Must not match Orbit's own evt.orbit.> events."`
	When        string  `json:"when,omitempty" maxLength:"4096" doc:"Boolean expression; the rule acts only when it is true. Empty means always."`
	Action      string  `json:"action" enum:"create_item,update_item"`
	Target      *Target `json:"target,omitempty" doc:"Required for update_item."`
	// FallbackCreate creates the item when an update_item rule finds no target.
	FallbackCreate bool              `json:"fallback_create,omitempty" doc:"update_item: create the item (needs a title field) when no target is found."`
	Fields         map[string]string `json:"fields" doc:"Item field -> expression: title, body, status, labels (map), tags (list), mentions (list), due_at, start_at, end_at (time, RFC 3339 or unix), all_day, place (text or {name, address, lat, lng}), visibility, triaged."`
}

// Rule is a stored rule.
type Rule struct {
	ID             string            `json:"id"`
	OwnerID        string            `json:"owner_id" doc:"Items are created and changed for this user."`
	Name           string            `json:"name"`
	Description    string            `json:"description"`
	Enabled        bool              `json:"enabled"`
	Subject        string            `json:"subject"`
	When           string            `json:"when"`
	Action         string            `json:"action" enum:"create_item,update_item"`
	Target         *Target           `json:"target,omitempty" doc:"Set for update_item."`
	FallbackCreate bool              `json:"fallback_create"`
	Fields         map[string]string `json:"fields"`
	DurableName    string            `json:"durable_name" doc:"Name of the durable consumer for this subject; the Pulse client needs a durable grant with this name on the subject."`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	Revision       int64             `json:"revision"`
}

// DurableName derives the durable consumer name for a filter: rules with the
// same filter share one consumer, and the name is stable across restarts.
func DurableName(filter string) string {
	h := sha256.Sum256([]byte(filter))
	return "orbit-rules-" + hex.EncodeToString(h[:6])
}

// ValidateSubject checks a rule's subject filter: a Pulse filter under evt.
// whose domain token is a literal other than orbit, so a rule can never
// consume Orbit's own events (a loop).
func ValidateSubject(f string) error {
	if len(f) > envelope.MaxSubjectLen {
		return domain.Invalid("subject", "must be at most %d characters", envelope.MaxSubjectLen)
	}
	if !strings.HasPrefix(f, envelope.SubjectPrefix) {
		return domain.Invalid("subject", "must start with evt.")
	}
	if err := envelope.ValidateFilter(f); err != nil {
		return domain.Invalid("subject", "must be a Pulse filter: tokens of a-z, 0-9, _ and -, or the wildcards * and a final >")
	}
	toks := strings.Split(f, ".")
	if toks[1] == "*" || toks[1] == ">" {
		return domain.Invalid("subject", "the second token must name a domain: a wildcard there would also match Orbit's own evt.orbit.> events")
	}
	if toks[1] == events.Domain {
		return domain.Invalid("subject", "must not match evt.orbit.>: Orbit does not consume its own events")
	}
	if toks[len(toks)-1] != ">" && len(toks) < envelope.MinTokens {
		return domain.Invalid("subject", "needs at least evt.<domain>.<entity>.<action>, or end in >")
	}
	return nil
}

// ---------- compiled rules ----------

// compiled is a rule with its expressions compiled.
type compiled struct {
	rule   Rule
	when   *Program // nil: always
	target *Program
	fields map[string]*Program
}

// ExprIssue is an expression problem with the field it belongs to.
type ExprIssue struct {
	Field string `json:"field"`
	ExprError
}

// compileRule compiles every expression of r and reports every problem.
func compileRule(r Rule) (*compiled, []ExprIssue) {
	c := &compiled{rule: r, fields: map[string]*Program{}}
	var issues []ExprIssue
	add := func(field string, e *ExprError) { issues = append(issues, ExprIssue{Field: field, ExprError: *e}) }
	if strings.TrimSpace(r.When) != "" {
		p, err := Compile(r.When, true)
		if err != nil {
			add("when", err)
		}
		c.when = p
	}
	if r.Target != nil {
		p, err := Compile(r.Target.Expr, false)
		if err != nil {
			add("target.expr", err)
		}
		c.target = p
	}
	for _, name := range sortedKeys(r.Fields) {
		p, err := Compile(r.Fields[name], false)
		if err != nil {
			add("fields."+name, err)
			continue
		}
		c.fields[name] = p
	}
	return c, issues
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// expressionError is the 422 for expressions that do not compile.
func expressionError(issues []ExprIssue) error {
	fields := make([]api.FieldError, len(issues))
	msgs := make([]string, len(issues))
	exprs := make([]api.ExpressionIssue, len(issues))
	for i, is := range issues {
		exprs[i] = api.ExpressionIssue{Field: is.Field, Position: is.Position, Line: is.Line, Column: is.Column, Message: is.Message}
		fields[i] = api.Field(is.Field, fmt.Sprintf("%s (at position %d)", is.Message, is.Position))
		msgs[i] = is.Field + ": " + is.Message
	}
	return api.Errorf(http.StatusUnprocessableEntity, "invalid_expression", "some expressions are invalid: "+strings.Join(msgs, "; ")).
		WithFields(fields...).WithExpressions(exprs).WithPosition(issues[0].Position)
}

// normalize trims and checks the structure of a rule (not its expressions).
func normalize(in *RuleInput) error {
	in.Name, in.Description, in.Subject = strings.TrimSpace(in.Name), strings.TrimSpace(in.Description), strings.TrimSpace(in.Subject)
	var v domain.Validator
	if in.Name == "" || len([]rune(in.Name)) > 100 {
		v.Add("name", "must be 1-100 characters")
	}
	if len([]rune(in.Description)) > 1000 {
		v.Add("description", "must be at most 1000 characters")
	}
	if err := ValidateSubject(in.Subject); err != nil {
		var ve domain.ValidationError
		if errors.As(err, &ve) {
			v.Add("subject", "%s", ve.Fields[0].Message)
		}
	}
	if in.Fields == nil {
		in.Fields = map[string]string{}
	}
	for k := range in.Fields {
		if !slices.Contains(FieldNames, k) {
			v.Add("fields", "%q is not a rule field; use one of %s", k, strings.Join(FieldNames, ", "))
		}
	}
	switch in.Action {
	case ActionCreate:
		if _, ok := in.Fields["title"]; !ok {
			v.Add("fields.title", "create_item needs a title expression")
		}
		if in.Target != nil {
			v.Add("target", "only update_item rules have a target")
		}
		if in.FallbackCreate {
			v.Add("fallback_create", "only update_item rules fall back to creating")
		}
	case ActionUpdate:
		if in.Target == nil {
			v.Add("target", "update_item needs a target: {by, expr}")
		} else {
			switch in.Target.By {
			case TargetItemID, TargetSourceEvent:
				in.Target.LabelKey = ""
			case TargetLabel:
				if !query.LabelKeyRE.MatchString(in.Target.LabelKey) {
					v.Add("target.label_key", "must be a label key: lowercase letters, digits and _, starting with a letter")
				}
			default:
				v.Add("target.by", "must be item_id, source_event_id or label")
			}
		}
		if len(in.Fields) == 0 {
			v.Add("fields", "update_item needs at least one field to change")
		}
		if _, ok := in.Fields["title"]; in.FallbackCreate && !ok {
			v.Add("fields.title", "fallback_create needs a title expression")
		}
	default:
		v.Add("action", "must be create_item or update_item")
	}
	return v.Err()
}

func ruleFromInput(in RuleInput) Rule {
	r := Rule{Name: in.Name, Description: in.Description, Enabled: in.Enabled == nil || *in.Enabled, Subject: in.Subject, When: strings.TrimSpace(in.When),
		Action: in.Action, Target: in.Target, FallbackCreate: in.FallbackCreate, Fields: in.Fields, DurableName: DurableName(in.Subject)}
	if r.Fields == nil {
		r.Fields = map[string]string{}
	}
	return r
}

// check validates a rule input fully: structure, then every expression.
func check(in *RuleInput) (Rule, error) {
	if err := normalize(in); err != nil {
		return Rule{}, err
	}
	r := ruleFromInput(*in)
	if _, issues := compileRule(r); len(issues) > 0 {
		return Rule{}, expressionError(issues)
	}
	return r, nil
}

// ---------- service ----------

// Service manages rules.
type Service struct {
	domain.Deps
	// OnChange is called after a rule change commits (the consumer manager
	// reconciles its consumers).
	OnChange func()
}

// New creates the service.
func New(d domain.Deps) *Service { return &Service{Deps: d} }

const ruleCols = `id, owner_id, name, description, enabled, subject, when_expr, action, target, fallback_create, fields, created_at, updated_at, revision`

func scanRule(sc store.Scanner) (Rule, error) {
	var r Rule
	var target, fields string
	var created, updated int64
	if err := sc.Scan(&r.ID, &r.OwnerID, &r.Name, &r.Description, &r.Enabled, &r.Subject, &r.When, &r.Action, &target, &r.FallbackCreate, &fields,
		&created, &updated, &r.Revision); err != nil {
		return r, err
	}
	if target != "" && target != "{}" {
		r.Target = &Target{}
		_ = json.Unmarshal([]byte(target), r.Target)
	}
	r.Fields = map[string]string{}
	_ = json.Unmarshal([]byte(fields), &r.Fields)
	r.DurableName = DurableName(r.Subject)
	r.CreatedAt, r.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	return r, nil
}

// ownerScope restricts queries to the caller's rules (the system sees all).
func ownerScope(ctx context.Context) (string, []any) {
	uid, all := domain.Viewer(ctx)
	if all {
		return "1", nil
	}
	return "owner_id = ?", []any{uid}
}

func (s *Service) get(ctx context.Context, q store.Execer, id string) (*Rule, error) {
	where, args := ownerScope(ctx)
	r, err := scanRule(q.QueryRowContext(ctx, `SELECT `+ruleCols+` FROM pulse_rules WHERE id = ? AND `+where, append([]any{id}, args...)...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("pulse rule")
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Get returns one of the caller's rules.
func (s *Service) Get(ctx context.Context, id string) (*Rule, error) { return s.get(ctx, s.DB.R, id) }

// List returns the caller's rules, oldest first.
func (s *Service) List(ctx context.Context) ([]Rule, error) {
	where, args := ownerScope(ctx)
	list, err := store.Query(ctx, s.DB.R, scanRule, `SELECT `+ruleCols+` FROM pulse_rules WHERE `+where+` ORDER BY created_at, id`, args...)
	if list == nil {
		list = []Rule{}
	}
	return list, err
}

// enabledRules returns every enabled rule (the consumer manager).
func enabledRules(ctx context.Context, q store.Execer) ([]Rule, error) {
	return store.Query(ctx, q, scanRule, `SELECT `+ruleCols+` FROM pulse_rules WHERE enabled = 1 ORDER BY created_at, id`)
}

func targetJSON(t *Target) string {
	if t == nil {
		return "{}"
	}
	b, _ := json.Marshal(t)
	return string(b)
}

func fieldsJSON(f map[string]string) string {
	b, _ := json.Marshal(f)
	return string(b)
}

func (s *Service) record(ctx context.Context, tx *store.Tx, now time.Time, kind events.Kind, action string, r Rule) error {
	if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindPulseRule, ID: r.ID, Action: action, OwnerID: r.OwnerID}); err != nil {
		return err
	}
	return s.Events.Append(ctx, tx, now, kind, r.ID, RuleEvent{ID: r.ID, Name: r.Name, Enabled: r.Enabled, Subject: r.Subject, Action: r.Action,
		Revision: r.Revision})
}

func (s *Service) changed() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

// Create adds a rule owned by the caller.
func (s *Service) Create(ctx context.Context, in RuleInput) (*Rule, error) {
	p := auth.FromContext(ctx)
	if p.Kind != auth.KindUser && p.Kind != auth.KindToken {
		return nil, domain.Invalid("owner", "rules belong to a user: create them with a session or an API token")
	}
	r, err := check(&in)
	if err != nil {
		return nil, err
	}
	err = s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		r.ID, r.OwnerID, r.Revision = ids.NewAt(ids.Rule, now), p.UserID, 1
		if _, err := tx.ExecContext(ctx, `INSERT INTO pulse_rules(id, owner_id, name, description, enabled, subject, when_expr, action, target,
			fallback_create, fields, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.OwnerID, r.Name, r.Description, r.Enabled, r.Subject, r.When, r.Action, targetJSON(r.Target), r.FallbackCreate, fieldsJSON(r.Fields),
			domain.MS(now), domain.MS(now)); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "pulse_rule.create", "pulse_rule", r.ID, map[string]any{"name": r.Name, "subject": r.Subject,
			"action": r.Action, "enabled": r.Enabled}); err != nil {
			return err
		}
		return s.record(ctx, tx, now, EvRuleCreated, changes.Created, r)
	})
	if err != nil {
		return nil, err
	}
	s.changed()
	return s.Get(ctx, r.ID)
}

// Update replaces a rule (PUT semantics). rev 0 skips the revision check.
func (s *Service) Update(ctx context.Context, id string, rev int64, in RuleInput) (*Rule, error) {
	r, err := check(&in)
	if err != nil {
		return nil, err
	}
	err = s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		r.ID, r.OwnerID, r.Revision = cur.ID, cur.OwnerID, cur.Revision+1
		if _, err := tx.ExecContext(ctx, `UPDATE pulse_rules SET name = ?, description = ?, enabled = ?, subject = ?, when_expr = ?, action = ?,
			target = ?, fallback_create = ?, fields = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
			r.Name, r.Description, r.Enabled, r.Subject, r.When, r.Action, targetJSON(r.Target), r.FallbackCreate, fieldsJSON(r.Fields),
			domain.MS(now), id); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "pulse_rule.update", "pulse_rule", id, map[string]any{"name": r.Name, "subject": r.Subject,
			"action": r.Action, "enabled": r.Enabled}); err != nil {
			return err
		}
		return s.record(ctx, tx, now, EvRuleUpdated, changes.Updated, r)
	})
	if err != nil {
		return nil, err
	}
	s.changed()
	return s.Get(ctx, id)
}

// Delete removes a rule. Its event log rows stay until pruned.
func (s *Service) Delete(ctx context.Context, id string, rev int64) error {
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM pulse_rules WHERE id = ?`, id); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "pulse_rule.delete", "pulse_rule", id, map[string]any{"name": cur.Name}); err != nil {
			return err
		}
		return s.record(ctx, tx, now, EvRuleDeleted, changes.Deleted, *cur)
	})
	if err == nil {
		s.changed()
	}
	return err
}
