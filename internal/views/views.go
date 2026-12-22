// Package views manages saved views: a filter expression, layout, grouping,
// sort and display options. The four system views (inbox, today, upcoming,
// anytime) are seeded rows that use the same filter engine; they cannot be
// deleted and their slug is fixed.
//
// A custom view belongs to its creator and is visible to them, to the
// users listed in shared_with and to the users its folder (or a folder above
// it) is shared with; system views are visible to everyone. Only the owner
// changes a custom view; any user with items.write may adjust a system view's
// presentation.
package views

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/icons"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/query"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Layouts are the supported layouts.
var Layouts = []string{"list", "board", "table", "gallery", "timeline", "aisle", "grid"}

// SystemSlugs are reserved for the seeded views.
var SystemSlugs = []string{"inbox", "today", "upcoming", "anytime"}

// Events.
var (
	EvCreated = events.Register(events.Kind{Entity: "view", Action: "created", Version: 1, Trigger: "A view is created.", Example: ViewEvent{}})
	EvUpdated = events.Register(events.Kind{Entity: "view", Action: "updated", Version: 1, Trigger: "A view is changed.", Example: ViewEvent{}})
	EvDeleted = events.Register(events.Kind{Entity: "view", Action: "deleted", Version: 1, Trigger: "A custom view is deleted.", Example: ViewEvent{}})
)

// ViewEvent is the payload of view events.
type ViewEvent struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	Revision int64  `json:"revision,omitempty"`
}

