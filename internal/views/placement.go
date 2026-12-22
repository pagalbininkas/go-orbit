package views

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// checkViewFolder checks that folder ("" = top level) can hold a view filed
// by user: a folder the caller sees and that user owns. A folder the caller
// cannot see is reported as not found, like one that does not exist.
func (s *Service) checkViewFolder(ctx context.Context, q store.Execer, user, folder string) error {
	if folder == "" {
		return nil
	}
	f, err := s.getFolder(ctx, q, folder)
	var nf domain.NotFoundError
	if errors.As(err, &nf) {
		return domain.NotFound("view folder")
	}
	if err != nil {
		return err
	}
	if f.OwnerID != user {
		return folderErr("folder_not_yours", "folder_id", "you can only file views into your own folders")
	}
	return nil
}

// nextViewPosition is the position after the last custom view that user
// sees in folder ("" = top level), by their placement and order.
func nextViewPosition(ctx context.Context, q store.Execer, user, folder string) (int, error) {
	from, args := fromFor(user)
	vis, vargs := visibleFor(user)
	place, pargs := placementFor(user)
	args = append(append(append(args, vargs...), pargs...), domain.NullString(folder))
	var next int
	err := q.QueryRowContext(ctx, `SELECT coalesce(max(coalesce(p.position, v.position)) + 1, 0) FROM `+from+`
		WHERE NOT v.system AND `+vis+` AND `+place+` IS ?`, args...).Scan(&next)
	return next, err
}

// inSharedFolder reports whether any of the folders ("" = top level) is
// shared or inside a shared folder, so a view moving in or out of it is
// announced to the household (recipients gain or lose it).
func inSharedFolder(ctx context.Context, q store.Execer, folders ...string) (bool, error) {
	for _, f := range folders {
		shared, err := sharedFrom(ctx, q, f)
		if err != nil || shared {
			return shared, err
		}
	}
	return false, nil
}

// sameContent reports whether in (validated) leaves every field of cur that
// only the owner may change as it is.
func sameContent(cur *View, in *ViewInput) bool {
	fields, opts, _ := marshal(*in)
	curFields, _ := json.Marshal(cur.VisibleFields)
	curOpts, _ := json.Marshal(cur.Options)
	return in.Slug == cur.Slug && in.Name == cur.Name && in.Icon == cur.Icon &&
		(in.IconStyle == nil || *in.IconStyle == cur.IconStyle) && in.Description == cur.Description && in.Filter == cur.Filter &&
		in.Layout == cur.Layout && in.GroupBy == cur.GroupBy && in.Sort == cur.Sort && fields == string(curFields) && opts == string(curOpts) &&
		slices.Equal(in.SharedWith, cur.SharedWith)
}

// placeShared applies a recipient's update of a view shared with them: only
// folder_id and position may change, and both are saved as the recipient's
// own preference; the owner's placement is untouched. A view inside a folder
// shared with the recipient stays where the owner put it.
func (s *Service) placeShared(ctx context.Context, tx *store.Tx, now time.Time, uid string, cur *View, rev int64, in ViewInput) error {
	if in.Slug == "" {
		in.Slug = cur.Slug
	}
	if err := s.validate(ctx, tx, &in, false); err != nil {
		return err
	}
	if !sameContent(cur, &in) {
		return domain.ConflictError{Message: "only the owner can change a shared view; you can change only its folder_id and position"}
	}
	if err := domain.CheckRevision(rev, cur.Revision); err != nil {
		return err
	}
	folder := deref(cur.FolderID)
	if in.FolderID != nil {
		folder = *in.FolderID
	}
	if inside, err := insideShare(ctx, tx, uid, cur); err != nil {
		return err
	} else if inside {
		if folder == deref(cur.FolderID) && (in.Position == nil || *in.Position == cur.Position) {
			return nil
		}
		return folderErr("folder_not_yours", "folder_id", "a view inside a folder shared with you stays where its owner put it")
	}
	var pos *int
	if folder != deref(cur.FolderID) {
		if err := s.checkViewFolder(ctx, tx, uid, folder); err != nil {
			return err
		}
		next, err := nextViewPosition(ctx, tx, uid, folder)
		if err != nil {
			return err
		}
		pos = &next
	}
	if in.Position != nil && *in.Position != cur.Position {
		pos = in.Position
	}
	if folder == deref(cur.FolderID) && pos == nil {
		return nil
	}
	// An unchanged position stays as it was: the user's own, or the owner's.
	if _, err := tx.ExecContext(ctx, `INSERT INTO view_prefs(view_id, user_id, folder_id, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(view_id, user_id) DO UPDATE SET folder_id = excluded.folder_id, position = coalesce(excluded.position, view_prefs.position),
		updated_at = excluded.updated_at, revision = view_prefs.revision + 1`,
		cur.ID, uid, domain.NullString(folder), pos, domain.MS(now), domain.MS(now)); err != nil {
		return err
	}
	if err := domain.Audit(ctx, tx, now, "view.prefs.update", "view", cur.ID, map[string]any{"slug": cur.Slug, "folder_id": folder}); err != nil {
		return err
	}
	return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindView, ID: cur.ID, Action: changes.Updated, OwnerID: uid})
}
