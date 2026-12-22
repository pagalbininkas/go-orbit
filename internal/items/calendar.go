package items

import (
	"context"
	"reflect"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-orbit/internal/store"
)

// ItemCalendar is the calendar event an item was promoted to.
type ItemCalendar struct {
	AccountID    string     `json:"account_id" doc:"Calendar account (cal_…) the event lives in."`
	Provider     string     `json:"provider" enum:"caldav,google"`
	CalendarID   string     `json:"calendar_id" doc:"The calendar within the account."`
	CalendarName string     `json:"calendar_name"`
	State        string     `json:"state" enum:"pending,synced,error,deleting" doc:"pending: a change waits to be written; synced: the event matches the item; error: the last write failed (see error); deleting: the event is being removed."`
	HTMLURL      string     `json:"html_url,omitempty" doc:"Link to the event in the provider's web UI (Google only)."`
	LastSyncedAt *time.Time `json:"last_synced_at" nullable:"true"`
	Error        string     `json:"error,omitempty" doc:"Why the last write failed; never contains credentials or server URLs."`
}

type itemCalendarFields ItemCalendar

// Schema renders ItemCalendar inline and nullable (null means "not promoted").
func (ItemCalendar) Schema(r huma.Registry) *huma.Schema {
	s := huma.SchemaFromType(r, reflect.TypeFor[itemCalendarFields]())
	s.Nullable = true
	s.Description = "The calendar event this item was promoted to (promote-item); null when it is not on a calendar."
	return s
}

// CalendarHook keeps calendar events in step with promoted items. ItemSaved
// and ItemDeleted run inside the item's transaction; Links reads the calendar
// state shown on items.
type CalendarHook interface {
	ItemSaved(ctx context.Context, tx *store.Tx, now time.Time, s Saved) error
	ItemDeleted(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error
	// ItemTrashed queues the removal of a trashed item's event and returns
	// what ItemRestored needs to put it back ("" when it was on no
	// calendar).
	ItemTrashed(ctx context.Context, tx *store.Tx, now time.Time, itemID string) (string, error)
	// ItemRestored puts a restored item's event back on the calendar memo
	// (ItemTrashed's result) names, when that calendar can still take it.
	ItemRestored(ctx context.Context, tx *store.Tx, now time.Time, s Saved, memo string) error
	Links(ctx context.Context, q store.Execer, itemIDs []string) (map[string]*ItemCalendar, error)
}

// calendarSaved tells the calendar hook about an updated item.
func (s *Service) calendarSaved(ctx context.Context, tx *store.Tx, now time.Time, id, owner string, f *fields) error {
	if s.Calendar == nil {
		return nil
	}
	return s.Calendar.ItemSaved(ctx, tx, now, s.saved(ctx, tx, id, owner, false, f))
}

// LoadTx reads a visible item, with its attachments and reminders, inside a
// transaction (calendar promotion writes in the item's transaction).
func (s *Service) LoadTx(ctx context.Context, tx *store.Tx, id string) (*Item, error) {
	return s.saved(ctx, tx, id, "", false, &fields{}).Load()
}

// withCalendar fills the calendar field of items.
func (s *Service) withCalendar(ctx context.Context, q store.Execer, list []*Item) error {
	if s.Calendar == nil || len(list) == 0 {
		return nil
	}
	idList := make([]string, len(list))
	for i, it := range list {
		idList[i] = it.ID
	}
	m, err := s.Calendar.Links(ctx, q, idList)
	if err != nil {
		return err
	}
	for _, it := range list {
		it.Calendar = m[it.ID]
	}
	return nil
}