// View is a saved view.
type View struct {
	ID            string          `json:"id"`
	OwnerID       *string         `json:"owner_id" doc:"Creator; null for system views."`
	Slug          string          `json:"slug"`
	Name          string          `json:"name"`
	Icon          string          `json:"icon"`
	IconStyle     icons.IconStyle `json:"icon_style" doc:"How the icon is drawn: colour, rotation and flips."`
	Description   string          `json:"description"`
	Filter        string          `json:"filter" doc:"Filter expression (see the filter language)."`
	Layout        string          `json:"layout" enum:"list,board,table,gallery,timeline,aisle,grid"`
	GroupBy       string          `json:"group_by" doc:"\"\", status, source, due, or labels.<key>."`
	Sort          string          `json:"sort" doc:"field:asc|desc; empty means created_at:desc."`
	VisibleFields []string        `json:"visible_fields"`
	Options       map[string]any  `json:"options"`
	System        bool            `json:"system"`
	Position      int             `json:"position"`
	SharedWith    []string        `json:"shared_with" doc:"User ids this view is shared with. Only its owner sees the whole list; anyone else sees only themselves, if listed."`
	FolderID      *string         `json:"folder_id" doc:"Your folder for this view: the owner's folder for their own view and inside a folder shared with you, your own placement for a view shared with you directly; null at the top level and for built-in views."`
	Personalized  bool            `json:"personalized" doc:"Built-in views: you saved your own layout, group_by, sort, visible_fields or options (reset with reset-view-preferences)."`
	ItemCount     int             `json:"item_count" doc:"Items matching the filter that you can see."`
	Revision      int64           `json:"revision"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// ViewInput creates or replaces a view.
type ViewInput struct {
	Slug          string           `json:"slug,omitempty" maxLength:"64" doc:"URL name; derived from the name when omitted. Cannot change on system views."`
	Name          string           `json:"name" minLength:"1" maxLength:"80"`
	Icon          string           `json:"icon,omitempty" maxLength:"128" doc:"Icon: a lucide name (flame) or any Iconify name set:name (tabler:plane, simple-icons:github); empty for the default."`
	IconStyle     *icons.IconStyle `json:"icon_style,omitempty" doc:"How the icon is drawn: colour, rotation and flips. Omitted: unchanged on update, the default on create; {} resets it. Sent fields replace the whole style."`
	Description   string           `json:"description,omitempty" maxLength:"500"`
	Filter        string           `json:"filter,omitempty" maxLength:"2000" doc:"Filter expression; validated on write."`
	Layout        string           `json:"layout,omitempty" enum:"list,board,table,gallery,timeline,aisle,grid," doc:"Defaults to list."`
	GroupBy       string           `json:"group_by,omitempty" maxLength:"64"`
	Sort          string           `json:"sort,omitempty" maxLength:"64"`
	VisibleFields []string         `json:"visible_fields,omitempty" maxItems:"30"`
	Options       map[string]any   `json:"options,omitempty"`
	Position      *int             `json:"position,omitempty" minimum:"0"`
	SharedWith    []string         `json:"shared_with,omitempty" maxItems:"50"`
	FolderID      *string          `json:"folder_id,omitempty" maxLength:"64" doc:"Your folder for the view (vfd_…), \"\" for the top level; omitted keeps the view where it is. A new or moved view goes last in the folder unless a position is given. Moving your view into a shared folder (or a folder inside one) shares it with that folder's people; moving it out stops that. On a view shared with you it files the view for you only, in your own folders; a view inside a folder shared with you stays where its owner put it. Built-in views cannot be put in folders."`
}

// Service manages views.
type Service struct{ domain.Deps }

// New creates the service.
func New(d domain.Deps) *Service { return &Service{Deps: d} }

// cols read a view as the caller sees it: the caller's preferences (p, see
// fromFor) override the presentation of built-in views and the position of
// views shared with them; the revision of a built-in view or a view shared
// with the caller includes the caller's preference revision, so its ETag
// changes with either. The caller's folder is added by selectView.
const cols = `v.id, v.owner_id, v.slug, v.name, v.icon, v.icon_style, v.description, v.filter, coalesce(p.layout, v.layout), coalesce(p.group_by, v.group_by),
	coalesce(p.sort, v.sort), coalesce(p.visible_fields, v.visible_fields), coalesce(p.options, v.options), v.system, coalesce(p.position, v.position),
	v.shared_with, v.created_at, max(v.updated_at, coalesce(p.updated_at, 0)),
	v.revision + CASE WHEN p.user_id IS NOT v.owner_id THEN coalesce(p.revision, 0) ELSE 0 END,
	coalesce(p.layout IS NOT NULL OR p.group_by IS NOT NULL OR p.sort IS NOT NULL OR p.visible_fields IS NOT NULL OR p.options IS NOT NULL, 0)`

// placement returns the caller's folder of a view (alias v, with their
// prefs p): see placementFor; the view's folder for the system principal.
func placement(ctx context.Context) (string, []any) {
	uid, all := domain.Viewer(ctx)
	if all {
		return "v.folder_id", nil
	}
	return placementFor(uid)
}

// selectView returns "SELECT cols, folder FROM …" and its arguments.
func selectView(ctx context.Context) (string, []any) {
	uid, _ := domain.Viewer(ctx)
	place, args := placement(ctx)
	from, fargs := fromFor(uid)
	return `SELECT ` + cols + `, ` + place + ` FROM ` + from, append(args, fargs...)
}

func scan(sc store.Scanner) (View, error) {
	var v View
	var owner sql.NullString
	var fields, opts, shared, style string
	var folder sql.NullString
	var created, updated int64
	err := sc.Scan(&v.ID, &owner, &v.Slug, &v.Name, &v.Icon, &style, &v.Description, &v.Filter, &v.Layout, &v.GroupBy, &v.Sort, &fields, &opts,
		&v.System, &v.Position, &shared, &created, &updated, &v.Revision, &v.Personalized, &folder)
	if owner.Valid {
		v.OwnerID = &owner.String
	}
	if folder.Valid {
		v.FolderID = &folder.String
	}
	v.IconStyle = icons.DecodeStyle(style)
	v.VisibleFields, v.Options, v.SharedWith = []string{}, map[string]any{}, []string{}
	_ = json.Unmarshal([]byte(fields), &v.VisibleFields)
	_ = json.Unmarshal([]byte(opts), &v.Options)
	_ = json.Unmarshal([]byte(shared), &v.SharedWith)
	v.CreatedAt, v.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	return v, err
}

// visible returns the predicate for views the caller can see.
func visible(ctx context.Context) (string, []any) {
	uid, all := domain.Viewer(ctx)
	if all {
		return "1", nil
	}
	return visibleFor(uid)
}

// Env returns the filter environment for the caller.
func (s *Service) Env(ctx context.Context) query.Env {
	uid, _ := domain.Viewer(ctx)
	return query.Env{Now: s.Clock.Now(), Loc: s.Loc, UserID: uid}
}

// List returns visible views: system views first (in their fixed order),
// then custom views by the caller's position and name.
func (s *Service) List(ctx context.Context) ([]View, error) {
	list, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	return list, s.counts(ctx, list)
}

// list returns the visible views without their item counts.
func (s *Service) list(ctx context.Context) ([]View, error) {
	vis, args := visible(ctx)
	sel, sargs := selectView(ctx)
	list, err := store.Query(ctx, s.DB.R, scan, sel+` WHERE `+vis+`
		ORDER BY v.system DESC, CASE WHEN v.system THEN v.position ELSE coalesce(p.position, v.position) END, v.name COLLATE NOCASE, v.id`,
		append(sargs, args...)...)
	for i := range list {
		maskShares(ctx, &list[i])
	}
	return list, err
}

// maskShares keeps the other people a view is shared with from anyone but
// its owner: a recipient (directly or through a shared folder) sees only
// themselves in shared_with, if they are listed.
func maskShares(ctx context.Context, v *View) {
	uid, all := domain.Viewer(ctx)
	if all || v.OwnerID == nil || *v.OwnerID == uid {
		return
	}
	if slices.Contains(v.SharedWith, uid) {
		v.SharedWith = []string{uid}
	} else {
		v.SharedWith = []string{}
	}
}

// counts fills in the item count of each view.
func (s *Service) counts(ctx context.Context, list []View) (err error) {
	for i := range list {
		if list[i].ItemCount, err = s.count(ctx, list[i].Filter); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) count(ctx context.Context, filter string) (int, error) {
	w, err := query.Compile(filter, s.Env(ctx))
	if err != nil {
		return 0, nil //nolint:nilerr // a stored filter that no longer compiles counts nothing; it was valid when saved
	}
	vis, args := domain.VisibleItems(ctx, "i")
	var n int
	err = s.DB.R.QueryRowContext(ctx, `SELECT count(*) FROM items i WHERE `+vis+` AND (`+w.SQL+`)`, append(args, w.Args...)...).Scan(&n)
	return n, err
}

func (s *Service) get(ctx context.Context, q store.Execer, idOrSlug string) (*View, error) {
	vis, args := visible(ctx)
	uid, _ := domain.Viewer(ctx)
	sel, sargs := selectView(ctx)
	var v View
	var err error
	if strings.HasPrefix(idOrSlug, ids.View+"_") {
		v, err = scan(q.QueryRowContext(ctx, sel+` WHERE v.id = ? AND `+vis, append(append(sargs, idOrSlug), args...)...))
	} else {
		// The caller's own view wins over a system view, which wins over a shared one.
		v, err = scan(q.QueryRowContext(ctx, sel+` WHERE v.slug = ? AND `+vis+`
			ORDER BY coalesce(v.owner_id = ?, 0) DESC, v.system DESC, v.created_at LIMIT 1`, append(append(append(sargs, idOrSlug), args...), uid)...))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("view")
	}
	if err != nil {
		return nil, err
	}
	maskShares(ctx, &v)
	return &v, nil
}

// Get returns a view by id or slug, with its item count.
func (s *Service) Get(ctx context.Context, idOrSlug string) (*View, error) {
	v, err := s.get(ctx, s.DB.R, idOrSlug)
	if err != nil {
		return nil, err
	}
	v.ItemCount, err = s.count(ctx, v.Filter)
	return v, err
}

var (
	slugRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	fieldRE = regexp.MustCompile(`^[a-z_]{1,32}(\.[a-z][a-z0-9_]{0,31})?$`)
)

// Slugify derives a slug from a name.
func Slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 64 {
		out = strings.Trim(out[:64], "-")
	}
	if out == "" {
		out = "view"
	}
	return out
}

// FilterError reports an invalid filter with its position (UTF-16 units).
func FilterError(err error) error {
	var qe *query.Error
	if errors.As(err, &qe) {
		return api.Errorf(http.StatusUnprocessableEntity, "invalid_filter", "filter: "+qe.Message).WithDetails(map[string]any{
			"fields": []api.FieldError{api.Field("filter", qe.Message)}, "position": qe.Position})
	}
	return err
}

// ValidateGroupBy checks a group_by value.
func ValidateGroupBy(g string) bool {
	switch g {
	case "", "status", "source", "due":
		return true
	}
	key, ok := strings.CutPrefix(g, "labels.")
	return ok && query.LabelKeyRE.MatchString(key)
}

func (s *Service) validate(ctx context.Context, q store.Execer, in *ViewInput, system bool) error {
	if err := query.Validate(in.Filter); err != nil {
		return FilterError(err)
	}
	var v domain.Validator
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len([]rune(in.Name)) > 80 {
		v.Add("name", "must be 1-80 characters")
	}
	if in.Slug == "" {
		in.Slug = Slugify(in.Name)
	}
	if !slugRE.MatchString(in.Slug) {
		v.Add("slug", "must be lowercase letters, digits and -, up to 64 characters")
	}
	if !system && slices.Contains(SystemSlugs, in.Slug) {
		v.Add("slug", "%q is reserved for a built-in view", in.Slug)
	}
	if !icons.ValidName(in.Icon) {
		v.Add("icon", icons.Message)
	}
	domain.CheckIconStyle(&v, in.IconStyle)
	if len([]rune(in.Description)) > 500 {
		v.Add("description", "must be at most 500 characters")
	}
	if in.Layout == "" {
		in.Layout = "list"
	}
	if !slices.Contains(Layouts, in.Layout) {
		v.Add("layout", "must be one of %s", strings.Join(Layouts, ", "))
	}
	if !ValidateGroupBy(in.GroupBy) {
		v.Add("group_by", "must be empty, status, source, due or labels.<key>")
	}
	if in.Sort != "" {
		if srt, err := query.ParseSort(in.Sort); err != nil || srt.Field == "distance" || srt.Field == "relevance" {
			v.Add("sort", "must be field:asc|desc with field created_at, updated_at, due_at, start_at, title, sort_key or labels.<key>")
		} else {
			in.Sort = srt.String()
		}
	}
	if in.VisibleFields == nil {
		in.VisibleFields = []string{}
	}
	for _, f := range in.VisibleFields {
		if !fieldRE.MatchString(f) {
			v.Add("visible_fields", "%q is not a field name", f)
		}
	}
	if in.Options == nil {
		in.Options = map[string]any{}
	}
	if b, _ := json.Marshal(in.Options); len(b) > 8<<10 {
		v.Add("options", "must be at most 8 KiB of JSON")
	}
	if in.SharedWith == nil {
		in.SharedWith = []string{}
	}
	if system && len(in.SharedWith) > 0 {
		v.Add("shared_with", "built-in views are visible to everyone already")
	}
	for _, uid := range in.SharedWith {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = ?`, uid).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			v.Add("shared_with", "unknown user %q", uid)
		}
	}
	return v.Err()
}

