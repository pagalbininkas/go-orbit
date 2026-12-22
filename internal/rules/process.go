package rules

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-pulse/pkg/pulse"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/items"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Event is a received Pulse event.
type Event struct {
	Subject string
	ID      string
	Type    string
	Source  string
	Time    time.Time
	Data    []byte
}

// FromPulse converts a delivered event. An event without an id (a raw NATS
// publish) is keyed by its stream position, which is unique and stable
// across redeliveries.
func FromPulse(e pulse.Event) Event {
	ev := Event{Subject: e.Subject, ID: e.ID, Type: e.Type, Source: e.Source, Time: e.Time.UTC(), Data: e.Data}
	if ev.Time.IsZero() {
		ev.Time = e.StreamTime.UTC()
	}
	if ev.ID == "" {
		ev.ID = fmt.Sprintf("%s-%d", strings.ToLower(e.Stream), e.Sequence)
	}
	return ev
}

// NewEnv builds the expression environment for an event: the body parsed as
// JSON, or its text when it is not JSON.
func NewEnv(e Event) Env {
	var payload any
	if len(e.Data) > 0 {
		if json.Valid(e.Data) {
			_ = json.Unmarshal(e.Data, &payload)
		} else if utf8.Valid(e.Data) {
			payload = string(e.Data)
		}
	}
	return Env{Subject: e.Subject, Tokens: strings.Split(e.Subject, "."), Type: e.Type, Source: e.Source, ID: e.ID, Time: e.Time, Payload: payload}
}

// SourceEventID is the idempotency key of an item a rule created from an
// event: unique per rule, so two rules may each create an item from the same
// event, and a redelivery creates nothing.
func SourceEventID(ruleID, eventID string) string { return "pulse:" + ruleID + ":" + eventID }

// permanentError is a failure that redelivery cannot fix (an expression or
// validation error). It has been logged as outcome error.
type permanentError struct{ msg string }

func (e *permanentError) Error() string { return e.msg }

// Processor applies rules to events.
type Processor struct {
	Deps   domain.Deps
	Items  *items.Service
	Log    *Log
	Logger *slog.Logger
}

// Handle runs every rule of one consumer for one event. It returns nil when
// every rule handled it, pulse.Terminal when a rule failed permanently (the
// failure is logged; redelivery would fail again), and any other error when a
// transient failure (database, busy evaluator) needs a redelivery; rules that
// already handled the event then record a duplicate.
func (p *Processor) Handle(ctx context.Context, list []*compiled, ev Event) error {
	env := NewEnv(ev)
	var permanent error
	for _, c := range list {
		err := p.apply(ctx, c, ev, env)
		var pe *permanentError
		switch {
		case err == nil:
		case errors.As(err, &pe):
			if permanent == nil {
				permanent = err
			}
		default:
			p.Logger.WarnContext(ctx, "pulse.rule_retry", "rule_id", c.rule.ID, "event_id", ev.ID, "err", err)
			return err
		}
	}
	if permanent != nil {
		return pulse.Terminal(permanent)
	}
	return nil
}

