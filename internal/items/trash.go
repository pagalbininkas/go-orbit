package items

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/attachments"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/reminders"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Trash events.
var (
	EvTrashed = events.Register(events.Kind{Entity: "item", Action: "trashed", Version: 1,
		Trigger: "An item is moved to the trash (delete-item). It is hidden everywhere until it is restored (item.restored) or deleted for good (item.deleted).",
		Example: ItemEvent{}})
	EvRestored = events.Register(events.Kind{Entity: "item", Action: "restored", Version: 1,
		Trigger: "An item comes back from the trash (restore-item).", Example: ItemEvent{}})
)

// DefaultTrashRetention is how long trashed items are kept when
// trash.retention is not set.
const DefaultTrashRetention = 30 * 24 * time.Hour

// trashBatch is how many items one purge or empty-trash transaction deletes.
const trashBatch = 100

// ErrTrashed is the error for a change to an item in the trash.
func ErrTrashed() error {
	return api.Errorf(http.StatusConflict, "item_trashed", "the item is in the trash; restore it first")
}

func errNotTrashed() error {
	return api.Errorf(http.StatusConflict, "item_not_trashed", "the item is not in the trash; delete it first")
}

func (s *Service) trashRetention() time.Duration {
	if s.TrashRetention > 0 {
		return s.TrashRetention
	}
	return DefaultTrashRetention
}

// Delete moves an item to its owner's trash. It disappears from every read
// path except the trash and get-item (for the owner); its reminders stop,
// its calendar event is removed and mentioned users lose access, until it
// is restored. The purge deletes it for good after trash.retention.
func (s *Service) Delete(ctx context.Context, id string, rev int64) error {
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.load(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		// Mentioned users keep their item_people rows, so the change below
		// reaches their streams too.
		var memo string
		if s.Calendar != nil {
			if memo, err = s.Calendar.ItemTrashed(ctx, tx, now, id); err != nil {
				return err
			}
		}
		uid, _ := domain.Viewer(ctx)
		if _, err := tx.ExecContext(ctx, `UPDATE items SET trashed_at = ?, trashed_by = ?, trash_calendar = ?, revision = revision + 1 WHERE id = ?`,
			domain.MS(now), domain.NullString(uid), domain.NullString(memo), id); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "item.trash", "item", id, nil); err != nil {
			return err
		}
		if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: id, Action: changes.Deleted, OwnerID: cur.OwnerID,
			Household: cur.Visibility == "household"}); err != nil {
			return err
		}
		return s.Events.Append(ctx, tx, now, EvTrashed, id, s.event(id, fieldsOf(cur), cur.Source))
	})
}

// loadTrashed reads one of the caller's trashed items (any trashed item for
// the system principal) with its calendar memo. An item the caller can see
// that is not in the trash is item_not_trashed.
func (s *Service) loadTrashed(ctx context.Context, q store.Execer, id string) (*Item, string, error) {
	var memo sql.NullString
	it, err := s.loadReadable(ctx, q, id, &memo)
	if err != nil {
		return nil, "", err
	}
	if it.TrashedAt == nil {
		return nil, "", errNotTrashed()
	}
	return it, memo.String, nil
}

