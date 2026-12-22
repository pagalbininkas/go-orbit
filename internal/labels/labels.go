// Package labels manages label keys (a label key is a custom field: display
// name, type, icon and ordered values with colours) and serves facets: label
// values, tags and mentions with counts over the items the caller can see.
//
// Label keys are shared by the household. A key is created automatically
// (type text, title-cased name) the first time an item uses it; deleting a key
// keeps the labels on items.
package labels

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/icons"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/query"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Types are the label key types.
var Types = []string{"text", "enum", "number", "date", "duration"}

// Events.
var (
	EvCreated = events.Register(events.Kind{Entity: "label_key", Action: "created", Version: 1,
		Trigger: "A label key is created, explicitly or the first time an item uses a new key.", Example: LabelKeyEvent{}})
	EvUpdated = events.Register(events.Kind{Entity: "label_key", Action: "updated", Version: 1,
		Trigger: "A label key's name, type, icon, values or position changes.", Example: LabelKeyEvent{}})
	EvDeleted = events.Register(events.Kind{Entity: "label_key", Action: "deleted", Version: 1,
		Trigger: "A label key is deleted (labels on items are kept).", Example: LabelKeyEvent{}})
)

// LabelKeyEvent is the payload of label key events.
type LabelKeyEvent struct {
	ID       string `json:"id"`
	Key      string `json:"key"`
	Revision int64  `json:"revision,omitempty"`
}

// LabelValue is one known value of a key, in group and sort order.
type LabelValue struct {
	Value string `json:"value" minLength:"1" maxLength:"200"`
	Name  string `json:"name,omitempty" maxLength:"80" doc:"Display name; defaults to the value."`
	Color string `json:"color,omitempty" enum:"neutral,primary,time,location,urgent,mcp," doc:"Colour token; defaults to neutral."`
}

// LabelFacet is a value with the number of visible items carrying it.
type LabelFacet struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

