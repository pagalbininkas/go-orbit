package views

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// MaxArrange bounds the folders and the views one arrange call lists.
const MaxArrange = 200

// Arrangement lists the children of one folder in the order they should have.
type Arrangement struct {
	// FolderID is the folder that gets the children; "" is the top level.
	FolderID string
	Folders  []string // folder ids
	Views    []string // view ids or slugs
}

// Arranged is the caller's views and folders after an arrangement.
type Arranged struct {
	Views   []View   `json:"views" doc:"Every view you can see, as list-views."`
	Folders []Folder `json:"folders" doc:"Every folder you can see, as list-view-folders."`
}

// Subtree counts what is inside a folder, at any depth, from the caller's
// side.
type Subtree struct {
	Folders        int `json:"folders" doc:"Folders inside this one, at any depth."`
	OwnViews       int `json:"own_views" doc:"Your views filed in this folder or below."`
	OtherViews     int `json:"other_views" doc:"Views shared with you that you filed in this folder or below."`
	SharedOutViews int `json:"shared_out_views" doc:"Of your views, those shared with other people."`
}

// subtreeOf counts the contents of the folder id for its owner.
func subtreeOf(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id, owner string) (*Subtree, error) {
	const sub = `WITH RECURSIVE sub(id, lvl) AS (
			SELECT id, 1 FROM view_folders WHERE id = ?
			UNION ALL
			SELECT f.id, s.lvl + 1 FROM view_folders f JOIN sub s ON f.parent_id = s.id WHERE s.lvl <= ?)`
	out := &Subtree{}
	if err := q.QueryRowContext(ctx, sub+` SELECT count(*) - 1 FROM sub`, id, MaxFolderDepth+1).Scan(&out.Folders); err != nil {
		return nil, err
	}
	err := q.QueryRowContext(ctx, sub+` SELECT count(*), coalesce(sum(v.shared_with <> '[]'), 0) FROM views v
		WHERE NOT v.system AND v.owner_id = ? AND v.folder_id IN (SELECT id FROM sub)`, id, MaxFolderDepth+1, owner).Scan(&out.OwnViews, &out.SharedOutViews)
	if err != nil {
		return nil, err
	}
	from, args := fromFor(owner)
	vis, vargs := visibleFor(owner)
	place, pargs := placementFor(owner)
	args = append(append(append(append([]any{id, MaxFolderDepth + 1}, args...), vargs...), pargs...), owner)
	err = q.QueryRowContext(ctx, sub+` SELECT count(*) FROM `+from+`
		WHERE NOT v.system AND `+vis+` AND `+place+` IN (SELECT id FROM sub) AND v.owner_id IS NOT ?`, args...).Scan(&out.OtherViews)
	return out, err
}

