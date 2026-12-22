// Package items is the item service: create, capture, read, list (filter,
// full-text, view, near, sort, cursor), patch, delete and triage.
//
// Labels, tags and mentions are stored as JSON on the item and mirrored into
// index tables (item_labels, item_tags, item_mentions) in the same
// transaction; the full-text index follows through triggers. Every mutation
// validates, checks the revision, writes, audits, records a change for live
// streams and appends an outbox event, all in one transaction.
//
// Visibility: a caller sees their own items and items with visibility
// household, and may change what they can see (with items.write).
package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/attachments"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/labels"
	"github.com/aurimasniekis/go-orbit/internal/links"
	"github.com/aurimasniekis/go-orbit/internal/parse"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/query"
	"github.com/aurimasniekis/go-orbit/internal/reminders"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Events.
var (
	EvCreated = events.Register(events.Kind{Entity: "item", Action: "created", Version: 1,
		Trigger: "An item is created (UI, API, MCP, capture, Pulse or Telegram).", Example: ItemEvent{}})
	EvUpdated = events.Register(events.Kind{Entity: "item", Action: "updated", Version: 1,
		Trigger: "An item changes, except a change to done (see item.completed).", Example: ItemEvent{}})
	EvCompleted = events.Register(events.Kind{Entity: "item", Action: "completed", Version: 1,
		Trigger: "An item's status changes to done.", Example: ItemEvent{}})
	EvDeleted = events.Register(events.Kind{Entity: "item", Action: "deleted", Version: 1,
		Trigger: "An item is deleted for good: from the trash (delete-forever, empty-trash) or by the purge trash.retention after it was trashed (the payload is its last state).", Example: ItemEvent{}})
)

// Limits.
const (
	MaxLabels   = 50
	MaxTags     = 50
	MaxMentions = 50
)

var (
	tagRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
	mentionRE = regexp.MustCompile(`^[a-z0-9_](?:[a-z0-9_.-]{0,46}[a-z0-9_])?$`)
)

// Service manages items.
type Service struct {
	domain.Deps
	// Mentions, when set, is told about mentioned people inside every
	// create, update and delete transaction (people and webhooks).
	Mentions MentionHook
	// Calendar, when set, keeps promoted items' calendar events in step
	// (update and delete transactions) and fills the calendar field.
	Calendar CalendarHook
	// TrashRetention is how long a trashed item is kept before the purge
	// deletes it for good (trash.retention; DefaultTrashRetention when 0).
	TrashRetention time.Duration
}

