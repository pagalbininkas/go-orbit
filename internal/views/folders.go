package views

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/icons"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Folder limits.
const (
	// MaxFolderDepth is the deepest a folder can be nested (a top-level
	// folder has depth 1).
	MaxFolderDepth = 4
	// MaxFolders bounds the folders one user owns.
	MaxFolders = 200
	// MaxFolderShares bounds a folder's shared_with list.
	MaxFolderShares = 50
	// MaxFolderDeleteViews bounds the views one delete-with-views removes.
	MaxFolderDeleteViews = 200
)

// Folder events.
var (
	EvFolderCreated = events.Register(events.Kind{Entity: "view_folder", Action: "created", Version: 1, Trigger: "A view folder is created.", Example: FolderEvent{}})
	EvFolderUpdated = events.Register(events.Kind{Entity: "view_folder", Action: "updated", Version: 1,
		Trigger: "A view folder is renamed, moved, reordered or shared, or moves up because its parent was deleted.", Example: FolderEvent{}})
	EvFolderDeleted = events.Register(events.Kind{Entity: "view_folder", Action: "deleted", Version: 1, Trigger: "A view folder is deleted.", Example: FolderEvent{}})
)

// FolderEvent is the payload of view folder events: identifiers only.
type FolderEvent struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision,omitempty"`
}