// Arrange makes the listed folders and views the children of one folder, in
// this order (positions 1..n for each kind), moving any that were elsewhere.
// Siblings that are not listed follow them (n+1.. in their current order), so
// no two siblings share a position. Your own views and folders move for
// everyone; views shared with you and the shared folders you see at the top
// of a share (share roots) move for you only. The target is one of your own
// folders or the top level; what is inside a folder shared with you stays
// where its owner put it. All of it happens in one transaction.
func (s *Service) Arrange(ctx context.Context, a Arrangement) (*Arranged, error) {
	uid, all := domain.Viewer(ctx)
	if all {
		return nil, domain.Invalid("user", "arranging belongs to a user")
	}
	if len(a.Folders)+len(a.Views) == 0 || len(a.Folders) > MaxArrange || len(a.Views) > MaxArrange {
		return nil, domain.Invalid("views", "list 1-%d folders and 1-%d views", MaxArrange, MaxArrange)
	}
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		if err := s.checkViewFolder(ctx, tx, uid, a.FolderID); err != nil {
			return err
		}
		movedFolders, err := s.arrangeFolders(ctx, tx, now, uid, a)
		if err != nil {
			return err
		}
		movedViews, err := s.arrangeViews(ctx, tx, now, uid, a)
		if err != nil {
			return err
		}
		moreFolders, moreViews, err := s.renumberUnlisted(ctx, tx, now, uid, a)
		if err != nil {
			return err
		}
		movedFolders, movedViews = append(movedFolders, moreFolders...), append(movedViews, moreViews...)
		if len(movedFolders)+len(movedViews) == 0 {
			return nil
		}
		target := a.FolderID
		if target == "" {
			target = "root"
		}
		return domain.Audit(ctx, tx, now, "view.arrange", "view_folder", target, map[string]any{"folders": movedFolders, "views": movedViews})
	})
	if err != nil {
		return nil, err
	}
	out := &Arranged{}
	if out.Views, err = s.List(ctx); err != nil {
		return nil, err
	}
	if out.Folders, err = s.ListFolders(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func isNotFound(err error) bool {
	var nf domain.NotFoundError
	return errors.As(err, &nf)
}

func field(name string, i int) string { return name + "[" + strconv.Itoa(i) + "]" }

func (s *Service) arrangeFolders(ctx context.Context, tx *store.Tx, now time.Time, uid string, a Arrangement) ([]string, error) {
	seen := map[string]bool{}
	moved := []string{}
	for i, ref := range a.Folders {
		if !strings.HasPrefix(ref, ids.ViewFolder+"_") {
			return nil, domain.Invalid(field("folders", i), "no folder %q", ref)
		}
		f, err := s.getFolder(ctx, tx, ref)
		if isNotFound(err) {
			return nil, domain.Invalid(field("folders", i), "no folder %q", ref)
		}
		if err != nil {
			return nil, err
		}
		if seen[f.ID] {
			return nil, domain.Invalid(field("folders", i), "listed twice")
		}
		seen[f.ID] = true
		if f.OwnerID != uid {
			placed, err := s.arrangeShareRoot(ctx, tx, now, uid, f.ID, a.FolderID, i)
			if err != nil {
				return nil, err
			}
			if placed {
				moved = append(moved, f.ID)
			}
			continue
		}
		oldParent, pos := deref(f.ParentID), i+1
		if oldParent == a.FolderID && f.Position == pos {
			continue
		}
		if oldParent != a.FolderID {
			if err := s.checkParent(ctx, tx, uid, f.ID, a.FolderID); err != nil {
				return nil, err
			}
		}
		wasShared, err := sharedFrom(ctx, tx, f.ID)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE view_folders SET parent_id = ?, position = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
			domain.NullString(a.FolderID), pos, domain.MS(now), f.ID); err != nil {
			return nil, err
		}
		isShared, err := sharedFrom(ctx, tx, f.ID)
		if err != nil {
			return nil, err
		}
		if err := recordFolder(ctx, tx, now, s.Events, EvFolderUpdated, changes.Updated, f.ID, uid, wasShared || isShared, f.Revision+1); err != nil {
			return nil, err
		}
		moved = append(moved, f.ID)
	}
	return moved, nil
}

// arrangeShareRoot places the folder id, shared with uid, as the i-th
// folder of parent for uid only. It must be one of uid's share roots;
// folders inside a share keep the owner's place. It reports whether the
// placement changed.
func (s *Service) arrangeShareRoot(ctx context.Context, tx *store.Tx, now time.Time, uid, id, parent string, i int) (bool, error) {
	root, err := isShareRoot(ctx, tx, uid, id)
	if err != nil {
		return false, err
	}
	if !root {
		return false, folderErr("folder_not_yours", field("folders", i), "a folder inside a folder shared with you stays where its owner put it")
	}
	pos := i + 1
	var curParent sql.NullString
	var curPos sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT parent_id, position FROM view_folder_prefs WHERE folder_id = ? AND user_id = ?`, id, uid).Scan(&curParent, &curPos)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil && curParent.String == parent && curPos.Valid && int(curPos.Int64) == pos {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO view_folder_prefs(folder_id, user_id, parent_id, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(folder_id, user_id) DO UPDATE SET parent_id = excluded.parent_id, position = excluded.position,
		updated_at = excluded.updated_at, revision = view_folder_prefs.revision + 1`,
		id, uid, domain.NullString(parent), pos, domain.MS(now), domain.MS(now)); err != nil {
		return false, err
	}
	return true, changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindViewFolder, ID: id, Action: changes.Updated, OwnerID: uid})
}

