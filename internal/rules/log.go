package rules

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Outcomes of handling an event with a rule.
const (
	OutcomeMatched   = "matched"
	OutcomeSkipped   = "skipped"
	OutcomeError     = "error"
	OutcomeDuplicate = "duplicate"
)

// LogEntry is one received event as handled by one rule.
type LogEntry struct {
	ID         string     `json:"id" doc:"Log entry id (pev_…)."`
	RuleID     string     `json:"rule_id"`
	EventID    string     `json:"event_id" doc:"The Pulse event id (Nats-Msg-Id)."`
	Subject    string     `json:"subject"`
	Type       string     `json:"type"`
	Source     string     `json:"source"`
	EventTime  *time.Time `json:"event_time" nullable:"true"`
	Outcome    string     `json:"outcome" enum:"matched,skipped,error,duplicate" doc:"matched: the action ran; skipped: when was false or no item matched the target; error: an expression or validation failed (not retried); duplicate: a redelivery of an event the rule already handled."`
	Action     string     `json:"action" enum:"created,updated," doc:"What happened to the item when matched."`
	ItemID     string     `json:"item_id,omitempty"`
	Error      string     `json:"error,omitempty" doc:"Why the event was skipped or failed."`
	ReceivedAt time.Time  `json:"received_at"`
}

// LogEntryDetail adds the stored payload.
type LogEntryDetail struct {
	LogEntry
	Payload          string `json:"payload" doc:"The event body, truncated to events.pulse.log_payload_bytes."`
	PayloadTruncated bool   `json:"payload_truncated"`
}

// logRow is a row to insert.
type logRow struct {
	ruleID, ownerID string
	ev              Event
	outcome, action string
	itemID, errText string
}

// Log stores and reads the event log.
type Log struct {
	domain.Deps
	// Keep is how many rows the prune job keeps; PayloadBytes bounds the
	// stored payload.
	Keep         int
	PayloadBytes int
}

func truncateUTF8(b []byte, n int) (string, bool) {
	if len(b) <= n {
		return strings.ToValidUTF8(string(b), "�"), false
	}
	b = b[:n]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b), true
}

// insert writes a row and its change-feed entry in tx.
func (l *Log) insert(ctx context.Context, tx *store.Tx, now time.Time, r logRow) (string, error) {
	id := ids.NewAt(ids.PulseEvent, now)
	payload, truncated := truncateUTF8(r.ev.Data, l.PayloadBytes)
	var evTime any
	if !r.ev.Time.IsZero() {
		evTime = domain.MS(r.ev.Time)
	}
	errText := r.errText
	if len(errText) > 500 {
		errText, _ = truncateUTF8([]byte(errText), 500)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pulse_event_log(id, rule_id, owner_id, event_id, subject, type, source, event_time, outcome,
		action, item_id, error, payload, payload_truncated, received_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, r.ruleID, r.ownerID, r.ev.ID, r.ev.Subject, r.ev.Type, r.ev.Source, evTime, r.outcome, r.action, r.itemID, errText, payload,
		truncated, domain.MS(now)); err != nil {
		return "", err
	}
	return id, changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindPulseEvent, ID: id, Action: changes.Created, OwnerID: r.ownerID})
}

// add writes a row in its own transaction. When the rule already handled the
// event (a concurrent redelivery), the row is recorded as a duplicate.
func (l *Log) add(ctx context.Context, r logRow) error {
	err := l.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		_, err := l.insert(ctx, tx, now, r)
		return err
	})
	if domain.IsUnique(err) && r.outcome != OutcomeDuplicate {
		r.outcome, r.action, r.itemID, r.errText = OutcomeDuplicate, "", "", ""
		return l.add(ctx, r)
	}
	return err
}

// handled reports whether the rule already handled the event.
func (l *Log) handled(ctx context.Context, ruleID, eventID string) (bool, error) {
	var n int
	err := l.DB.R.QueryRowContext(ctx, `SELECT count(*) FROM pulse_event_log WHERE rule_id = ? AND event_id = ? AND outcome <> 'duplicate'`,
		ruleID, eventID).Scan(&n)
	return n > 0, err
}

const logCols = `id, rule_id, event_id, subject, type, source, event_time, outcome, action, item_id, error, received_at`

func scanLog(sc store.Scanner, extra ...any) (LogEntry, error) {
	var e LogEntry
	var evTime sql.NullInt64
	var received int64
	if err := sc.Scan(append([]any{&e.ID, &e.RuleID, &e.EventID, &e.Subject, &e.Type, &e.Source, &evTime, &e.Outcome, &e.Action, &e.ItemID,
		&e.Error, &received}, extra...)...); err != nil {
		return e, err
	}
	e.EventTime, e.ReceivedAt = domain.FromNullMS(evTime), domain.FromMS(received)
	return e, nil
}

// LogParams filter the log.
type LogParams struct {
	RuleID  string
	Outcome string
	Cursor  string
	Limit   int
}

// List returns the caller's log entries, newest first, and the next cursor.
func (l *Log) List(ctx context.Context, p LogParams) ([]LogEntry, string, error) {
	where, args := ownerScope(ctx)
	conds := []string{where}
	if p.RuleID != "" {
		conds, args = append(conds, "rule_id = ?"), append(args, p.RuleID)
	}
	if p.Outcome != "" {
		conds, args = append(conds, "outcome = ?"), append(args, p.Outcome)
	}
	after, err := api.DecodeCursor(p.Cursor)
	if err != nil {
		return nil, "", err
	}
	if after != "" {
		conds, args = append(conds, "id < ?"), append(args, after)
	}
	limit := p.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	list, err := store.Query(ctx, l.DB.R, func(sc store.Scanner) (LogEntry, error) { return scanLog(sc) },
		`SELECT `+logCols+` FROM pulse_event_log WHERE `+strings.Join(conds, " AND ")+` ORDER BY id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, "", err
	}
	page := api.Paginate(list, limit, func(e LogEntry) string { return e.ID })
	return page.Items, page.NextCursor, nil
}

// Get returns one of the caller's log entries with its payload.
func (l *Log) Get(ctx context.Context, id string) (*LogEntryDetail, error) {
	where, args := ownerScope(ctx)
	var d LogEntryDetail
	e, err := scanLog(l.DB.R.QueryRowContext(ctx, `SELECT `+logCols+`, payload, payload_truncated FROM pulse_event_log WHERE id = ? AND `+where,
		append([]any{id}, args...)...), &d.Payload, &d.PayloadTruncated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("pulse event")
	}
	if err != nil {
		return nil, err
	}
	d.LogEntry = e
	return &d, nil
}

// Prune keeps the newest Keep rows.
func (l *Log) Prune(ctx context.Context) error {
	keep := max(l.Keep, 1)
	_, err := l.DB.W.ExecContext(ctx, `DELETE FROM pulse_event_log WHERE id < (
		SELECT id FROM pulse_event_log ORDER BY id DESC LIMIT 1 OFFSET ?)`, keep-1)
	return err
}