// record appends the change row and event of a view change. The row is for
// the household when the view is shared, directly or (read as its owner
// reads it) through its folder, so recipients' clients refetch it.
func record(ctx context.Context, tx *store.Tx, now time.Time, ev *events.Recorder, kind events.Kind, action string, v *View, rev int64) error {
	owner := ""
	if v.OwnerID != nil {
		owner = *v.OwnerID
	}
	household := len(v.SharedWith) > 0
	if uid, all := domain.Viewer(ctx); !household && v.FolderID != nil && owner != "" && (all || uid == owner) {
		var err error
		if household, err = sharedFrom(ctx, tx, *v.FolderID); err != nil {
			return err
		}
	}
	c := changes.Change{Kind: changes.KindView, ID: v.ID, Action: action, OwnerID: owner, Household: household}
	if err := changes.Record(ctx, tx, now, c); err != nil {
		return err
	}
	return ev.Append(ctx, tx, now, kind, v.ID, ViewEvent{ID: v.ID, Slug: v.Slug, Revision: rev})
}

func marshal(in ViewInput) (fields, opts, shared string) {
	a, _ := json.Marshal(in.VisibleFields)
	b, _ := json.Marshal(in.Options)
	c, _ := json.Marshal(in.SharedWith)
	return string(a), string(b), string(c)
}