// Folder is a folder of views.
type Folder struct {
	ID          string          `json:"id"`
	OwnerID     string          `json:"owner_id"`
	ParentID    *string         `json:"parent_id" doc:"The folder this one is in, in your tree; null at the top level. For a shared folder you placed (share_root), your folder it is in."`
	Name        string          `json:"name"`
	Icon        string          `json:"icon" doc:"Icon: a lucide name (flame) or any Iconify name set:name (tabler:plane, simple-icons:github); empty for the default."`
	IconStyle   icons.IconStyle `json:"icon_style" doc:"How the icon is drawn: colour, rotation and flips."`
	Description string          `json:"description"`
	Position    int             `json:"position" doc:"Order among the folders with the same parent."`
	SharedWith  []string        `json:"shared_with" doc:"User ids this folder is shared with, with everything inside it. Shown to the owner only: empty on folders shared with you."`
	ShareRoot   bool            `json:"share_root" doc:"A folder shared with you that you see at the top of the share (its parent is not shared with you): you can place it in your own folders (arrange-views, update-view-folder parent_id/position). Everything inside it is read-only for you."`
	Depth       int             `json:"depth" doc:"1 for a top-level folder; your own folders go at most 4 deep, a shared folder placed in one of yours can be deeper."`
	ViewCount   int             `json:"view_count" doc:"Views directly in this folder that you can see."`
	Path        []FolderRef     `json:"path,omitempty" doc:"The folders above this one, top level first (get-view-folder only)."`
	Subtree     *Subtree        `json:"subtree,omitempty" doc:"What is inside this folder, at any depth (get-view-folder only; owners only)."`
	Revision    int64           `json:"revision"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// FolderRef names a folder in a path.
type FolderRef struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Icon      string          `json:"icon"`
	IconStyle icons.IconStyle `json:"icon_style"`
}

// FolderInput creates or replaces a folder.
type FolderInput struct {
	Name        string           `json:"name" minLength:"1" maxLength:"80"`
	Icon        string           `json:"icon,omitempty" maxLength:"128" doc:"Icon: a lucide name (flame) or any Iconify name set:name (tabler:plane, simple-icons:github); empty for the default."`
	IconStyle   *icons.IconStyle `json:"icon_style,omitempty" doc:"How the icon is drawn: colour, rotation and flips. Omitted: unchanged on update, the default on create; {} resets it. Sent fields replace the whole style."`
	Description string           `json:"description,omitempty" maxLength:"500"`
	ParentID    *string          `json:"parent_id,omitempty" doc:"Parent folder id; \"\" for the top level. On update, omitted keeps the folder where it is."`
	Position    *int             `json:"position,omitempty" minimum:"0" doc:"Order among the parent's folders; omitted puts a new or moved folder last and keeps the place otherwise."`
	SharedWith  []string         `json:"shared_with,omitempty" maxItems:"50" doc:"User ids to share the folder, and everything inside it, with."`
}

// FolderDeleted reports what deleting a folder deleted and what it moved to
// the folder's parent: ids only.
type FolderDeleted struct {
	DeletedFolders []string `json:"deleted_folders" doc:"The folder and, with delete_views, the folders inside it."`
	DeletedViews   []string `json:"deleted_views" doc:"With delete_views: your views that were inside."`
	MovedFolders   []string `json:"moved_folders" doc:"Folders moved to the parent: subfolders (without delete_views) and shared folders you had placed inside."`
	MovedViews     []string `json:"moved_views" doc:"Views moved to the parent: your views (without delete_views) and views shared with you that you had filed inside."`
}

// folderCols read a folder row (alias f).
const folderCols = `f.id, f.owner_id, f.parent_id, f.name, f.icon, f.icon_style, f.description, f.position, f.shared_with, f.created_at, f.updated_at, f.revision`

func scanFolder(sc store.Scanner) (Folder, error) {
	var f Folder
	var parent sql.NullString
	var shared, style string
	var created, updated int64
	err := sc.Scan(&f.ID, &f.OwnerID, &parent, &f.Name, &f.Icon, &style, &f.Description, &f.Position, &shared, &created, &updated, &f.Revision)
	if parent.Valid {
		f.ParentID = &parent.String
	}
	f.IconStyle = icons.DecodeStyle(style)
	f.SharedWith = []string{}
	_ = json.Unmarshal([]byte(shared), &f.SharedWith)
	f.CreatedAt, f.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	return f, err
}

// visibleFolders returns the predicate for folders (alias f) the caller can
// see: their own and those shared with them (see visibleFoldersFor).
func visibleFolders(ctx context.Context) (string, []any) {
	uid, all := domain.Viewer(ctx)
	if all {
		return "1", nil
	}
	return visibleFoldersFor(uid)
}

func folderErr(code, field, msg string) error {
	return api.Errorf(http.StatusUnprocessableEntity, code, msg).WithDetails(map[string]any{"fields": []api.FieldError{api.Field(field, msg)}})
}

// ListFolders returns the folders the caller can see in tree order (each
// folder followed by its subfolders, siblings by position, name and id),
// with depth and view counts, as folderTree describes.
func (s *Service) ListFolders(ctx context.Context) ([]Folder, error) {
	out, err := s.folderTree(ctx, s.DB.R)
	if err != nil {
		return nil, err
	}
	counts, err := s.folderViewCounts(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].ViewCount = counts[out[i].ID]
	}
	return out, nil
}

// folderViewCounts counts the custom views the caller can see per folder
// they placed them in.
func (s *Service) folderViewCounts(ctx context.Context) (map[string]int, error) {
	vis, args := visible(ctx)
	uid, _ := domain.Viewer(ctx)
	place, pargs := placement(ctx)
	from, fargs := fromFor(uid)
	type row struct {
		id string
		n  int
	}
	rows, err := store.Query(ctx, s.DB.R, func(sc store.Scanner) (row, error) {
		var r row
		return r, sc.Scan(&r.id, &r.n)
	}, `SELECT fid, count(*) FROM (SELECT `+place+` AS fid FROM `+from+`
		WHERE NOT v.system AND `+vis+`) WHERE fid IS NOT NULL GROUP BY fid`, append(append(pargs, fargs...), args...)...)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.id] = r.n
	}
	return out, nil
}

func (s *Service) getFolder(ctx context.Context, q store.Execer, id string) (*Folder, error) {
	vis, args := visibleFolders(ctx)
	f, err := scanFolder(q.QueryRowContext(ctx, `SELECT `+folderCols+` FROM view_folders f WHERE f.id = ? AND `+vis, append([]any{id}, args...)...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("view folder")
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// ancestors returns the folders above id, top level first.
func ancestors(ctx context.Context, q store.Execer, id string) ([]FolderRef, error) {
	return store.Query(ctx, q, func(sc store.Scanner) (FolderRef, error) {
		var r FolderRef
		var style string
		err := sc.Scan(&r.ID, &r.Name, &r.Icon, &style)
		r.IconStyle = icons.DecodeStyle(style)
		return r, err
	}, `WITH RECURSIVE anc(id, parent_id, name, icon, icon_style, lvl) AS (
			SELECT id, parent_id, name, icon, icon_style, 0 FROM view_folders WHERE id = ?
			UNION ALL
			SELECT f.id, f.parent_id, f.name, f.icon, f.icon_style, a.lvl + 1 FROM view_folders f JOIN anc a ON f.id = a.parent_id WHERE a.lvl < ?)
		SELECT id, name, icon, icon_style FROM anc WHERE lvl > 0 ORDER BY lvl DESC`, id, MaxFolderDepth+1)
}

// height is the number of levels of the subtree rooted at id (1: no subfolders).
func height(ctx context.Context, q store.Execer, id string) (int, error) {
	var h int
	err := q.QueryRowContext(ctx, `WITH RECURSIVE sub(id, lvl) AS (
			SELECT id, 1 FROM view_folders WHERE id = ?
			UNION ALL
			SELECT f.id, s.lvl + 1 FROM view_folders f JOIN sub s ON f.parent_id = s.id WHERE s.lvl <= ?)
		SELECT max(lvl) FROM sub`, id, MaxFolderDepth+1).Scan(&h)
	return h, err
}

// sharedFrom reports whether the folder id or a folder above it is shared
// ("" is the top level: false).
func sharedFrom(ctx context.Context, q store.Execer, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	var n int
	err := q.QueryRowContext(ctx, `WITH RECURSIVE anc(id, parent_id, shared_with, lvl) AS (
			SELECT id, parent_id, shared_with, 0 FROM view_folders WHERE id = ?
			UNION ALL
			SELECT f.id, f.parent_id, f.shared_with, a.lvl + 1 FROM view_folders f JOIN anc a ON f.id = a.parent_id WHERE a.lvl < ?)
		SELECT count(*) FROM anc WHERE shared_with <> '[]'`, id, MaxFolderDepth+1).Scan(&n)
	return n > 0, err
}

// treeFolder returns folder id as the caller sees it in their tree, with
// its path (see folderTree); not found when they cannot see it.
func (s *Service) treeFolder(ctx context.Context, q store.Execer, id string) (*Folder, error) {
	tree, err := s.folderTree(ctx, q)
	if err != nil {
		return nil, err
	}
	for i := range tree {
		if tree[i].ID == id {
			f := tree[i]
			f.Path = treePath(tree, id)
			return &f, nil
		}
	}
	return nil, domain.NotFound("view folder")
}

// GetFolder returns a folder with its path, depth and view count, in the
// caller's tree.
func (s *Service) GetFolder(ctx context.Context, id string) (*Folder, error) {
	f, err := s.treeFolder(ctx, s.DB.R, id)
	if err != nil {
		return nil, err
	}
	counts, err := s.folderViewCounts(ctx)
	if err != nil {
		return nil, err
	}
	f.ViewCount = counts[f.ID]
	if uid, all := domain.Viewer(ctx); !all && f.OwnerID == uid {
		if f.Subtree, err = subtreeOf(ctx, s.DB.R, f.ID, uid); err != nil {
			return nil, err
		}
	}
	return f, nil
}

func (s *Service) validateFolder(ctx context.Context, q store.Execer, owner string, in *FolderInput) error {
	var v domain.Validator
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len([]rune(in.Name)) > 80 {
		v.Add("name", "must be 1-80 characters")
	}
	if !icons.ValidName(in.Icon) {
		v.Add("icon", icons.Message)
	}
	domain.CheckIconStyle(&v, in.IconStyle)
	if len([]rune(in.Description)) > 500 {
		v.Add("description", "must be at most 500 characters")
	}
	if in.Position != nil && *in.Position < 0 {
		v.Add("position", "must not be negative")
	}
	shares := make([]string, 0, len(in.SharedWith))
	for _, uid := range in.SharedWith {
		if !slices.Contains(shares, uid) {
			shares = append(shares, uid)
		}
	}
	in.SharedWith = shares
	if len(shares) > MaxFolderShares {
		v.Add("shared_with", "share with at most %d users", MaxFolderShares)
	}
	for _, uid := range shares {
		if uid == owner {
			v.Add("shared_with", "the owner already sees the folder; list other users only")
			continue
		}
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

// checkParent checks that parent ("" = top level) can hold the folder id
// ("" for a new folder) of owner: it is a folder the caller sees, of the same
// owner, not the folder itself or below it, and the moved subtree stays
// within MaxFolderDepth.
func (s *Service) checkParent(ctx context.Context, q store.Execer, owner, id, parent string) error {
	if parent == "" {
		return nil
	}
	p, err := s.getFolder(ctx, q, parent)
	var nf domain.NotFoundError
	if errors.As(err, &nf) {
		return domain.NotFound("parent folder")
	}
	if err != nil {
		return err
	}
	if p.OwnerID != owner {
		return folderErr("folder_not_yours", "parent_id", "you can only put a folder in your own folders")
	}
	path, err := ancestors(ctx, q, p.ID)
	if err != nil {
		return err
	}
	if id != "" && (p.ID == id || slices.ContainsFunc(path, func(r FolderRef) bool { return r.ID == id })) {
		return folderErr("folder_cycle", "parent_id", "a folder cannot be moved into itself or a folder inside it")
	}
	h := 1
	if id != "" {
		if h, err = height(ctx, q, id); err != nil {
			return err
		}
	}
	if len(path)+1+h > MaxFolderDepth {
		return folderErr("folder_too_deep", "parent_id", "folders nest at most 4 levels deep")
	}
	return nil
}

// nextFolderPosition is the position after the last folder user sees in
// parent ("" = top level): their own folders there and the shared folders
// they placed there.
func nextFolderPosition(ctx context.Context, q store.Execer, user, parent, except string) (int, error) {
	roots, rargs := shareRootsFor(user)
	args := append([]any{user, domain.NullString(parent), except, user, domain.NullString(parent), except}, rargs...)
	var pos int
	err := q.QueryRowContext(ctx, `SELECT coalesce(max(pos) + 1, 0) FROM (
			SELECT position AS pos FROM view_folders WHERE owner_id = ? AND parent_id IS ? AND id <> ?
			UNION ALL
			SELECT position FROM view_folder_prefs WHERE user_id = ? AND parent_id IS ? AND folder_id <> ? AND position IS NOT NULL
				AND folder_id IN (`+roots+`))`, args...).Scan(&pos)
	return pos, err
}

func recordFolder(ctx context.Context, tx *store.Tx, now time.Time, ev *events.Recorder, kind events.Kind, action, id, owner string, household bool, rev int64) error {
	c := changes.Change{Kind: changes.KindViewFolder, ID: id, Action: action, OwnerID: owner, Household: household}
	if err := changes.Record(ctx, tx, now, c); err != nil {
		return err
	}
	return ev.Append(ctx, tx, now, kind, id, FolderEvent{ID: id, Revision: rev})
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// CreateFolder adds a folder owned by the caller, last among its siblings
// unless a position is given.
func (s *Service) CreateFolder(ctx context.Context, in FolderInput) (*Folder, error) {
	uid, all := domain.Viewer(ctx)
	if all {
		return nil, domain.Invalid("owner", "view folders are created by a user")
	}
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		if err := s.validateFolder(ctx, tx, uid, &in); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM view_folders WHERE owner_id = ?`, uid).Scan(&n); err != nil {
			return err
		}
		if n >= MaxFolders {
			return folderErr("too_many_folders", "name", "you can have at most 200 folders")
		}
		parent := deref(in.ParentID)
		if err := s.checkParent(ctx, tx, uid, "", parent); err != nil {
			return err
		}
		id = ids.NewAt(ids.ViewFolder, now)
		pos := 0
		if in.Position != nil {
			pos = *in.Position
		} else {
			var err error
			if pos, err = nextFolderPosition(ctx, tx, uid, parent, id); err != nil {
				return err
			}
		}
		shared, _ := json.Marshal(in.SharedWith)
		if _, err := tx.ExecContext(ctx, `INSERT INTO view_folders(id, owner_id, parent_id, name, icon, icon_style, description, position, shared_with, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, uid, domain.NullString(parent), in.Name, in.Icon, domain.IconStyleOr(in.IconStyle, icons.IconStyle{}).Encode(), in.Description, pos, string(shared),
			domain.MS(now), domain.MS(now)); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "view_folder.create", "view_folder", id, map[string]any{"parent_id": parent, "shared": len(in.SharedWith)}); err != nil {
			return err
		}
		household, err := sharedFrom(ctx, tx, id)
		if err != nil {
			return err
		}
		return recordFolder(ctx, tx, now, s.Events, EvFolderCreated, changes.Created, id, uid, household, 1)
	})
	if err != nil {
		return nil, err
	}
	return s.GetFolder(ctx, id)
}

func (s *Service) folderEditable(ctx context.Context, f *Folder) error {
	uid, all := domain.Viewer(ctx)
	if all || f.OwnerID == uid {
		return nil
	}
	return domain.ConflictError{Message: "only the owner can change a shared folder"}
}

// UpdateFolder replaces a folder's name, icon, description and sharing
// (icon_style only when sent). An
// omitted parent_id or position keeps the folder's place; a new parent puts
// it last there unless a position is given. On a folder shared with the
// caller see placeSharedFolder.
func (s *Service) UpdateFolder(ctx context.Context, id string, rev int64, in FolderInput) (*Folder, error) {
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.getFolder(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := s.folderEditable(ctx, cur); err != nil {
			// A recipient may only place a share root in their own tree.
			return s.placeSharedFolder(ctx, tx, now, cur.ID, rev, in, err)
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if err := s.validateFolder(ctx, tx, cur.OwnerID, &in); err != nil {
			return err
		}
		oldParent, parent := deref(cur.ParentID), deref(cur.ParentID)
		if in.ParentID != nil {
			parent = *in.ParentID
		}
		pos := cur.Position
		if parent != oldParent {
			if err := s.checkParent(ctx, tx, cur.OwnerID, cur.ID, parent); err != nil {
				return err
			}
			if pos, err = nextFolderPosition(ctx, tx, cur.OwnerID, parent, cur.ID); err != nil {
				return err
			}
		}
		// A move to another parent goes last there; a position that merely
		// repeats the current one (a full PUT sends it back) must not undo that.
		if in.Position != nil && (parent == oldParent || *in.Position != cur.Position) {
			pos = *in.Position
		}
		// Recipients who gain or lose access are told too.
		wasShared, err := sharedFrom(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		shared, _ := json.Marshal(in.SharedWith)
		if _, err := tx.ExecContext(ctx, `UPDATE view_folders SET parent_id = ?, name = ?, icon = ?, icon_style = ?, description = ?, position = ?, shared_with = ?,
			updated_at = ?, revision = revision + 1 WHERE id = ?`, domain.NullString(parent), in.Name, in.Icon, domain.IconStyleOr(in.IconStyle, cur.IconStyle).Encode(), in.Description, pos, string(shared),
			domain.MS(now), cur.ID); err != nil {
			return err
		}
		details := map[string]any{"shared": len(in.SharedWith)}
		if parent != oldParent {
			details["parent_id"] = parent
		}
		if err := domain.Audit(ctx, tx, now, "view_folder.update", "view_folder", cur.ID, details); err != nil {
			return err
		}
		isShared, err := sharedFrom(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		return recordFolder(ctx, tx, now, s.Events, EvFolderUpdated, changes.Updated, cur.ID, cur.OwnerID, wasShared || isShared, cur.Revision+1)
	})
	if err != nil {
		return nil, err
	}
	return s.GetFolder(ctx, id)
}

// placeSharedFolder applies a recipient's update of a folder shared with
// them: on a share root only parent_id (one of their own folders or "" for
// the top level) and position may change, saved as their own placement;
// everything else, and any change to a folder inside the share, is the
// owner's (notOwner). The revision is the one the recipient reads.
func (s *Service) placeSharedFolder(ctx context.Context, tx *store.Tx, now time.Time, id string, rev int64, in FolderInput, notOwner error) error {
	uid, _ := domain.Viewer(ctx)
	f, err := s.treeFolder(ctx, tx, id)
	if err != nil {
		return err
	}
	if !f.ShareRoot {
		return notOwner
	}
	if strings.TrimSpace(in.Name) != f.Name || in.Icon != f.Icon || (in.IconStyle != nil && *in.IconStyle != f.IconStyle) ||
		in.Description != f.Description || len(in.SharedWith) > 0 {
		return domain.ConflictError{Message: "only the owner can change a shared folder; you can change only where it sits in your folders (parent_id and position)"}
	}
	if err := domain.CheckRevision(rev, f.Revision); err != nil {
		return err
	}
	parent := deref(f.ParentID)
	if in.ParentID != nil {
		parent = *in.ParentID
	}
	var pos *int
	if parent != deref(f.ParentID) {
		if parent != "" {
			p, err := s.getFolder(ctx, tx, parent)
			if isNotFound(err) {
				return domain.NotFound("parent folder")
			}
			if err != nil {
				return err
			}
			if p.OwnerID != uid {
				return folderErr("folder_not_yours", "parent_id", "you can only put a shared folder in your own folders")
			}
		}
		next, err := nextFolderPosition(ctx, tx, uid, parent, id)
		if err != nil {
			return err
		}
		pos = &next
	}
	if in.Position != nil && *in.Position != f.Position {
		pos = in.Position
	}
	if parent == deref(f.ParentID) && pos == nil {
		return nil
	}
	if pos == nil {
		pos = &f.Position
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO view_folder_prefs(folder_id, user_id, parent_id, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(folder_id, user_id) DO UPDATE SET parent_id = excluded.parent_id, position = excluded.position,
		updated_at = excluded.updated_at, revision = view_folder_prefs.revision + 1`,
		id, uid, domain.NullString(parent), *pos, domain.MS(now), domain.MS(now)); err != nil {
		return err
	}
	if err := domain.Audit(ctx, tx, now, "view_folder.prefs.update", "view_folder", id, map[string]any{"parent_id": parent}); err != nil {
		return err
	}
	return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindViewFolder, ID: id, Action: changes.Updated, OwnerID: uid})
}