func (s *Service) arrangeViews(ctx context.Context, tx *store.Tx, now time.Time, uid string, a Arrangement) ([]string, error) {
	seen := map[string]bool{}
	moved := []string{}
	for i, ref := range a.Views {
		v, err := s.get(ctx, tx, ref)
		if isNotFound(err) {
			return nil, domain.Invalid(field("views", i), "no view %q", ref)
		}
		if err != nil {
			return nil, err
		}
		if v.System {
			return nil, domain.Invalid(field("views", i), "built-in views stay at the top; list custom views only")
		}
		if seen[v.ID] {
			return nil, domain.Invalid(field("views", i), "listed twice")
		}
		seen[v.ID] = true
		if inside, err := insideShare(ctx, tx, uid, v); err != nil {
			return nil, err
		} else if inside {
			return nil, folderErr("folder_not_yours", field("views", i), "a view inside a folder shared with you stays where its owner put it")
		}
		oldFolder, pos := deref(v.FolderID), i+1
		if oldFolder == a.FolderID && v.Position == pos {
			continue
		}
		if v.OwnerID != nil && *v.OwnerID == uid {
			inShared, err := inSharedFolder(ctx, tx, oldFolder, a.FolderID)
			if err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE views SET folder_id = ?, position = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
				domain.NullString(a.FolderID), pos, domain.MS(now), v.ID); err != nil {
				return nil, err
			}
			nv := *v
			if inShared {
				nv.SharedWith = []string{"*"} // the folder's recipients see the view move
			}
			if err := record(ctx, tx, now, s.Events, EvUpdated, changes.Updated, &nv, v.Revision+1); err != nil {
				return nil, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `INSERT INTO view_prefs(view_id, user_id, folder_id, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(view_id, user_id) DO UPDATE SET folder_id = excluded.folder_id, position = excluded.position,
				updated_at = excluded.updated_at, revision = view_prefs.revision + 1`,
				v.ID, uid, domain.NullString(a.FolderID), pos, domain.MS(now), domain.MS(now)); err != nil {
				return nil, err
			}
			if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindView, ID: v.ID, Action: changes.Updated, OwnerID: uid}); err != nil {
				return nil, err
			}
		}
		moved = append(moved, v.ID)
	}
	return moved, nil
}

// MaxFolderAllItems bounds the views whose filters a folder's All items
// combines.
const MaxFolderAllItems = 50

// FolderFilters returns the filters of every custom view the caller sees in
// folder id or any folder below it in their tree (for a folder shared with
// them: the owner's views there; for their own: their views and the views
// shared with them that they filed there, and the shared folders they placed
// there). Not found when they cannot see the folder; folder_too_large above
// MaxFolderAllItems views.
func (s *Service) FolderFilters(ctx context.Context, id string) ([]string, error) {
	tree, err := s.folderTree(ctx, s.DB.R)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(tree, func(f Folder) bool { return f.ID == id }) {
		return nil, domain.NotFound("view folder")
	}
	in := map[string]bool{}
	for _, f := range subtreeIDs(tree, id) {
		in[f] = true
	}
	list, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	filters := []string{}
	for _, v := range list {
		if !v.System && in[deref(v.FolderID)] {
			filters = append(filters, v.Filter)
		}
	}
	if len(filters) > MaxFolderAllItems {
		return nil, folderErr("folder_too_large", "folder", "All items combines at most 50 views; open a folder inside this one")
	}
	return filters, nil
}

// ListIn returns the custom views the caller placed directly in folder (an
// id, or "" for the top level, which also holds the built-in views).
func (s *Service) ListIn(ctx context.Context, folder string) ([]View, error) {
	if folder != "" {
		if _, err := s.getFolder(ctx, s.DB.R, folder); err != nil {
			return nil, err
		}
	}
	list, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	out := list[:0]
	for _, v := range list {
		if deref(v.FolderID) == folder {
			out = append(out, v)
		}
	}
	return out, s.counts(ctx, out)
}

