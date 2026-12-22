package ratelimit

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReserveIsAtomicAndRefundable(t *testing.T) {
	now := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	l := New(1, 5, func() time.Time { return now })
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 500 {
		wg.Go(func() {
			if ok, _ := l.Allow("k"); ok {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if allowed.Load() != 5 {
		t.Fatalf("%d of 500 concurrent attempts allowed, want the burst of 5", allowed.Load())
	}
	now = now.Add(time.Minute)
	refund, _, ok := l.Reserve("k")
	if !ok {
		t.Fatal("refilled token not available")
	}
	refund()
	refund() // only the first call gives the token back
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("refunded token not available")
	}
	if ok, wait := l.Allow("k"); ok || wait != time.Minute {
		t.Fatalf("after the refund: allowed %v, wait %s", ok, wait)
	}
}

func TestLimitsAreClamped(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC) }
	// A burst of 0 (one MCP call per minute, halved) still allows one.
	for name, l := range map[string]*Bucket{"per minute": New(1, 0, now), "no interval": NewEvery(0, -1, now)} {
		t.Run(name, func(t *testing.T) {
			if ok, _ := l.Allow("k"); !ok {
				t.Fatal("first attempt refused")
			}
			if ok, _ := l.Allow("k"); ok {
				t.Fatal("second attempt allowed")
			}
		})
	}
}

func TestKeySprayKeepsLockouts(t *testing.T) {
	now := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	l := NewEvery(3*time.Hour, 5, func() time.Time { return now })
	for range 5 {
		l.Allow("victim")
	}
	for i := range MaxKeys + 1000 {
		now = now.Add(time.Millisecond)
		l.Allow("spray-" + strconv.Itoa(i))
	}
	if ok, _ := l.Allow("victim"); ok {
		t.Fatal("key spray reset the lockout")
	}
	// Past the cap new keys share one entry, which the spray has used up.
	if ok, _ := l.Allow("latecomer"); ok {
		t.Fatal("more than MaxKeys keys are tracked")
	}
}