// DeleteFolder removes a folder. By default nothing inside it is deleted:
// its subfolders, the owner's views in it, the views shared with the owner
// that they filed there and the shared folders they placed there move to the
// folder's parent, after what is already there, keeping their order.
//
// With deleteViews the folder goes with everything of the owner's inside
// it: every subfolder at any depth and the owner's views in any of them
// (at most MaxFolderDeleteViews). What is not the owner's (views shared with
// them, shared folders they placed there) is only moved to the parent.
func (s *Service) DeleteFolder(ctx context.Context, id string, rev int64, deleteViews bool) (*FolderDeleted, error) {
	out := &FolderDeleted{}
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		// Start empty: the transaction may run again after a busy commit.
		*out = FolderDeleted{DeletedFolders: []string{}, DeletedViews: []string{}, MovedFolders: []string{}, MovedViews: []string{}}
		cur, err := s.getFolder(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := s.folderEditable(ctx, cur); err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		owner, parent := cur.OwnerID, deref(cur.ParentID)
		shared, err := sharedFrom(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		// The folders that go: deepest first, so events read children before parents.
		gone := []string{cur.ID}
		if deleteViews {
			if gone, err = ownSubtree(ctx, tx, cur.ID); err != nil {
				return err
			}
		}
		if err := s.moveFoldersUp(ctx, tx, now, owner, parent, gone, !deleteViews, shared, out); err != nil {
			return err
		}
		if err := s.moveViewsUp(ctx, tx, now, owner, parent, gone, !deleteViews, shared, out); err != nil {
			return err
		}
		if deleteViews {
			if err := s.deleteFolderViews(ctx, tx, now, owner, gone, out); err != nil {
				return err
			}
		}
		// Change rows and events while the folders (and what is above them) still exist.
		for i := len(gone) - 1; i >= 0; i-- {
			household, err := sharedFrom(ctx, tx, gone[i])
			if err != nil {
				return err
			}
			if err := recordFolder(ctx, tx, now, s.Events, EvFolderDeleted, changes.Deleted, gone[i], owner, household, 0); err != nil {
				return err
			}
			out.DeletedFolders = append(out.DeletedFolders, gone[i])
		}
		slices.Reverse(out.DeletedFolders)                                                              // the folder first
		if _, err := tx.ExecContext(ctx, `DELETE FROM view_folders WHERE id = ?`, cur.ID); err != nil { // subfolders cascade
			return err
		}
		mode := "move"
		if deleteViews {
			mode = "delete_views"
		}
		return domain.Audit(ctx, tx, now, "view_folder.delete", "view_folder", cur.ID, map[string]any{"mode": mode,
			"deleted_folders": len(out.DeletedFolders), "deleted_views": len(out.DeletedViews),
			"moved_folders": len(out.MovedFolders), "moved_views": len(out.MovedViews)})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ownSubtree returns id and every folder below it (all the owner's: folders
// nest only in their owner's folders), parents before children.
func ownSubtree(ctx context.Context, q store.Execer, id string) ([]string, error) {
	return store.Query(ctx, q, func(sc store.Scanner) (string, error) {
		var s string
		return s, sc.Scan(&s)
	}, `WITH RECURSIVE sub(id, lvl) AS (
			SELECT id, 1 FROM view_folders WHERE id = ?
			UNION ALL
			SELECT f.id, s.lvl + 1 FROM view_folders f JOIN sub s ON f.parent_id = s.id WHERE s.lvl <= ?)
		SELECT id FROM sub ORDER BY lvl, id`, id, MaxFolderDepth+1)
}

// deleteFolderViews deletes the owner's views filed in any of the folders,
// each with its audit row, change row and event, as a single view delete.
func (s *Service) deleteFolderViews(ctx context.Context, tx *store.Tx, now time.Time, owner string, folders []string, out *FolderDeleted) error {
	in, args := inList(folders)
	list, err := store.Query(ctx, tx, func(sc store.Scanner) (View, error) {
		var v View
		var shares, folder string
		err := sc.Scan(&v.ID, &v.Slug, &shares, &folder)
		v.OwnerID, v.FolderID = &owner, &folder
		_ = json.Unmarshal([]byte(shares), &v.SharedWith)
		return v, err
	}, `SELECT id, slug, shared_with, folder_id FROM views WHERE NOT system AND owner_id = ? AND folder_id IN `+in+`
		ORDER BY position, name COLLATE NOCASE, id`, append([]any{owner}, args...)...)
	if err != nil {
		return err
	}
	if len(list) > MaxFolderDeleteViews {
		return folderErr("folder_too_large", "delete_views", "a folder deletes at most 200 views at once; delete a folder inside it first")
	}
	for i := range list {
		v := &list[i]
		// The change row is written before the row goes: record reads the folder.
		if err := record(ctx, tx, now, s.Events, EvDeleted, changes.Deleted, v, 0); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM views WHERE id = ?`, v.ID); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "view.delete", "view", v.ID, map[string]any{"slug": v.Slug, "folder_id": *v.FolderID}); err != nil {
			return err
		}
		out.DeletedViews = append(out.DeletedViews, v.ID)
	}
	return nil
}

// moveFoldersUp moves to parent the shared folders the owner placed in any
// of the folders and, with own, the owner's subfolders of them.
func (s *Service) moveFoldersUp(ctx context.Context, tx *store.Tx, now time.Time, owner, parent string, folders []string, own, shared bool, out *FolderDeleted) error {
	type child struct {
		id    string
		rev   int64
		share bool // a folder shared with the owner (placed through view_folder_prefs)
	}
	in, args := inList(folders)
	roots, rargs := shareRootsFor(owner)
	ownSQL := ""
	if own {
		ownSQL = `SELECT f.id, f.revision AS rev, 0 AS share, f.position AS pos, f.name AS name FROM view_folders f WHERE f.parent_id IN ` + in + `
			UNION ALL `
	} else {
		args = nil
	}
	_, args2 := inList(folders)
	all := append(append(append(args, args2...), owner), rargs...)
	kids, err := store.Query(ctx, tx, func(sc store.Scanner) (child, error) {
		var c child
		return c, sc.Scan(&c.id, &c.rev, &c.share)
	}, `SELECT id, rev, share FROM (`+ownSQL+`
			SELECT fp.folder_id AS id, fp.revision AS rev, 1 AS share, coalesce(fp.position, f.position) AS pos, f.name AS name FROM view_folder_prefs fp
				JOIN view_folders f ON f.id = fp.folder_id WHERE fp.parent_id IN `+in+` AND fp.user_id = ? AND fp.folder_id IN (`+roots+`))
		ORDER BY pos, name COLLATE NOCASE, id`, all...)
	if err != nil {
		return err
	}
	if len(kids) == 0 {
		return nil
	}
	next, err := nextFolderPosition(ctx, tx, owner, parent, folders[0])
	if err != nil {
		return err
	}
	for i, k := range kids {
		pos := next + i
		if k.share {
			if _, err := tx.ExecContext(ctx, `UPDATE view_folder_prefs SET parent_id = ?, position = ?, updated_at = ?, revision = revision + 1
				WHERE folder_id = ? AND user_id = ?`, domain.NullString(parent), pos, domain.MS(now), k.id, owner); err != nil {
				return err
			}
			if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindViewFolder, ID: k.id, Action: changes.Updated, OwnerID: owner}); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE view_folders SET parent_id = ?, position = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
				domain.NullString(parent), pos, domain.MS(now), k.id); err != nil {
				return err
			}
			below, err := sharedFrom(ctx, tx, k.id)
			if err != nil {
				return err
			}
			if err := recordFolder(ctx, tx, now, s.Events, EvFolderUpdated, changes.Updated, k.id, owner, shared || below, k.rev+1); err != nil {
				return err
			}
		}
		out.MovedFolders = append(out.MovedFolders, k.id)
	}
	return nil
}

// moveViewsUp moves to parent the views shared with the owner that they
// filed in any of the folders (only those they still see) and, with own,
// the owner's views in them.
func (s *Service) moveViewsUp(ctx context.Context, tx *store.Tx, now time.Time, owner, parent string, folders []string, own, shared bool, out *FolderDeleted) error {
	type moved struct {
		view View
		own  bool
	}
	in, args := inList(folders)
	from, fargs := fromFor(owner)
	vis, vargs := visibleFor(owner)
	place, pargs := placementFor(owner)
	all := append(append(append(append([]any{owner}, fargs...), vargs...), pargs...), args...)
	all = append(all, own, owner)
	list, err := store.Query(ctx, tx, func(sc store.Scanner) (moved, error) {
		var m moved
		var shares string
		err := sc.Scan(&m.view.ID, &m.view.Slug, &m.view.Revision, &shares, &m.own)
		m.view.OwnerID = &owner
		_ = json.Unmarshal([]byte(shares), &m.view.SharedWith)
		return m, err
	}, `SELECT v.id, v.slug, v.revision, v.shared_with, coalesce(v.owner_id = ?, 0) FROM `+from+`
		WHERE NOT v.system AND `+vis+` AND `+place+` IN `+in+` AND (? OR v.owner_id IS NOT ?)
		ORDER BY coalesce(p.position, v.position), v.name COLLATE NOCASE, v.id`, all...)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}
	// After the last view the owner sees in the parent.
	next, err := nextViewPosition(ctx, tx, owner, parent)
	if err != nil {
		return err
	}
	for i, m := range list {
		pos := next + i
		if m.own {
			if _, err := tx.ExecContext(ctx, `UPDATE views SET folder_id = ?, position = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
				domain.NullString(parent), pos, domain.MS(now), m.view.ID); err != nil {
				return err
			}
			v := m.view
			if shared {
				v.SharedWith = []string{"*"} // the folder's recipients see the view move
			}
			if err := record(ctx, tx, now, s.Events, EvUpdated, changes.Updated, &v, m.view.Revision+1); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE view_prefs SET folder_id = ?, position = ?, updated_at = ?, revision = revision + 1
				WHERE view_id = ? AND user_id = ?`, domain.NullString(parent), pos, domain.MS(now), m.view.ID, owner); err != nil {
				return err
			}
			if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindView, ID: m.view.ID, Action: changes.Updated, OwnerID: owner}); err != nil {
				return err
			}
		}
		out.MovedViews = append(out.MovedViews, m.view.ID)
	}
	return nil
}