// renumberUnlisted gives the caller's own folders and the views they see (own
// or shared in) that sit in the target folder but were not listed the positions n+1.. after the listed
// ones, keeping their current order, and writes only the rows whose position
// changes. It returns the ids it changed.
func (s *Service) renumberUnlisted(ctx context.Context, tx *store.Tx, now time.Time, uid string, a Arrangement) (folders, views []string, err error) {
	folders, views = []string{}, []string{}
	listedF, listedV := map[string]bool{}, map[string]bool{}
	for _, id := range a.Folders {
		listedF[id] = true
	}
	for _, ref := range a.Views {
		v, err := s.get(ctx, tx, ref)
		if err != nil {
			return nil, nil, err
		}
		listedV[v.ID] = true
	}
	type sib struct {
		id, kind string // kind: "own" or "pref" for views
		pos      int
	}
	read := func(q string, args ...any) ([]sib, error) {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []sib
		for rows.Next() {
			var x sib
			if err := rows.Scan(&x.id, &x.kind, &x.pos); err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, rows.Err()
	}

	// Folders: the caller's own, and the share roots they placed here.
	roots, rargs := shareRootsFor(uid)
	fs, err := read(`SELECT id, kind, pos FROM (
			SELECT id, 'own' AS kind, position AS pos, name FROM view_folders WHERE owner_id = ? AND parent_id IS ?
			UNION ALL
			SELECT fp.folder_id, 'pref', fp.position, f.name FROM view_folder_prefs fp JOIN view_folders f ON f.id = fp.folder_id
				WHERE fp.user_id = ? AND fp.parent_id IS ? AND fp.position IS NOT NULL AND fp.folder_id IN (`+roots+`))
		ORDER BY pos, name COLLATE NOCASE, id`, append([]any{uid, domain.NullString(a.FolderID), uid, domain.NullString(a.FolderID)}, rargs...)...)
	if err != nil {
		return nil, nil, err
	}
	n := 0
	for _, x := range fs {
		if listedF[x.id] {
			continue
		}
		n++
		pos := len(a.Folders) + n
		if x.pos == pos {
			continue
		}
		if x.kind == "pref" {
			if _, err := tx.ExecContext(ctx, `UPDATE view_folder_prefs SET position = ?, updated_at = ?, revision = revision + 1 WHERE folder_id = ? AND user_id = ?`,
				pos, domain.MS(now), x.id, uid); err != nil {
				return nil, nil, err
			}
			if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindViewFolder, ID: x.id, Action: changes.Updated, OwnerID: uid}); err != nil {
				return nil, nil, err
			}
			folders = append(folders, x.id)
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE view_folders SET position = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`, pos, domain.MS(now), x.id); err != nil {
			return nil, nil, err
		}
		f, err := s.getFolder(ctx, tx, x.id)
		if err != nil {
			return nil, nil, err
		}
		shared, err := sharedFrom(ctx, tx, x.id)
		if err != nil {
			return nil, nil, err
		}
		if err := recordFolder(ctx, tx, now, s.Events, EvFolderUpdated, changes.Updated, x.id, uid, shared, f.Revision); err != nil {
			return nil, nil, err
		}
		folders = append(folders, x.id)
	}

	// Views: the caller's own, and the shared-in ones they filed here.
	// Same siblings, placement and order as the list: shared-in views without
	// a position of their own count at the owner's.
	from, fargs := fromFor(uid)
	vis, vargs := visibleFor(uid)
	place, pargs := placementFor(uid)
	vs, err := read(`SELECT v.id, CASE WHEN v.owner_id = ? THEN 'own' ELSE 'pref' END, coalesce(p.position, v.position)
		FROM `+from+` WHERE NOT v.system AND `+vis+` AND `+place+` IS ?
		ORDER BY 3, v.name COLLATE NOCASE, v.id`, append(append(append(append([]any{uid}, fargs...), vargs...), pargs...), domain.NullString(a.FolderID))...)
	if err != nil {
		return nil, nil, err
	}
	n = 0
	for _, x := range vs {
		if listedV[x.id] {
			continue
		}
		n++
		pos := len(a.Views) + n
		if x.pos == pos {
			continue
		}
		if x.kind == "own" {
			if _, err := tx.ExecContext(ctx, `UPDATE views SET position = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`, pos, domain.MS(now), x.id); err != nil {
				return nil, nil, err
			}
			v, err := s.get(ctx, tx, x.id)
			if err != nil {
				return nil, nil, err
			}
			if err := record(ctx, tx, now, s.Events, EvUpdated, changes.Updated, v, v.Revision); err != nil {
				return nil, nil, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `INSERT INTO view_prefs(view_id, user_id, folder_id, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(view_id, user_id) DO UPDATE SET position = excluded.position, updated_at = excluded.updated_at, revision = view_prefs.revision + 1`,
				x.id, uid, domain.NullString(a.FolderID), pos, domain.MS(now), domain.MS(now)); err != nil {
				return nil, nil, err
			}
			if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindView, ID: x.id, Action: changes.Updated, OwnerID: uid}); err != nil {
				return nil, nil, err
			}
		}
		views = append(views, x.id)
	}
	return folders, views, nil
}