// LabelKey is a label key definition.
type LabelKey struct {
	ID        string          `json:"id"`
	Key       string          `json:"key"`
	Name      string          `json:"name"`
	Type      string          `json:"type" enum:"text,enum,number,date,duration"`
	Icon      string          `json:"icon"`
	IconStyle icons.IconStyle `json:"icon_style" doc:"How the icon is drawn: colour, rotation and flips."`
	Values    []LabelValue    `json:"values"`
	Position  int             `json:"position"`
	ItemCount int             `json:"item_count" doc:"Items you can see that carry this key."`
	Revision  int64           `json:"revision"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
	// KnownValues lists values in use (with include_values=true).
	KnownValues []LabelFacet `json:"known_values,omitempty" doc:"Values in use on items you can see, most used first (only with include_values=true)."`
}

// LabelKeyInput creates or replaces a label key.
type LabelKeyInput struct {
	Key       string           `json:"key,omitempty" maxLength:"32" doc:"Required on create; cannot change afterwards."`
	Name      string           `json:"name,omitempty" maxLength:"80" doc:"Display name; defaults to the title-cased key."`
	Type      string           `json:"type,omitempty" enum:"text,enum,number,date,duration," doc:"Defaults to text."`
	Icon      string           `json:"icon,omitempty" maxLength:"128" doc:"Icon: a lucide name (flame) or any Iconify name set:name (tabler:plane, simple-icons:github); empty for the default."`
	IconStyle *icons.IconStyle `json:"icon_style,omitempty" doc:"How the icon is drawn: colour, rotation and flips. Omitted: unchanged on update, the default on create; {} resets it. Sent fields replace the whole style."`
	Values    []LabelValue     `json:"values,omitempty" maxItems:"100" doc:"Known values in group and sort order."`
	Position  *int             `json:"position,omitempty" minimum:"0" doc:"Order among label keys; defaults to last."`
}

// Service manages label keys.
type Service struct{ domain.Deps }

// New creates the service.
func New(d domain.Deps) *Service { return &Service{Deps: d} }

const cols = `id, key, name, type, icon, icon_style, values_json, position, created_at, updated_at, revision`

func scan(sc store.Scanner) (LabelKey, error) {
	var k LabelKey
	var values, style string
	var created, updated int64
	err := sc.Scan(&k.ID, &k.Key, &k.Name, &k.Type, &k.Icon, &style, &values, &k.Position, &created, &updated, &k.Revision)
	k.IconStyle = icons.DecodeStyle(style)
	k.Values = []LabelValue{}
	_ = json.Unmarshal([]byte(values), &k.Values)
	k.CreatedAt, k.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	return k, err
}

func (s *Service) counts(ctx context.Context) (map[string]int, error) {
	vis, args := domain.VisibleItems(ctx, "i")
	type kc struct {
		k string
		n int
	}
	rows, err := store.Query(ctx, s.DB.R, func(sc store.Scanner) (kc, error) {
		var x kc
		return x, sc.Scan(&x.k, &x.n)
	}, `SELECT l.key, count(*) FROM item_labels l JOIN items i ON i.id = l.item_id WHERE `+vis+` GROUP BY l.key`, args...)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, r := range rows {
		out[r.k] = r.n
	}
	return out, nil
}

// List returns every label key ordered by position, with item counts and,
// when includeValues is set, the values in use.
func (s *Service) List(ctx context.Context, includeValues bool) ([]LabelKey, error) {
	list, err := store.Query(ctx, s.DB.R, scan, `SELECT `+cols+` FROM label_keys ORDER BY position, key`)
	if err != nil {
		return nil, err
	}
	n, err := s.counts(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].ItemCount = n[list[i].Key]
		if includeValues {
			if list[i].KnownValues, err = s.Values(ctx, list[i].Key, 50); err != nil {
				return nil, err
			}
		}
	}
	return list, nil
}

func lookup(idOrKey string) (string, any) {
	if strings.HasPrefix(idOrKey, ids.LabelKey+"_") {
		return "id = ?", idOrKey
	}
	return "key = ?", idOrKey
}

func (s *Service) get(ctx context.Context, q store.Execer, idOrKey string) (*LabelKey, error) {
	where, arg := lookup(idOrKey)
	k, err := scan(q.QueryRowContext(ctx, `SELECT `+cols+` FROM label_keys WHERE `+where, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("label key")
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

// Get returns one label key by id or key.
func (s *Service) Get(ctx context.Context, idOrKey string) (*LabelKey, error) {
	k, err := s.get(ctx, s.DB.R, idOrKey)
	if err != nil {
		return nil, err
	}
	n, err := s.counts(ctx)
	if err != nil {
		return nil, err
	}
	k.ItemCount = n[k.Key]
	return k, nil
}

// TitleCase turns a key into a display name: due_date -> Due Date.
func TitleCase(key string) string {
	parts := strings.FieldsFunc(key, func(r rune) bool { return r == '_' })
	for i, p := range parts {
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, " ")
}

func (s *Service) validate(in *LabelKeyInput) error {
	var v domain.Validator
	if !query.LabelKeyRE.MatchString(in.Key) {
		v.Add("key", "must be lowercase letters, digits and _, starting with a letter, up to 32 characters")
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" && query.LabelKeyRE.MatchString(in.Key) {
		in.Name = TitleCase(in.Key)
	}
	if len([]rune(in.Name)) > 80 {
		v.Add("name", "must be at most 80 characters")
	}
	if in.Type == "" {
		in.Type = "text"
	}
	if !slices.Contains(Types, in.Type) {
		v.Add("type", "must be one of %s", strings.Join(Types, ", "))
	}
	if !icons.ValidName(in.Icon) {
		v.Add("icon", icons.Message)
	}
	domain.CheckIconStyle(&v, in.IconStyle)
	if len(in.Values) > 100 {
		v.Add("values", "at most 100 values")
	}
	seen := map[string]bool{}
	for i := range in.Values {
		val := &in.Values[i]
		val.Value = strings.TrimSpace(val.Value)
		if val.Value == "" || len([]rune(val.Value)) > 200 {
			v.Add("values", "each value must be 1-200 characters")
		}
		if seen[val.Value] {
			v.Add("values", "%q is listed twice", val.Value)
		}
		seen[val.Value] = true
		if val.Name == "" {
			val.Name = val.Value
		}
		if val.Color == "" {
			val.Color = "neutral"
		}
		if !domain.ValidColor(val.Color) {
			v.Add("values", "color must be one of %s", strings.Join(domain.Colors, ", "))
		}
	}
	if in.Values == nil {
		in.Values = []LabelValue{}
	}
	return v.Err()
}

func record(ctx context.Context, tx *store.Tx, now time.Time, ev *events.Recorder, kind events.Kind, action, id, key string, rev int64) error {
	if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindLabelKey, ID: id, Action: action}); err != nil {
		return err
	}
	return ev.Append(ctx, tx, now, kind, id, LabelKeyEvent{ID: id, Key: key, Revision: rev})
}

// Create adds a label key.
func (s *Service) Create(ctx context.Context, in LabelKeyInput) (*LabelKey, error) {
	if err := s.validate(&in); err != nil {
		return nil, err
	}
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		id = ids.NewAt(ids.LabelKey, now)
		pos, err := position(ctx, tx, in.Position)
		if err != nil {
			return err
		}
		vals, _ := json.Marshal(in.Values)
		if _, err := tx.ExecContext(ctx, `INSERT INTO label_keys(id, key, name, type, icon, icon_style, values_json, position, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, in.Key, in.Name, in.Type, in.Icon, domain.IconStyleOr(in.IconStyle, icons.IconStyle{}).Encode(), string(vals), pos, domain.MS(now), domain.MS(now)); err != nil {
			if domain.IsUnique(err) {
				return domain.Invalid("key", "a label key %q already exists; update it instead", in.Key)
			}
			return err
		}
		if err := domain.Audit(ctx, tx, now, "label_key.create", "label_key", id, map[string]any{"key": in.Key}); err != nil {
			return err
		}
		return record(ctx, tx, now, s.Events, EvCreated, changes.Created, id, in.Key, 1)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func position(ctx context.Context, q store.Execer, p *int) (int, error) {
	if p != nil {
		return *p, nil
	}
	var n int
	err := q.QueryRowContext(ctx, `SELECT coalesce(max(position) + 1, 0) FROM label_keys`).Scan(&n)
	return n, err
}

// Update replaces a label key's editable fields; the key itself is fixed.
func (s *Service) Update(ctx context.Context, idOrKey string, rev int64, in LabelKeyInput) (*LabelKey, error) {
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, idOrKey)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if in.Key != "" && in.Key != cur.Key {
			return domain.Invalid("key", "a label key cannot be renamed; create a new key and relabel the items")
		}
		in.Key = cur.Key
		if err := s.validate(&in); err != nil {
			return err
		}
		pos := cur.Position
		if in.Position != nil {
			pos = *in.Position
		}
		id = cur.ID
		vals, _ := json.Marshal(in.Values)
		if _, err := tx.ExecContext(ctx, `UPDATE label_keys SET name = ?, type = ?, icon = ?, icon_style = ?, values_json = ?, position = ?, updated_at = ?,
			revision = revision + 1 WHERE id = ?`, in.Name, in.Type, in.Icon, domain.IconStyleOr(in.IconStyle, cur.IconStyle).Encode(), string(vals), pos, domain.MS(now), id); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "label_key.update", "label_key", id, map[string]any{"key": cur.Key}); err != nil {
			return err
		}
		return record(ctx, tx, now, s.Events, EvUpdated, changes.Updated, id, cur.Key, cur.Revision+1)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Delete removes a label key definition. Labels on items are kept.
