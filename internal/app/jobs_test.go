package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-x/clock"
)

// TestJobsRunOnTheClock: a job runs at start when it asks to, then once per
// interval; an error or a panic is logged and counted, and the next run
// happens all the same.
func TestJobsRunOnTheClock(t *testing.T) {
	var logs bytes.Buffer // read after every job stopped
	clk := clock.NewFake(time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC))
	cfg := config.Defaults()
	cfg.Database.Path = filepath.Join(t.TempDir(), "orbit.db")
	a, err := New(context.Background(), cfg, Options{Version: "test", Clock: clk, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	a.jobs = nil
	early, late := 0, 0
	a.RegisterJob(Job{Name: "test.early", Interval: time.Minute, RunAtStart: true, Run: func(context.Context) error {
		early++
		switch early {
		case 1:
			return errors.New("first run fails")
		case 2:
			panic("second run panics")
		}
		return nil
	}})
	a.RegisterJob(Job{Name: "test.late", Interval: time.Minute, Run: func(context.Context) error { late++; return nil }})
	a.RegisterJob(Job{Name: "test.off", Run: func(context.Context) error { t.Error("a job without an interval ran"); return nil }})

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := a.startJobs(ctx)
	wait, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for range 2 {
		if err := clk.AwaitWaiters(wait, 2); err != nil {
			t.Fatal(err)
		}
		clk.Advance(time.Minute)
	}
	if err := clk.AwaitWaiters(wait, 2); err != nil {
		t.Fatal(err)
	}
	stop()
	select {
	case <-done:
	case <-wait.Done():
		t.Fatal("the jobs did not stop")
	}
	if early != 3 || late != 2 {
		t.Fatalf("runs: early %d, late %d", early, late)
	}
	for _, want := range []string{"job.failed", "first run fails", "job.panicked", "second run panics", "job=test.early"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no %q in the log: %s", want, logs.String())
		}
	}
	w := httptest.NewRecorder()
	a.ManagementHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	var runs []string
	for line := range strings.Lines(w.Body.String()) {
		if strings.Contains(line, `job="test.early"`) && strings.Contains(line, "outcome=") {
			runs = append(runs, strings.TrimSpace(line))
		}
	}
	if got := strings.Join(runs, "\n"); len(runs) != 2 || !strings.Contains(got, `outcome="error"} 2`) || !strings.Contains(got, `outcome="ok"} 1`) {
		t.Errorf("metrics:\n%s", got)
	}
}