// owner returns the principal a rule acts as: its owner, as long as the owner
// exists, is enabled and may still manage automations.
func owner(ctx context.Context, q store.Execer, id string) (*auth.Principal, bool, error) {
	var username, role string
	var disabled sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT username, role, disabled_at FROM users WHERE id = ?`, id).Scan(&username, &role, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	perms := auth.RolePermissions(auth.Role(role))
	if disabled.Valid || !slices.Contains(perms, auth.PermAutomate) {
		return nil, false, nil
	}
	set := map[auth.Permission]bool{}
	for _, pm := range perms {
		set[pm] = true
	}
	return &auth.Principal{Kind: auth.KindSystem, UserID: id, Username: username, Role: auth.Role(role), Perms: set, AuthMethod: "pulse"}, true, nil
}

// actAs runs item writes as the system acting for the rule's owner: only the
// system may set source=pulse and the idempotency key; audit entries name the
// owner with channel pulse.
func actAs(ctx context.Context, p *auth.Principal) context.Context {
	return audit.WithVia(auth.WithPrincipal(ctx, p), "pulse")
}

func sourceMeta(r Rule, ev Event) map[string]any {
	return map[string]any{"event_id": ev.ID, "rule_id": r.ID, "subject": ev.Subject, "type": ev.Type, "event_source": ev.Source}
}

// targetItem is the item an update rule found.
type targetItem struct {
	id       string
	revision int64
	mentions []string
}

// findTarget looks up the newest item, visible to the rule's owner, that the
// target value names.
func findTarget(ctx context.Context, q store.Execer, r Rule, value string) (*targetItem, error) {
	vis := "(" + domain.NotTrashed("i") + " AND (i.owner_id = ? OR i.visibility = 'household' OR " + domain.MentionedSQL("i.id") + "))"
	args := []any{r.OwnerID, r.OwnerID}
	var cond string
	switch r.Target.By {
	case TargetItemID:
		cond, args = "i.id = ?", append(args, value)
	case TargetSourceEvent:
		cond = "(i.source_event_id = ? OR (i.source = 'pulse' AND json_extract(i.source_meta, '$.event_id') = ?))"
		args = append(args, value, value)
	case TargetLabel:
		cond = "EXISTS (SELECT 1 FROM item_labels l WHERE l.item_id = i.id AND l.key = ? AND l.value = ?)"
		args = append(args, r.Target.LabelKey, value)
	default:
		return nil, nil
	}
	var t targetItem
	var mentions string
	err := q.QueryRowContext(ctx, `SELECT i.id, i.revision, i.mentions FROM items i WHERE `+vis+` AND `+cond+
		` ORDER BY i.created_at DESC, i.id DESC LIMIT 1`, args...).Scan(&t.id, &t.revision, &mentions)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(mentions), &t.mentions)
	return &t, nil
}

// targetValue evaluates an update rule's target expression.
func targetValue(c *compiled, env Env) (string, *ExprError, error) {
	v, err := c.target.Eval(env)
	if errors.Is(err, ErrBusy) {
		return "", nil, err
	}
	if err != nil {
		return "", asExprError(err), nil
	}
	if v == nil {
		return "", nil, nil
	}
	s, ok := scalarText(v)
	if !ok {
		return "", &ExprError{Message: "the target must be text or a number, not " + typeName(v), Line: 1}, nil
	}
	return strings.TrimSpace(s), nil, nil
}

// apply runs one rule. It returns nil or a *permanentError once the outcome is
// logged, or a transient error (nothing logged).
func (p *Processor) apply(ctx context.Context, c *compiled, ev Event, env Env) error {
	r := c.rule
	row := logRow{ruleID: r.ID, ownerID: r.OwnerID, ev: ev}
	done, err := p.Log.handled(ctx, r.ID, ev.ID)
	if err != nil {
		return err
	}
	if done {
		row.outcome = OutcomeDuplicate
		return p.Log.add(ctx, row)
	}
	fail := func(msg string) error {
		row.outcome, row.errText = OutcomeError, msg
		if err := p.Log.add(ctx, row); err != nil {
			return err
		}
		return &permanentError{msg: msg}
	}
	skip := func(msg string) error {
		row.outcome, row.errText = OutcomeSkipped, msg
		return p.Log.add(ctx, row)
	}
	who, ok, err := owner(ctx, p.Deps.DB.R, r.OwnerID)
	if err != nil {
		return err
	}
	if !ok {
		return fail("the rule's owner is disabled or may no longer manage automations")
	}
	if c.when != nil {
		v, err := c.when.Eval(env)
		if errors.Is(err, ErrBusy) {
			return err
		}
		if err != nil {
			return fail("when: " + asExprError(err).Message)
		}
		if b, _ := v.(bool); !b {
			return skip("")
		}
	}
	pl, outs, err := evalFields(c, env)
	if err != nil {
		return err
	}
	if name, ee := firstError(outs); ee != nil {
		return fail("fields." + name + ": " + ee.Message)
	}
	sctx := actAs(ctx, who)
	if r.Action == ActionCreate {
		return p.create(sctx, c, ev, pl, row, fail)
	}
	key, ee, err := targetValue(c, env)
	if err != nil {
		return err
	}
	if ee != nil {
		return fail("target: " + ee.Message)
	}
	var t *targetItem
	if key != "" {
		if t, err = findTarget(ctx, p.Deps.DB.R, r, key); err != nil {
			return err
		}
	}
	if t == nil {
		if r.FallbackCreate {
			return p.create(sctx, c, ev, pl, row, fail)
		}
		return skip("no item matched the target")
	}
	_, err = p.Items.UpdateWith(sctx, t.id, t.revision, pl.patch(t.mentions), func(ctx context.Context, tx *store.Tx, now time.Time) error {
		row.outcome, row.action, row.itemID = OutcomeMatched, "updated", t.id
		_, err := p.Log.insert(ctx, tx, now, row)
		return err
	})
	return p.writeResult(ctx, err, row, fail)
}

func (p *Processor) create(ctx context.Context, c *compiled, ev Event, pl *plan, row logRow, fail func(string) error) error {
	_, err := p.Items.Create(ctx, pl.createInput(sourceMeta(c.rule, ev)), items.CreateOptions{Source: "pulse", OwnerID: c.rule.OwnerID,
		SourceEventID: SourceEventID(c.rule.ID, ev.ID), Triaged: deref(pl.triaged),
		AfterWrite: func(ctx context.Context, tx *store.Tx, now time.Time, id string, existed bool) error {
			row.outcome, row.action, row.itemID = OutcomeMatched, "created", id
			if existed {
				row.outcome, row.action = OutcomeDuplicate, ""
			}
			_, err := p.Log.insert(ctx, tx, now, row)
			return err
		}})
	return p.writeResult(ctx, err, row, fail)
}

// writeResult classifies the item write's error.
func (p *Processor) writeResult(ctx context.Context, err error, row logRow, fail func(string) error) error {
	var ve domain.ValidationError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ve):
		return fail("the item is invalid: " + ve.Error())
	case domain.IsUnique(err):
		// Another delivery of the same event won the race.
		row.outcome, row.action, row.itemID, row.errText = OutcomeDuplicate, "", "", ""
		return p.Log.add(context.WithoutCancel(ctx), row)
	}
	return err
}