// Create adds a custom view owned by the caller.
func (s *Service) Create(ctx context.Context, in ViewInput) (*View, error) {
	uid, all := domain.Viewer(ctx)
	if all {
		return nil, domain.Invalid("owner", "views are created by a user")
	}
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		if err := s.validate(ctx, tx, &in, false); err != nil {
			return err
		}
		folder := deref(in.FolderID)
		if err := s.checkViewFolder(ctx, tx, uid, folder); err != nil {
			return err
		}
		id = ids.NewAt(ids.View, now)
		// Last among all the owner's views, so last in its folder too.
		pos := 0
		if in.Position != nil {
			pos = *in.Position
		} else if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(position) + 1, 0) FROM views WHERE owner_id = ?`, uid).Scan(&pos); err != nil {
			return err
		}
		fields, opts, shared := marshal(in)
		if _, err := tx.ExecContext(ctx, `INSERT INTO views(id, owner_id, slug, name, icon, icon_style, description, filter, layout, group_by, sort, visible_fields,
			options, position, shared_with, folder_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, uid, in.Slug, in.Name, in.Icon, domain.IconStyleOr(in.IconStyle, icons.IconStyle{}).Encode(), in.Description, in.Filter, in.Layout, in.GroupBy, in.Sort, fields, opts, pos, shared,
			domain.NullString(folder), domain.MS(now), domain.MS(now)); err != nil {
			if domain.IsUnique(err) {
				return domain.Invalid("slug", "you already have a view called %q", in.Slug)
			}
			return err
		}
		if err := domain.Audit(ctx, tx, now, "view.create", "view", id, map[string]any{"slug": in.Slug, "folder_id": folder}); err != nil {
			return err
		}
		next := &View{ID: id, OwnerID: &uid, Slug: in.Slug, SharedWith: in.SharedWith}
		if inShared, err := inSharedFolder(ctx, tx, folder); err != nil {
			return err
		} else if inShared {
			next.SharedWith = []string{"*"} // the folder's recipients see it too
		}
		return record(ctx, tx, now, s.Events, EvCreated, changes.Created, next, 1)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *Service) editable(ctx context.Context, v *View) error {
	uid, all := domain.Viewer(ctx)
	if all || v.System || (v.OwnerID != nil && *v.OwnerID == uid) {
		return nil
	}
	return domain.ConflictError{Message: "only the owner can change a shared view"}
}