// MentionHook reacts to the people an item mentions, inside the item's
// transaction: it may notify people, grant access and enqueue deliveries.
type MentionHook interface {
	ItemSaved(ctx context.Context, tx *store.Tx, now time.Time, s Saved) error
	ItemDeleted(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error
}

// Saved describes a created or updated item for a MentionHook.
type Saved struct {
	ItemID  string
	OwnerID string
	Created bool
	// Handles are the mentioned handles: the mentions field plus @handle
	// tokens in the title and notes, lower-case and without duplicates.
	Handles []string
	// Load reads the saved item, as the API returns it, in the transaction.
	Load func() (*Item, error)
}

// mentionedHandles merges the mentions field with @handle tokens in the
// title and notes.
func mentionedHandles(f *fields) []string {
	all := append(append([]string{}, f.mentions...), parse.Parse(f.title+"\n"+f.body).Mentions...)
	out := []string{}
	for _, h := range uniq(all, NormalizeMention) {
		if mentionRE.MatchString(h) {
			out = append(out, h)
		}
	}
	return out
}

func (s *Service) mentionsSaved(ctx context.Context, tx *store.Tx, now time.Time, id, owner string, created bool, f *fields) error {
	if s.Mentions == nil {
		return nil
	}
	return s.Mentions.ItemSaved(ctx, tx, now, s.saved(ctx, tx, id, owner, created, f))
}

// saved describes a written item for the hooks.
func (s *Service) saved(ctx context.Context, tx *store.Tx, id, owner string, created bool, f *fields) Saved {
	return Saved{ItemID: id, OwnerID: owner, Created: created, Handles: mentionedHandles(f),
		Load: func() (*Item, error) {
			it, err := s.load(ctx, tx, id)
			if err != nil {
				return nil, err
			}
			m, err := attachments.ForItems(ctx, tx, []string{id})
			if err != nil {
				return nil, err
			}
			if a := m[id]; a != nil {
				it.Attachments = a
			}
			rm, err := reminders.ForItems(ctx, tx, []string{id})
			if err != nil {
				return nil, err
			}
			if r := rm[id]; r != nil {
				it.Reminders = r
			}
			return it, nil
		}}
}

// New creates the service.
func New(d domain.Deps) *Service { return &Service{Deps: d} }

const cols = `i.id, i.owner_id, i.title, i.body_md, i.status, i.labels, i.tags, i.mentions, i.due_at, i.start_at, i.end_at, i.all_day,
	i.place, i.source, i.source_meta, i.source_event_id, i.triaged_at, i.completed_at, i.visibility, i.sort_key, i.created_at, i.updated_at, i.revision,
	i.trashed_at, i.trashed_by`

func scanItem(sc store.Scanner, extra ...any) (Item, error) {
	var it Item
	var lab, tags, ments, meta string
	var place, eventID sql.NullString
	var due, start, end, triaged, completed, trashed sql.NullInt64
	var trashedBy sql.NullString
	var created, updated int64
	dest := []any{&it.ID, &it.OwnerID, &it.Title, &it.BodyMD, &it.Status, &lab, &tags, &ments, &due, &start, &end, &it.AllDay,
		&place, &it.Source, &meta, &eventID, &triaged, &completed, &it.Visibility, &it.SortKey, &created, &updated, &it.Revision,
		&trashed, &trashedBy}
	if err := sc.Scan(append(dest, extra...)...); err != nil {
		return it, err
	}
	it.Labels, it.Tags, it.Mentions, it.SourceMeta = map[string]string{}, []string{}, []string{}, map[string]any{}
	_ = json.Unmarshal([]byte(lab), &it.Labels)
	_ = json.Unmarshal([]byte(tags), &it.Tags)
	_ = json.Unmarshal([]byte(ments), &it.Mentions)
	_ = json.Unmarshal([]byte(meta), &it.SourceMeta)
	if place.Valid {
		it.Place = &Place{}
		_ = json.Unmarshal([]byte(place.String), it.Place)
	}
	it.SourceEventID = eventID.String
	it.DueAt, it.StartAt, it.EndAt = domain.FromNullMS(due), domain.FromNullMS(start), domain.FromNullMS(end)
	it.TriagedAt, it.CompletedAt = domain.FromNullMS(triaged), domain.FromNullMS(completed)
	it.TrashedAt, it.TrashedBy = domain.FromNullMS(trashed), trashedBy.String
	it.CreatedAt, it.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	it.Attachments, it.Reminders, it.Links = []attachments.Attachment{}, []reminders.Reminder{}, []links.ItemLink{}
	return it, nil
}

// load reads an item the caller may change: visible and not in the trash.
// The owner of a trashed item gets item_trashed (409) instead of not found.
func (s *Service) load(ctx context.Context, q store.Execer, id string) (*Item, error) {
	it, err := s.loadReadable(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if it.TrashedAt != nil {
		return nil, ErrTrashed()
	}
	return it, nil
}

// loadReadable reads a visible item, or one of the caller's own trashed
// items (domain.ReadableItems).
func (s *Service) loadReadable(ctx context.Context, q store.Execer, id string, extra ...any) (*Item, error) {
	vis, args := domain.ReadableItems(ctx, "i")
	sel := cols
	if len(extra) > 0 {
		sel += ", i.trash_calendar"
	}
	it, err := scanItem(q.QueryRowContext(ctx, `SELECT `+sel+` FROM items i WHERE i.id = ? AND `+vis, append([]any{id}, args...)...), extra...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("item")
	}
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// Get returns one visible item with its attachments. The owner also gets
// their trashed items, with trashed_at and purge_at set.
func (s *Service) Get(ctx context.Context, id string) (*Item, error) {
	it, err := s.loadReadable(ctx, s.DB.R, id)
	if err != nil {
		return nil, err
	}
	if err := s.withAttachments(ctx, []*Item{it}); err != nil {
		return nil, err
	}
	return it, nil
}

func (s *Service) withAttachments(ctx context.Context, list []*Item) error {
	idList := make([]string, len(list))
	for i, it := range list {
		idList[i] = it.ID
	}
	m, err := attachments.ForItems(ctx, s.DB.R, idList)
	if err != nil {
		return err
	}
	rm, err := reminders.ForItems(ctx, s.DB.R, idList)
	if err != nil {
		return err
	}
	urls := make(map[string][]string, len(list))
	for _, it := range list {
		if u := append(parse.Parse(it.Title).URLs, parse.Parse(it.BodyMD).URLs...); len(u) > 0 {
			urls[it.ID] = u
		}
	}
	lm, err := links.ForURLs(ctx, s.DB.R, urls)
	if err != nil {
		return err
	}
	for _, it := range list {
		if it.TrashedAt != nil {
			t := it.TrashedAt.Add(s.trashRetention())
			it.PurgeAt = &t
		}
		if a := m[it.ID]; a != nil {
			it.Attachments = a
		}
		if r := rm[it.ID]; r != nil {
			it.Reminders = r
		}
		if l := lm[it.ID]; l != nil {
			it.Links = l
		}
	}
	return s.withCalendar(ctx, s.DB.R, list)
}

// itemTimes is what reminder scheduling needs from an item.
func itemTimes(id, owner string, f *fields) reminders.ItemTimes {
	return reminders.ItemTimes{ID: id, OwnerID: owner, Title: f.title, Status: f.status, Visibility: f.visibility, AllDay: f.allDay,
		DueAt: f.due, StartAt: f.start}
}

// ---------- validation and normalisation ----------

type fields struct {
	title, body, status, visibility, sortKey string
	labels                                   map[string]string
	tags, mentions                           []string
	due, start, end                          *time.Time
	allDay                                   bool
	place                                    *Place
	meta                                     map[string]any
}

// NormalizeTag strips # and lower-cases.
func NormalizeTag(t string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(t), "#"))
}

// NormalizeMention strips @ and lower-cases.
func NormalizeMention(m string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(m), "@"))
}

