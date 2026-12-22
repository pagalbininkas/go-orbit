package acceptance_test

import (
	"context"
	"log/slog"
	"regexp"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/config"
)

// lines passes each log line on.
type lines chan string

func (l lines) Write(b []byte) (int, error) {
	select {
	case l <- string(b):
	default:
	}
	return len(b), nil
}

// An open change stream outlives the write timeout and does not hold up the
// shutdown of a serving app.
func TestShutdownWithOpenStream(t *testing.T) {
	logged := make(lines, 1000)
	e := start(t,
		apptest.WithConfig(func(c *config.Config) {
			c.HTTP.Listen = "127.0.0.1:0"
			c.HTTP.WriteTimeout = time.Second
			c.HTTP.ShutdownTimeout = 30 * time.Second
		}),
		apptest.WithOptions(func(o *app.Options) { o.Log = slog.New(slog.NewTextHandler(logged, nil)) }))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ran := make(chan error, 1)
	go func() { ran <- e.App.Run(ctx) }()

	listening := regexp.MustCompile(`msg=http\.listen addr=(\S+)`)
	deadline := time.After(10 * time.Second)
	for addr := ""; addr == ""; {
		select {
		case line := <-logged:
			if m := listening.FindStringSubmatch(line); m != nil {
				addr = m[1]
				// The same session, on the listener Run opened.
				e.Server.URL = "http://" + addr
			}
		case err := <-ran:
			t.Fatalf("run: %v", err)
		case <-deadline:
			t.Fatal("not listening")
		}
	}

	s := openWatch(t, e.Admin)
	if ev := s.next(); ev.Event != "position" {
		t.Fatalf("first event %+v", ev)
	}
	time.Sleep(1500 * time.Millisecond) // past the write timeout
	select {
	case <-s.done:
		t.Fatal("the write timeout ended the stream")
	default:
	}

	began := time.Now()
	cancel()
	select {
	case err := <-ran:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("shutdown did not finish")
	}
	if d := time.Since(began); d > 10*time.Second {
		t.Errorf("shutdown took %s", d)
	}
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Error("the stream did not end")
	}
}