// Update replaces a view's editable fields. System views keep their slug.
func (s *Service) Update(ctx context.Context, idOrSlug string, rev int64, in ViewInput) (*View, error) {
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, idOrSlug)
		if err != nil {
			return err
		}
		if err := s.editable(ctx, cur); err != nil {
			// A recipient may only file the view in their own folders.
			id = cur.ID
			uid, _ := domain.Viewer(ctx)
			return s.placeShared(ctx, tx, now, uid, cur, rev, in)
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if cur.System {
			if in.Slug != "" && in.Slug != cur.Slug {
				return domain.Invalid("slug", "the slug of a built-in view cannot change")
			}
			in.Slug = cur.Slug
			if deref(in.FolderID) != "" {
				return domain.Invalid("folder_id", "built-in views stay at the top and cannot be put in folders")
			}
		}
		if err := s.validate(ctx, tx, &in, cur.System); err != nil {
			return err
		}
		if uid, all := domain.Viewer(ctx); cur.System && !all {
			id = cur.ID
			return s.updateSystemForUser(ctx, tx, now, uid, cur, in)
		}
		owner := deref(cur.OwnerID)
		oldFolder, folder := deref(cur.FolderID), deref(cur.FolderID)
		if in.FolderID != nil {
			folder = *in.FolderID
		}
		pos := cur.Position
		if folder != oldFolder {
			if err := s.checkViewFolder(ctx, tx, owner, folder); err != nil {
				return err
			}
			if pos, err = nextViewPosition(ctx, tx, owner, folder); err != nil {
				return err
			}
		}
		// A move to another folder goes last there; a position that merely
		// repeats the current one (a full PUT sends it back) must not undo that.
		if in.Position != nil && (folder == oldFolder || *in.Position != cur.Position) {
			pos = *in.Position
		}
		id = cur.ID
		fields, opts, shared := marshal(in)
		if _, err := tx.ExecContext(ctx, `UPDATE views SET slug = ?, name = ?, icon = ?, icon_style = ?, description = ?, filter = ?, layout = ?, group_by = ?, sort = ?,
			visible_fields = ?, options = ?, position = ?, shared_with = ?, folder_id = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
			in.Slug, in.Name, in.Icon, domain.IconStyleOr(in.IconStyle, cur.IconStyle).Encode(), in.Description, in.Filter, in.Layout, in.GroupBy, in.Sort, fields, opts, pos, shared, domain.NullString(folder),
			domain.MS(now), id); err != nil {
			if domain.IsUnique(err) {
				return domain.Invalid("slug", "you already have a view called %q", in.Slug)
			}
			return err
		}
		details := map[string]any{"slug": in.Slug}
		if folder != oldFolder {
			details["folder_id"] = folder
		}
		if err := domain.Audit(ctx, tx, now, "view.update", "view", id, details); err != nil {
			return err
		}
		inShared, err := inSharedFolder(ctx, tx, oldFolder, folder)
		if err != nil {
			return err
		}
		next := *cur
		next.Slug = in.Slug
		if len(cur.SharedWith) > 0 || len(in.SharedWith) > 0 || inShared {
			// Tell users who lose access too.
			next.SharedWith = []string{"*"}
		}
		return record(ctx, tx, now, s.Events, EvUpdated, changes.Updated, &next, cur.Revision+1)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// updateSystemForUser applies a user's change to a built-in view: the
// presentation (layout, group_by, sort, visible_fields, options) is saved as
// the user's preference; name, icon, icon_style, description, filter and position are
// shared and change for everyone, only when they differ.
func (s *Service) updateSystemForUser(ctx context.Context, tx *store.Tx, now time.Time, uid string, cur *View, in ViewInput) error {
	pos := cur.Position
	if in.Position != nil {
		pos = *in.Position
	}
	style := domain.IconStyleOr(in.IconStyle, cur.IconStyle)
	if in.Name != cur.Name || in.Icon != cur.Icon || style != cur.IconStyle || in.Description != cur.Description || in.Filter != cur.Filter || pos != cur.Position {
		if _, err := tx.ExecContext(ctx, `UPDATE views SET name = ?, icon = ?, icon_style = ?, description = ?, filter = ?, position = ?, updated_at = ?,
			revision = revision + 1 WHERE id = ?`, in.Name, in.Icon, style.Encode(), in.Description, in.Filter, pos, domain.MS(now), cur.ID); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "view.update", "view", cur.ID, map[string]any{"slug": cur.Slug}); err != nil {
			return err
		}
		if err := record(ctx, tx, now, s.Events, EvUpdated, changes.Updated, cur, cur.Revision+1); err != nil {
			return err
		}
	}
	fields, opts, _ := marshal(in)
	curFields, _ := json.Marshal(cur.VisibleFields)
	curOpts, _ := json.Marshal(cur.Options)
	if in.Layout == cur.Layout && in.GroupBy == cur.GroupBy && in.Sort == cur.Sort && fields == string(curFields) && opts == string(curOpts) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO view_prefs(view_id, user_id, layout, group_by, sort, visible_fields, options, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(view_id, user_id) DO UPDATE SET layout = excluded.layout, group_by = excluded.group_by,
		sort = excluded.sort, visible_fields = excluded.visible_fields, options = excluded.options, updated_at = excluded.updated_at,
		revision = view_prefs.revision + 1`, cur.ID, uid, in.Layout, in.GroupBy, in.Sort, fields, opts, domain.MS(now), domain.MS(now)); err != nil {
		return err
	}
	if err := domain.Audit(ctx, tx, now, "view.prefs.update", "view", cur.ID, map[string]any{"slug": cur.Slug, "layout": in.Layout}); err != nil {
		return err
	}
	return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindView, ID: cur.ID, Action: changes.Updated, OwnerID: uid})
}