func uniq(in []string, norm func(string) string) []string {
	out := []string{}
	for _, x := range in {
		x = norm(x)
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

func (f *fields) validate() error {
	var v domain.Validator
	f.title = strings.TrimSpace(f.title)
	if f.title == "" || len([]rune(f.title)) > 500 {
		v.Add("title", "must be 1-500 characters")
	}
	if strings.ContainsAny(f.title, "\n\r") {
		v.Add("title", "must be one line")
	}
	if len(f.body) > 100000 {
		v.Add("body_md", "must be at most 100000 bytes")
	}
	if !slices.Contains(query.Statuses, f.status) {
		v.Add("status", "must be one of %s", strings.Join(query.Statuses, ", "))
	}
	if !slices.Contains(query.Visibilities, f.visibility) {
		v.Add("visibility", "must be private or household")
	}
	if len(f.sortKey) > 64 {
		v.Add("sort_key", "must be at most 64 characters")
	}
	if len(f.labels) > MaxLabels {
		v.Add("labels", "at most %d labels", MaxLabels)
	}
	for k, val := range f.labels {
		if !query.LabelKeyRE.MatchString(k) {
			v.Add("labels", "%q is not a valid key: lowercase letters, digits and _, starting with a letter, up to 32 characters", k)
			continue
		}
		val = strings.TrimSpace(val)
		f.labels[k] = val
		if val == "" || len([]rune(val)) > 200 {
			v.Add("labels."+k, "must be 1-200 characters")
		}
	}
	f.tags = uniq(f.tags, NormalizeTag)
	if len(f.tags) > MaxTags {
		v.Add("tags", "at most %d tags", MaxTags)
	}
	for _, t := range f.tags {
		if !tagRE.MatchString(t) {
			v.Add("tags", "%q is not a valid tag: lowercase letters, digits, _ and -, up to 48 characters", t)
		}
	}
	f.mentions = uniq(f.mentions, NormalizeMention)
	if len(f.mentions) > MaxMentions {
		v.Add("mentions", "at most %d mentions", MaxMentions)
	}
	for _, m := range f.mentions {
		if !mentionRE.MatchString(m) {
			v.Add("mentions", "%q is not a valid handle", m)
		}
	}
	if f.start != nil && f.end != nil && f.end.Before(*f.start) {
		v.Add("end_at", "must not be before start_at")
	}
	if p := f.place; p != nil {
		p.Name, p.Address = strings.TrimSpace(p.Name), strings.TrimSpace(p.Address)
		if (p.Lat == nil) != (p.Lng == nil) {
			v.Add("place", "lat and lng go together")
		}
		if p.Lat != nil && (math.IsNaN(*p.Lat) || *p.Lat < -90 || *p.Lat > 90 || math.IsNaN(*p.Lng) || *p.Lng < -180 || *p.Lng > 180) {
			v.Add("place", "lat must be -90..90 and lng -180..180")
		}
		if p.Name == "" && p.Address == "" && p.Lat == nil {
			v.Add("place", "needs a name, an address or coordinates (use null for no place)")
		}
		if len([]rune(p.Name)) > 200 || len([]rune(p.Address)) > 500 {
			v.Add("place", "name is at most 200 and address at most 500 characters")
		}
	}
	if b, _ := json.Marshal(f.meta); len(b) > 8<<10 {
		v.Add("source_meta", "must be at most 8 KiB of JSON")
	}
	return v.Err()
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func placeCols(p *Place) (place, lat, lng any) {
	if p == nil {
		return nil, nil, nil
	}
	place = jsonText(p)
	if p.Lat != nil {
		lat, lng = *p.Lat, *p.Lng
	}
	return place, lat, lng
}

// writeIndexes replaces the label, tag and mention index rows of an item and
// creates label keys used for the first time.
func (s *Service) writeIndexes(ctx context.Context, tx *store.Tx, now time.Time, id string, f *fields) error {
	for _, q := range []string{`DELETE FROM item_labels WHERE item_id = ?`, `DELETE FROM item_tags WHERE item_id = ?`, `DELETE FROM item_mentions WHERE item_id = ?`} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	keys := make([]string, 0, len(f.labels))
	for k, v := range f.labels {
		var num any
		if n, err := strconv.ParseFloat(v, 64); err == nil && !math.IsInf(n, 0) && !math.IsNaN(n) {
			num = n
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO item_labels(item_id, key, value, num) VALUES (?, ?, ?, ?)`, id, k, v, num); err != nil {
			return err
		}
		keys = append(keys, k)
	}
	for _, t := range f.tags {
		if _, err := tx.ExecContext(ctx, `INSERT INTO item_tags(item_id, tag) VALUES (?, ?)`, id, t); err != nil {
			return err
		}
	}
	for _, m := range f.mentions {
		if _, err := tx.ExecContext(ctx, `INSERT INTO item_mentions(item_id, handle) VALUES (?, ?)`, id, m); err != nil {
			return err
		}
	}
	slices.Sort(keys)
	return labels.EnsureKeysTx(ctx, tx, now, s.Events, keys)
}

func (s *Service) event(id string, f *fields, source string) ItemEvent {
	e := ItemEvent{ID: id, Title: f.title, Status: f.status, Labels: f.labels, Tags: f.tags, Source: source, DueAt: f.due}
	if s.Events != nil && s.Events.IncludeBody {
		e.BodyMD = f.body
	}
	return e
}

// sourceFor derives the item source from the caller: a browser session is
// user, an API token is mcp when the call came through MCP and api otherwise;
// the system principal may name its own (pulse, telegram).
func sourceFor(ctx context.Context, o CreateOptions) (string, error) {
	p := auth.FromContext(ctx)
	switch p.Kind {
	case auth.KindSystem:
		if o.Source == "" {
			return "api", nil
		}
		if !slices.Contains(query.Sources, o.Source) {
			return "", domain.Invalid("source", "must be one of %s", strings.Join(query.Sources, ", "))
		}
		return o.Source, nil
	case auth.KindToken:
		if audit.Via(ctx) == "mcp" {
			return "mcp", nil
		}
		return "api", nil
	}
	return "user", nil
}

// ---------- create ----------

// Create adds an item. It returns the existing item when SourceEventID was
// already used (idempotent creation from events).
func (s *Service) Create(ctx context.Context, in CreateItemInput, o CreateOptions) (*Item, error) {
	source, err := sourceFor(ctx, o)
	if err != nil {
		return nil, err
	}
	p := auth.FromContext(ctx)
	owner := p.UserID
	if p.Kind == auth.KindSystem {
		if o.OwnerID == "" {
			return nil, domain.Invalid("owner_id", "required for items created by the system")
		}
		owner = o.OwnerID
	} else {
		o.SourceEventID, o.Triaged = "", false
	}
	f := &fields{title: in.Title, body: in.BodyMD, status: in.Status, visibility: in.Visibility, sortKey: in.SortKey, labels: in.Labels,
		tags: in.Tags, mentions: in.Mentions, due: in.DueAt, start: in.StartAt, end: in.EndAt, allDay: in.AllDay, place: in.Place, meta: in.SourceMeta}
	if f.status == "" {
		f.status = "open"
	}
	if f.visibility == "" {
		f.visibility = "private"
	}
	if f.labels == nil {
		f.labels = map[string]string{}
	}
	if f.meta == nil {
		f.meta = map[string]any{}
	}
	if err := f.validate(); err != nil {
		return nil, err
	}
	if err := reminders.ValidateInputs("reminders", in.Reminders); err != nil {
		return nil, err
	}
	var id string
	idem := o.Idempotency
	principal := idempotencyPrincipal(ctx)
	if idem != nil && principal == "" {
		idem = nil // the system principal has SourceEventID instead
	}
	err = s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		if idem != nil {
			found, err := lookupIdempotency(ctx, tx, now, principal, idem)
			if err != nil || found != "" {
				id = found
				return err
			}
		}
		if o.SourceEventID != "" {
			err := tx.QueryRowContext(ctx, `SELECT id FROM items WHERE source_event_id = ?`, o.SourceEventID).Scan(&id)
			if err == nil {
				// Already created from this event.
				if o.AfterWrite != nil {
					return o.AfterWrite(ctx, tx, now, id, true)
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		id = ids.NewAt(ids.Item, now)
		var triaged, completed any
		if source == "user" || o.Triaged {
			triaged = domain.MS(now)
		}
		if f.status == "done" {
			completed = domain.MS(now)
		}
		place, lat, lng := placeCols(f.place)
		if _, err := tx.ExecContext(ctx, `INSERT INTO items(id, owner_id, title, body_md, status, labels, tags, mentions, due_at, start_at, end_at,
			all_day, place, place_lat, place_lng, source, source_meta, source_event_id, triaged_at, completed_at, visibility, sort_key, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, owner, f.title, f.body, f.status, jsonText(f.labels), jsonText(f.tags), jsonText(f.mentions), nullTime(f.due), nullTime(f.start),
			nullTime(f.end), f.allDay, place, lat, lng, source, jsonText(f.meta), domain.NullString(o.SourceEventID), triaged, completed,
			f.visibility, f.sortKey, domain.MS(now), domain.MS(now)); err != nil {
			if domain.IsForeignKey(err) {
				return domain.Invalid("owner_id", "unknown user")
			}
			return err
		}
		if err := s.writeIndexes(ctx, tx, now, id, f); err != nil {
			return err
		}
		if len(in.Reminders) > 0 {
			for i := range in.Reminders {
				in.Reminders[i].ID = ""
			}
			if err := reminders.ReplaceTx(ctx, tx, now, itemTimes(id, owner, f), in.Reminders); err != nil {
				return err
			}
		}
		if len(in.AttachmentIDs) > 0 {
			uid := p.UserID
			if err := attachments.LinkTx(ctx, tx, now, id, uid, in.AttachmentIDs); err != nil {
				return err
			}
		}
		if err := s.mentionsSaved(ctx, tx, now, id, owner, true, f); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "item.create", "item", id, map[string]any{"source": source}); err != nil {
			return err
		}
		if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: id, Action: changes.Created, OwnerID: owner,
			Household: f.visibility == "household"}); err != nil {
			return err
		}
		if err := s.Events.Append(ctx, tx, now, EvCreated, id, s.event(id, f, source)); err != nil {
			return err
		}
		if f.status == "done" {
			if err := s.Events.Append(ctx, tx, now, EvCompleted, id, s.event(id, f, source)); err != nil {
				return err
			}
		}
		if idem != nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO idempotency_keys(principal, key, request_hash, item_id, created_at) VALUES (?, ?, ?, ?, ?)`,
				principal, idem.Key, idem.Hash, id, domain.MS(now)); err != nil {
				return err
			}
		}
		if o.AfterWrite != nil {
			return o.AfterWrite(ctx, tx, now, id, false)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	it, err := s.Get(ctx, id)
	var nf domain.NotFoundError
	if idem != nil && idem.Replayed && (errors.As(err, &nf) || (err == nil && it.TrashedAt != nil)) {
		return nil, domain.Conflict("the item created with this Idempotency-Key was deleted; use a new key")
	}
	return it, err
}

// IdempotencyTTL is how long an Idempotency-Key is remembered.
const IdempotencyTTL = 24 * time.Hour

// idempotencyPrincipal scopes keys: one user (every session), or one API
// token. The system principal has none.
func idempotencyPrincipal(ctx context.Context) string {
	p := auth.FromContext(ctx)
	switch p.Kind {
	case auth.KindToken:
		return "token:" + p.TokenID
	case auth.KindUser:
		return "user:" + p.UserID
	}
	return ""
}

// lookupIdempotency returns the item created earlier with the key (marking
// the request replayed), "" when the key is new or expired (an expired row
// is removed), or a conflict when the key came with a different request.
func lookupIdempotency(ctx context.Context, tx *store.Tx, now time.Time, principal string, idem *Idempotency) (string, error) {
	idem.Replayed = false // the transaction may run again after a busy commit
	var hash, itemID string
	var created int64
	err := tx.QueryRowContext(ctx, `SELECT request_hash, item_id, created_at FROM idempotency_keys WHERE principal = ? AND key = ?`,
		principal, idem.Key).Scan(&hash, &itemID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if created <= domain.MS(now.Add(-IdempotencyTTL)) {
		_, err := tx.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE principal = ? AND key = ?`, principal, idem.Key)
		return "", err
	}
	if hash != idem.Hash {
		return "", api.Errorf(http.StatusConflict, "idempotency_key_reused",
			"this Idempotency-Key was already used with a different request; use a new key for a new item")
	}
	idem.Replayed = true
	return itemID, nil
}

