package views

import (
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/store/storetest"
)

// TestDeleteFolderSurvivesABusyCommit: the transaction runs twice when the
// first commit is refused as busy; the answer and the rows are those of one.
func TestDeleteFolderSurvivesABusyCommit(t *testing.T) {
	for _, deleteViews := range []bool{false, true} {
		busy := &storetest.BusyCommits{}
		e := newFolderEnv(t, busy.Options()...)
		remove := func(name string) (*FolderDeleted, [3]int64) {
			top := e.folder(t, e.ann, name, "")
			sub := e.folder(t, e.ann, name+" sub", top.ID)
			for _, f := range []string{top.ID, sub.ID} {
				if _, err := e.svc.Create(e.ann, ViewInput{Name: name + " in " + f, FolderID: &f}); err != nil {
					t.Fatal(err)
				}
			}
			before := storetest.Records(t, e.db.R)
			if name == "busy" {
				busy.Arm(nil)
			}
			out, err := e.svc.DeleteFolder(e.ann, top.ID, top.Revision, deleteViews)
			if n := busy.Disarm(); err != nil || (name == "busy") != (n > 0) {
				t.Fatalf("%v, %d busy commits", err, n)
			}
			after := storetest.Records(t, e.db.R)
			return out, [3]int64{after[0] - before[0], after[1] - before[1], after[2] - before[2]}
		}
		plain, plainRows := remove("plain")
		out, rows := remove("busy")
		if len(out.DeletedFolders) != len(plain.DeletedFolders) || len(out.DeletedViews) != len(plain.DeletedViews) ||
			len(out.MovedFolders) != len(plain.MovedFolders) || len(out.MovedViews) != len(plain.MovedViews) {
			t.Errorf("delete views %v: %+v, without a busy commit %+v", deleteViews, out, plain)
		}
		if rows != plainRows || rows[0] == 0 || rows[1] == 0 || rows[2] == 0 {
			t.Errorf("delete views %v: audit, change and outbox rows %v, without a busy commit %v", deleteViews, rows, plainRows)
		}
	}
}