// Restore takes an item out of the trash, as it was. Reminders whose time
// passed meanwhile are marked fired without a notification; the calendar
// event comes back when its calendar is still connected.
func (s *Service) Restore(ctx context.Context, id string, rev int64) (*Item, error) {
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, memo, err := s.loadTrashed(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE items SET trashed_at = NULL, trashed_by = NULL, trash_calendar = NULL, revision = revision + 1
			WHERE id = ?`, id); err != nil {
			return err
		}
		if err := reminders.SkipPassedTx(ctx, tx, now, id); err != nil {
			return err
		}
		if s.Calendar != nil {
			if err := s.Calendar.ItemRestored(ctx, tx, now, s.saved(ctx, tx, id, cur.OwnerID, false, fieldsOf(cur)), memo); err != nil {
				return err
			}
		}
		if err := domain.Audit(ctx, tx, now, "item.restore", "item", id, nil); err != nil {
			return err
		}
		if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: id, Action: changes.Created, OwnerID: cur.OwnerID,
			Household: cur.Visibility == "household"}); err != nil {
			return err
		}
		return s.Events.Append(ctx, tx, now, EvRestored, id, s.event(id, fieldsOf(cur), cur.Source))
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// DeleteForever deletes one of the caller's own trashed items for good, with
// its attachments.
func (s *Service) DeleteForever(ctx context.Context, id string, rev int64) error {
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, _, err := s.loadTrashed(ctx, tx, id)
		if err != nil {
			return err
		}
		// Whoever moved an item to the trash can restore it, but only its
		// owner deletes it for good.
		if uid, all := domain.Viewer(ctx); !all && cur.OwnerID != uid {
			return domain.NotFound("item")
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		return s.hardDelete(ctx, tx, now, cur, "item.delete")
	})
}

// EmptyTrash deletes every item the caller had in the trash when it was
// called, for good, in batches; it returns how many.
func (s *Service) EmptyTrash(ctx context.Context) (int, error) {
	uid, _ := domain.Viewer(ctx)
	if uid == "" {
		return 0, domain.Invalid("trash", "only a user can empty their trash")
	}
	upTo := domain.MS(s.Clock.Now())
	total, err := s.deleteTrashed(ctx, "item.delete", `i.owner_id = ? AND i.trashed_at <= ?`, uid, upTo)
	if err != nil {
		return total, err
	}
	return total, s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		return domain.Audit(ctx, tx, now, "trash.empty", "user", uid, map[string]any{"count": total})
	})
}

// PurgeTrash deletes items that have been in the trash longer than
// trash.retention, in batches. Each batch commits on its own, so a restart
// resumes where it stopped and a second run finds nothing left to do.
func (s *Service) PurgeTrash(ctx context.Context) (int, error) {
	cutoff := domain.MS(s.Clock.Now().Add(-s.trashRetention()))
	return s.deleteTrashed(ctx, "item.purge", `i.trashed_at <= ?`, cutoff)
}

// deleteTrashed deletes trashed items matching where for good, trashBatch
// per transaction, oldest first.
func (s *Service) deleteTrashed(ctx context.Context, action, where string, args ...any) (int, error) {
	total := 0
	for {
		n := 0
		err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
			n = 0
			list, err := store.Query(ctx, tx, func(sc store.Scanner) (Item, error) { return scanItem(sc) },
				`SELECT `+cols+` FROM items i WHERE i.trashed_at IS NOT NULL AND `+where+` ORDER BY i.trashed_at, i.id LIMIT ?`,
				append(append([]any{}, args...), trashBatch)...)
			if err != nil {
				return err
			}
			for i := range list {
				if err := s.hardDelete(ctx, tx, now, &list[i], action); err != nil {
					return err
				}
			}
			n = len(list)
			return nil
		})
		if err != nil {
			return total, err
		}
		total += n
		if n < trashBatch {
			return total, nil
		}
	}
}

// hardDelete removes an item for good inside tx: its attachments are marked
// deleted (attachments.purge removes the files), the full-text row and the
// index rows go with it, its calendar event is removed.
func (s *Service) hardDelete(ctx context.Context, tx *store.Tx, now time.Time, cur *Item, action string) error {
	id := cur.ID
	if s.Mentions != nil {
		if err := s.Mentions.ItemDeleted(ctx, tx, now, id); err != nil {
			return err
		}
	}
	if s.Calendar != nil {
		if err := s.Calendar.ItemDeleted(ctx, tx, now, id); err != nil {
			return err
		}
	}
	if err := attachments.DeleteForItemTx(ctx, tx, s.Events, now, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, id); err != nil {
		return err
	}
	var details map[string]any
	if cur.TrashedAt != nil {
		details = map[string]any{"trashed_at": cur.TrashedAt.UTC().Format(time.RFC3339)}
	}
	if err := domain.Audit(ctx, tx, now, action, "item", id, details); err != nil {
		return err
	}
	if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: id, Action: changes.Deleted, OwnerID: cur.OwnerID,
		Household: cur.Visibility == "household"}); err != nil {
		return err
	}
	return s.Events.Append(ctx, tx, now, EvDeleted, id, s.event(id, fieldsOf(cur), cur.Source))
}

// TrashCounts are the sizes of a user's whole trash, whatever page was read.
type TrashCounts struct {
	Total int `json:"total" doc:"Items in your trash, across all pages."`
	Owned int `json:"owned" doc:"Of those, the items you own: what empty-trash deletes for good."`
}

// ListTrash returns one page of the trashed items the caller owns or moved
// to the trash, most recently trashed first (every trashed item for the
// system principal).
func (s *Service) ListTrash(ctx context.Context, cursor string, limit int) (list []Item, next string, counts TrashCounts, err error) {
	uid, all := domain.Viewer(ctx)
	where, args := []string{"i.trashed_at IS NOT NULL"}, []any{}
	if !all {
		where, args = append(where, "(i.owner_id = ? OR i.trashed_by = ?)"), append(args, uid, uid)
	}
	// The counts do not depend on the page: the whole trash, and the part
	// empty-trash deletes (the caller's own items).
	if err := s.DB.R.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(i.owner_id = ?), 0) FROM items i WHERE `+strings.Join(where, " AND "),
		append([]any{uid}, args...)...).Scan(&counts.Total, &counts.Owned); err != nil {
		return nil, "", counts, fmt.Errorf("count trash: %w", err)
	}
	after, err := api.DecodeCursor(cursor)
	if err != nil {
		return nil, "", counts, err
	}
	if after != "" {
		ms, id, ok := strings.Cut(after, ":")
		at, perr := strconv.ParseInt(ms, 10, 64)
		if !ok || perr != nil || id == "" {
			return nil, "", counts, api.Invalid("invalid cursor", api.FieldError{Field: "cursor", Location: "query.cursor", Message: "malformed cursor"})
		}
		where, args = append(where, "(i.trashed_at < ? OR (i.trashed_at = ? AND i.id < ?))"), append(args, at, at, id)
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	list, err = store.Query(ctx, s.DB.R, func(sc store.Scanner) (Item, error) { return scanItem(sc) },
		`SELECT `+cols+` FROM items i WHERE `+strings.Join(where, " AND ")+` ORDER BY i.trashed_at DESC, i.id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, "", counts, fmt.Errorf("list trash: %w", err)
	}
	if len(list) > limit {
		list = list[:limit]
		last := list[len(list)-1]
		next = api.EncodeCursor(strconv.FormatInt(domain.MS(*last.TrashedAt), 10) + ":" + last.ID)
	}
	ptrs := make([]*Item, len(list))
	for i := range list {
		ptrs[i] = &list[i]
	}
	if err := s.withAttachments(ctx, ptrs); err != nil {
		return nil, "", counts, err
	}
	return list, next, counts, nil
}