// PruneIdempotency deletes keys older than IdempotencyTTL.
func (s *Service) PruneIdempotency(ctx context.Context) error {
	_, err := s.DB.W.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE created_at <= ?`, domain.MS(s.Clock.Now().Add(-IdempotencyTTL)))
	return err
}

// Validate checks the fields of a new item as Create does, without writing
// (Pulse rule dry runs).
func Validate(in CreateItemInput) error {
	f := &fields{title: in.Title, body: in.BodyMD, status: in.Status, visibility: in.Visibility, sortKey: in.SortKey, labels: maps(in.Labels),
		tags: in.Tags, mentions: in.Mentions, due: in.DueAt, start: in.StartAt, end: in.EndAt, allDay: in.AllDay, place: in.Place, meta: in.SourceMeta}
	if f.status == "" {
		f.status = "open"
	}
	if f.visibility == "" {
		f.visibility = "private"
	}
	if f.place != nil {
		p := *f.place
		f.place = &p
	}
	return f.validate()
}

// CaptureItemInput is free text to turn into an item.
type CaptureItemInput struct {
	Text          string   `json:"text" minLength:"1" maxLength:"20000" doc:"First line is the title, the rest is Markdown notes. key=value, #tag and @mention tokens become labels, tags and mentions and are removed from the title."`
	AttachmentIDs []string `json:"attachment_ids,omitempty" maxItems:"20" doc:"Your unlinked uploads to attach."`
}

// Capture parses free text with the composer's grammar and creates the item.
func (s *Service) Capture(ctx context.Context, in CaptureItemInput, o CreateOptions) (*Item, error) {
	r := parse.Parse(in.Text)
	if strings.TrimSpace(r.Title) == "" {
		return nil, domain.Invalid("text", "the first line needs some words besides tokens; it becomes the title")
	}
	return s.Create(ctx, CreateItemInput{Title: r.Title, BodyMD: r.BodyMD, Labels: r.Labels, Tags: r.Tags, Mentions: r.Mentions,
		AttachmentIDs: in.AttachmentIDs}, o)
}

// ---------- update ----------

func fieldsOf(it *Item) *fields {
	return &fields{title: it.Title, body: it.BodyMD, status: it.Status, visibility: it.Visibility, sortKey: it.SortKey, labels: it.Labels,
		tags: it.Tags, mentions: it.Mentions, due: it.DueAt, start: it.StartAt, end: it.EndAt, allDay: it.AllDay, place: it.Place, meta: it.SourceMeta}
}

func applyPatch(f *fields, in PatchItemInput) []string {
	var changed []string
	mark := func(name string) { changed = append(changed, name) }
	if in.Title != nil {
		f.title = *in.Title
		mark("title")
	}
	if in.BodyMD != nil {
		f.body = *in.BodyMD
		mark("body_md")
	}
	if in.Status != nil {
		f.status = *in.Status
		mark("status")
	}
	if in.Labels != nil {
		f.labels = maps(in.Labels)
		mark("labels")
	}
	if len(in.SetLabels) > 0 || len(in.UnsetLabels) > 0 {
		next := maps(f.labels)
		for k, v := range in.SetLabels {
			next[k] = v
		}
		for _, k := range in.UnsetLabels {
			delete(next, k)
		}
		f.labels = next
		mark("labels")
	}
	if in.Tags != nil {
		f.tags = in.Tags
		mark("tags")
	}
	if len(in.AddTags) > 0 || len(in.RemoveTags) > 0 {
		next := append([]string{}, f.tags...)
		next = append(next, in.AddTags...)
		var keep []string
		for _, t := range next {
			if !slices.Contains(uniq(in.RemoveTags, NormalizeTag), NormalizeTag(t)) {
				keep = append(keep, t)
			}
		}
		f.tags = keep
		mark("tags")
	}
	if in.Mentions != nil {
		f.mentions = in.Mentions
		mark("mentions")
	}
	setTime := func(name string, n Nullable[time.Time], dst **time.Time) {
		if !n.Set {
			return
		}
		if n.Null {
			*dst = nil
		} else {
			t := n.Value.UTC()
			*dst = &t
		}
		mark(name)
	}
	setTime("due_at", in.DueAt, &f.due)
	setTime("start_at", in.StartAt, &f.start)
	setTime("end_at", in.EndAt, &f.end)
	if in.AllDay != nil {
		f.allDay = *in.AllDay
		mark("all_day")
	}
	if in.Place.Set {
		if in.Place.Null {
			f.place = nil
		} else {
			p := in.Place.Value
			f.place = &p
		}
		mark("place")
	}
	if in.SourceMeta != nil {
		f.meta = in.SourceMeta
		mark("source_meta")
	}
	if in.Visibility != nil {
		f.visibility = *in.Visibility
		mark("visibility")
	}
	if in.SortKey != nil {
		f.sortKey = *in.SortKey
		mark("sort_key")
	}
	if in.Triaged != nil {
		mark("triaged")
	}
	if in.Reminders != nil {
		mark("reminders")
	}
	return changed
}

func maps(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Update applies a partial change.
func (s *Service) Update(ctx context.Context, id string, rev int64, in PatchItemInput) (*Item, error) {
	return s.UpdateWith(ctx, id, rev, in, nil)
}

// UpdateWith is Update with a hook that runs inside the transaction after the
// item is written; its error rolls the change back.
func (s *Service) UpdateWith(ctx context.Context, id string, rev int64, in PatchItemInput,
	after func(ctx context.Context, tx *store.Tx, now time.Time) error) (*Item, error) {
	return s.update(ctx, id, rev, in, after, "item.update", nil)
}

// Reopen moves a done or archived item back to open, as update-item with
// status open does: completed_at is cleared and reminders that have not
// fired are re-armed. An open or in-progress item is left unchanged.
func (s *Service) Reopen(ctx context.Context, id string, rev int64) (*Item, error) {
	open := "open"
	return s.update(ctx, id, rev, PatchItemInput{Status: &open}, nil, "item.reopen", func(cur *Item) bool {
		return cur.Status != "done" && cur.Status != "archived"
	})
}

// update applies a patch in one transaction. skip, when it returns true
// for the current item (after the revision check), leaves it unchanged.
func (s *Service) update(ctx context.Context, id string, rev int64, in PatchItemInput,
	after func(ctx context.Context, tx *store.Tx, now time.Time) error, action string, skip func(cur *Item) bool) (*Item, error) {
	if err := reminders.ValidateInputs("reminders", in.Reminders); err != nil {
		return nil, err
	}
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.load(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if skip != nil && skip(cur) {
			return nil
		}
		f := fieldsOf(cur)
		changed := applyPatch(f, in)
		if err := f.validate(); err != nil {
			return err
		}
		completed := cur.CompletedAt
		completedNow := false
		if f.status == "done" && cur.Status != "done" {
			t := now
			completed, completedNow = &t, true
		} else if f.status != "done" {
			completed = nil
		}
		triaged := cur.TriagedAt
		if in.Triaged != nil {
			switch {
			case *in.Triaged && triaged == nil:
				t := now
				triaged = &t
			case !*in.Triaged:
				triaged = nil
			}
		}
		place, lat, lng := placeCols(f.place)
		if _, err := tx.ExecContext(ctx, `UPDATE items SET title = ?, body_md = ?, status = ?, labels = ?, tags = ?, mentions = ?, due_at = ?,
			start_at = ?, end_at = ?, all_day = ?, place = ?, place_lat = ?, place_lng = ?, source_meta = ?, triaged_at = ?, completed_at = ?,
			visibility = ?, sort_key = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
			f.title, f.body, f.status, jsonText(f.labels), jsonText(f.tags), jsonText(f.mentions), nullTime(f.due), nullTime(f.start), nullTime(f.end),
			f.allDay, place, lat, lng, jsonText(f.meta), nullTime(triaged), nullTime(completed), f.visibility, f.sortKey, domain.MS(now), id); err != nil {
			return err
		}
		if err := s.writeIndexes(ctx, tx, now, id, f); err != nil {
			return err
		}
		// Reminders follow the item's times and status in the same transaction.
		if in.Reminders != nil {
			err = reminders.ReplaceTx(ctx, tx, now, itemTimes(id, cur.OwnerID, f), in.Reminders)
		} else {
			err = reminders.RecomputeTx(ctx, tx, now, itemTimes(id, cur.OwnerID, f))
		}
		if err != nil {
			return err
		}
		if err := s.mentionsSaved(ctx, tx, now, id, cur.OwnerID, false, f); err != nil {
			return err
		}
		if err := s.calendarSaved(ctx, tx, now, id, cur.OwnerID, f); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, action, "item", id, map[string]any{"fields": changed}); err != nil {
			return err
		}
		if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: id, Action: changes.Updated, OwnerID: cur.OwnerID,
			Household: f.visibility == "household" || cur.Visibility == "household"}); err != nil {
			return err
		}
		kind := EvUpdated
		if completedNow {
			kind = EvCompleted
		}
		if err := s.Events.Append(ctx, tx, now, kind, id, s.event(id, f, cur.Source)); err != nil {
			return err
		}
		if after != nil {
			return after(ctx, tx, now)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Triage marks an item triaged (it leaves the Inbox). Triaging a triaged
// item changes nothing.
func (s *Service) Triage(ctx context.Context, id string, rev int64) (*Item, error) {
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.load(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if cur.TriagedAt != nil {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE items SET triaged_at = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
			domain.MS(now), domain.MS(now), id); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "item.triage", "item", id, nil); err != nil {
			return err
		}
		if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: id, Action: changes.Updated, OwnerID: cur.OwnerID,
			Household: cur.Visibility == "household"}); err != nil {
			return err
		}
		return s.Events.Append(ctx, tx, now, EvUpdated, id, s.event(id, fieldsOf(cur), cur.Source))
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}