func (s *Service) Delete(ctx context.Context, idOrKey string, rev int64) error {
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, idOrKey)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM label_keys WHERE id = ?`, cur.ID); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "label_key.delete", "label_key", cur.ID, map[string]any{"key": cur.Key}); err != nil {
			return err
		}
		return record(ctx, tx, now, s.Events, EvDeleted, changes.Deleted, cur.ID, cur.Key, 0)
	})
}

// EnsureKeysTx creates missing label keys (type text, title-cased name)
// inside an item's transaction.
func EnsureKeysTx(ctx context.Context, tx *store.Tx, now time.Time, ev *events.Recorder, keys []string) error {
	for _, key := range keys {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM label_keys WHERE key = ?`, key).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		pos, err := position(ctx, tx, nil)
		if err != nil {
			return err
		}
		id := ids.NewAt(ids.LabelKey, now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO label_keys(id, key, name, type, position, created_at, updated_at) VALUES (?, ?, ?, 'text', ?, ?, ?)`,
			id, key, TitleCase(key), pos, domain.MS(now), domain.MS(now)); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "label_key.create", "label_key", id, map[string]any{"key": key, "auto": true}); err != nil {
			return err
		}
		if err := record(ctx, tx, now, ev, EvCreated, changes.Created, id, key, 1); err != nil {
			return err
		}
	}
	return nil
}

// Values returns the values of a key on visible items, most used first.
func (s *Service) Values(ctx context.Context, key string, limit int) ([]LabelFacet, error) {
	vis, args := domain.VisibleItems(ctx, "i")
	return store.Query(ctx, s.DB.R, scanFacet, `SELECT l.value, count(*) AS n FROM item_labels l JOIN items i ON i.id = l.item_id
		WHERE l.key = ? AND `+vis+` GROUP BY l.value ORDER BY n DESC, l.value LIMIT ?`, append(append([]any{key}, args...), limit)...)
}

func scanFacet(sc store.Scanner) (LabelFacet, error) {
	var f LabelFacet
	return f, sc.Scan(&f.Value, &f.Count)
}

// TagCount is a tag with its number of visible items.
type TagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// Tags returns tags on visible items, most used first.
func (s *Service) Tags(ctx context.Context, prefix string, limit int) ([]TagCount, error) {
	vis, args := domain.VisibleItems(ctx, "i")
	return store.Query(ctx, s.DB.R, func(sc store.Scanner) (TagCount, error) {
		var t TagCount
		return t, sc.Scan(&t.Tag, &t.Count)
	}, `SELECT t.tag, count(*) AS n FROM item_tags t JOIN items i ON i.id = t.item_id WHERE t.tag LIKE ? ESCAPE '\' AND `+vis+`
		GROUP BY t.tag ORDER BY n DESC, t.tag LIMIT ?`, append(append([]any{likePrefix(prefix)}, args...), limit)...)
}

// MentionCount is a handle with its number of visible items, and the person
// behind it when the handle belongs to one.
type MentionCount struct {
	Handle      string `json:"handle"`
	Count       int    `json:"count"`
	PersonID    string `json:"person_id,omitempty" doc:"The person with this handle; absent for handles nobody has."`
	DisplayName string `json:"display_name,omitempty"`
	Kind        string `json:"kind,omitempty" enum:"human,webhook," doc:"human (a user) or webhook (a persona); absent for unknown handles."`
}

// Mentions returns every person plus the other handles mentioned on visible
// items: people first, then by use (most first) and handle.
func (s *Service) Mentions(ctx context.Context, prefix string, limit int) ([]MentionCount, error) {
	vis, args := domain.VisibleItems(ctx, "i")
	like := likePrefix(prefix)
	all := append(append([]any{like}, args...), like, like, limit)
	return store.Query(ctx, s.DB.R, func(sc store.Scanner) (MentionCount, error) {
		var m MentionCount
		return m, sc.Scan(&m.Handle, &m.Count, &m.PersonID, &m.DisplayName, &m.Kind)
	}, `WITH c AS (SELECT m.handle, count(*) AS n FROM item_mentions m JOIN items i ON i.id = m.item_id
			WHERE m.handle LIKE ? ESCAPE '\' AND `+vis+` GROUP BY m.handle)
		SELECT handle, n, person_id, display_name, kind FROM (
			SELECT c.handle, c.n, coalesce(p.id, '') AS person_id, coalesce(p.display_name, '') AS display_name, coalesce(p.kind, '') AS kind
				FROM c LEFT JOIN people p ON p.handle = c.handle
			UNION ALL
			SELECT p.handle, 0, p.id, p.display_name, p.kind FROM people p
				WHERE (p.handle LIKE ? ESCAPE '\' OR lower(p.display_name) LIKE ? ESCAPE '\') AND p.handle NOT IN (SELECT handle FROM c))
		ORDER BY person_id = '', n DESC, handle LIMIT ?`, all...)
}

func likePrefix(p string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(strings.ToLower(strings.TrimLeft(p, "#@"))) + "%"
}