// ResetPreferences drops the caller's own layout, grouping, sort, fields and
// options of a built-in view (back to the shared ones). Their position for
// shared views is kept.
func (s *Service) ResetPreferences(ctx context.Context, idOrSlug string) (*View, error) {
	uid, all := domain.Viewer(ctx)
	if all {
		return nil, domain.Invalid("user", "view preferences belong to a user")
	}
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, idOrSlug)
		if err != nil {
			return err
		}
		id = cur.ID
		if !cur.Personalized {
			return nil
		}
		// The row stays (with a higher revision) so the view's ETag never
		// goes back to an earlier value.
		if _, err := tx.ExecContext(ctx, `UPDATE view_prefs SET layout = NULL, group_by = NULL, sort = NULL, visible_fields = NULL, options = NULL,
			updated_at = ?, revision = revision + 1 WHERE view_id = ? AND user_id = ?`, domain.MS(now), cur.ID, uid); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "view.prefs.reset", "view", cur.ID, map[string]any{"slug": cur.Slug}); err != nil {
			return err
		}
		return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindView, ID: cur.ID, Action: changes.Updated, OwnerID: uid})
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// MaxOrder bounds the views one reorder lists.
const MaxOrder = 200

// Order places custom views in the given order (positions 1..n). Views the
// caller owns get the new position for everyone who sees them; views shared
// with the caller get it as the caller's own preference, except inside a
// folder shared with them, where the owner's order stays (they are skipped).
// Built-in views keep their fixed place first; unlisted views keep their
// positions.
func (s *Service) Order(ctx context.Context, list []string) ([]View, error) {
	uid, all := domain.Viewer(ctx)
	if all {
		return nil, domain.Invalid("user", "view order belongs to a user")
	}
	if len(list) == 0 || len(list) > MaxOrder {
		return nil, domain.Invalid("ids", "list 1-%d view ids", MaxOrder)
	}
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		seen := map[string]bool{}
		var moved []string
		for i, ref := range list {
			field := "ids[" + strconv.Itoa(i) + "]"
			v, err := s.get(ctx, tx, ref)
			var nf domain.NotFoundError
			if errors.As(err, &nf) {
				return domain.Invalid(field, "no view %q", ref)
			}
			if err != nil {
				return err
			}
			if v.System {
				return domain.Invalid(field, "built-in views keep their place; list custom views only")
			}
			if seen[v.ID] {
				return domain.Invalid(field, "listed twice")
			}
			seen[v.ID] = true
			pos := i + 1
			if v.Position == pos {
				continue
			}
			if inside, err := insideShare(ctx, tx, uid, v); err != nil {
				return err
			} else if inside {
				continue
			}
			moved = append(moved, v.ID)
			if v.OwnerID != nil && *v.OwnerID == uid {
				if _, err := tx.ExecContext(ctx, `UPDATE views SET position = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
					pos, domain.MS(now), v.ID); err != nil {
					return err
				}
				if err := record(ctx, tx, now, s.Events, EvUpdated, changes.Updated, v, v.Revision+1); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO view_prefs(view_id, user_id, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(view_id, user_id) DO UPDATE SET position = excluded.position, updated_at = excluded.updated_at,
				revision = view_prefs.revision + 1`, v.ID, uid, pos, domain.MS(now), domain.MS(now)); err != nil {
				return err
			}
			if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindView, ID: v.ID, Action: changes.Updated, OwnerID: uid}); err != nil {
				return err
			}
		}
		if len(moved) == 0 {
			return nil
		}
		return domain.Audit(ctx, tx, now, "view.reorder", "view", moved[0], map[string]any{"moved": moved})
	})
	if err != nil {
		return nil, err
	}
	return s.List(ctx)
}

// Delete removes a custom view. System views cannot be deleted.
func (s *Service) Delete(ctx context.Context, idOrSlug string, rev int64) error {
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, idOrSlug)
		if err != nil {
			return err
		}
		if cur.System {
			return domain.Conflict("built-in views cannot be deleted; change their layout or options instead")
		}
		if err := s.editable(ctx, cur); err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM views WHERE id = ?`, cur.ID); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "view.delete", "view", cur.ID, map[string]any{"slug": cur.Slug}); err != nil {
			return err
		}
		return record(ctx, tx, now, s.Events, EvDeleted, changes.Deleted, cur, 0)
	})
}
