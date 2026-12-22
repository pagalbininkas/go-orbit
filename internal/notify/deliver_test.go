package notify

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
	"github.com/aurimasniekis/go-x/clock"
)

// countingSender records how often each notification was sent.
type countingSender struct {
	mu     sync.Mutex
	sends  map[string]int
	before func(d Delivery) error
}

func (c *countingSender) Send(_ context.Context, d Delivery) (string, error) {
	c.mu.Lock()
	c.sends[d.ID]++
	c.mu.Unlock()
	if c.before != nil {
		if err := c.before(d); err != nil {
			return "", err
		}
	}
	time.Sleep(time.Millisecond)
	return "ref", nil
}

func newDeliverService(t *testing.T, rows int) (*Service, *clock.Fake, *countingSender, []string) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: t.TempDir() + "/orbit.db", Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	clk := clock.NewFake(time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC))
	now := domain.MS(clk.Now())
	if _, err := db.W.Exec(`INSERT INTO users(id, username, role, created_at, updated_at) VALUES ('usr_1', 'ann', 'admin', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	var idList []string
	for i := range rows {
		id := fmt.Sprintf("ntf_%03d", i)
		if _, err := db.W.Exec(`INSERT INTO notifications(id, user_id, channel, target_id, kind, title, max_attempts, next_attempt_at, created_at, updated_at)
			VALUES (?, 'usr_1', 'web_push', 'psh_1', 'test', 'Hello', 3, ?, ?, ?)`, id, now, now, now); err != nil {
			t.Fatal(err)
		}
		idList = append(idList, id)
	}
	s := New(domain.Deps{DB: db, Clock: clk}, Options{})
	snd := &countingSender{sends: map[string]int{}}
	s.SetSender(ChannelWebPush, snd)
	return s, clk, snd, idList
}

func statusOf(t *testing.T, s *Service, id string) (status string, claim *string) {
	t.Helper()
	if err := s.DB.R.QueryRow(`SELECT status, claim_id FROM notifications WHERE id = ?`, id).Scan(&status, &claim); err != nil {
		t.Fatal(err)
	}
	return status, claim
}

// TestOverlappingWorkersSendOnce (QRY-03): the reminder job, the delivery
// job and test sends drain at the same time; every row is sent exactly once.
func TestOverlappingWorkersSendOnce(t *testing.T) {
	if lease <= claimBatch*sendTimeout {
		t.Fatalf("lease %s does not outlast a batch of %d sends of %s", lease, claimBatch, sendTimeout)
	}
	s, _, snd, idList := newDeliverService(t, 45)
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := s.Deliver(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Go(func() {
		if _, err := s.DeliverIDs(ctx, idList[30:]); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	for _, id := range idList {
		if n := snd.sends[id]; n != 1 {
			t.Errorf("%s sent %d times", id, n)
		}
		if st, claim := statusOf(t, s, id); st != "sent" || claim != nil {
			t.Errorf("%s: %s claim %v", id, st, claim)
		}
	}
}

// TestStaleClaimNeitherSendsNorRecords (QRY-03): a worker whose lease ran
// out and whose row was claimed again does not send it again and does not
// overwrite the newer claim's outcome.
func TestStaleClaimNeitherSendsNorRecords(t *testing.T) {
	s, clk, snd, idList := newDeliverService(t, 2)
	ctx := context.Background()

	// Row 0: claimed, lease expires before the first worker reaches it, and a
	// second worker claims it. The first worker must skip it.
	first, err := s.claim(ctx, idList[:1])
	if err != nil || len(first) != 1 {
		t.Fatalf("claim: %v %d", err, len(first))
	}
	clk.Advance(lease + time.Second)
	second, err := s.claim(ctx, idList[:1])
	if err != nil || len(second) != 1 || second[0].claimID == first[0].claimID {
		t.Fatalf("re-claim: %v %+v", err, second)
	}
	if s.sendOne(ctx, first[0]) || snd.sends[idList[0]] != 0 {
		t.Fatalf("stale claim sent the row: %d", snd.sends[idList[0]])
	}
	if !s.sendOne(ctx, second[0]) || snd.sends[idList[0]] != 1 {
		t.Fatalf("current claim did not send: %d", snd.sends[idList[0]])
	}

	// Row 1: the row is claimed again while the first send is in flight
	// (lease forced out); the first worker's failure is not recorded over
	// the second claim.
	var again []Delivery
	snd.before = func(d Delivery) error {
		if d.ID != idList[1] || again != nil {
			return nil
		}
		if _, err := s.DB.W.Exec(`UPDATE notifications SET lease_until = 0 WHERE id = ?`, d.ID); err != nil {
			t.Error(err)
		}
		again, err = s.claim(ctx, []string{d.ID})
		if err != nil || len(again) != 1 {
			t.Errorf("re-claim in flight: %v %d", err, len(again))
		}
		return errors.New("connection reset")
	}
	first, err = s.claim(ctx, idList[1:])
	if err != nil || len(first) != 1 {
		t.Fatalf("claim: %v", err)
	}
	s.sendOne(ctx, first[0])
	if st, claim := statusOf(t, s, idList[1]); st != "sending" || claim == nil || *claim != again[0].claimID {
		t.Fatalf("stale outcome overwrote the newer claim: %s %v", st, claim)
	}
	if !s.sendOne(ctx, again[0]) {
		t.Fatal("newer claim did not send")
	}
	if st, _ := statusOf(t, s, idList[1]); st != "sent" {
		t.Fatalf("status %s", st)
	}
}
