package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/httpapi"
	"github.com/aurimasniekis/go-orbit/internal/people"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/internal/webhooks"
)

// wirePeople builds people, mention dispatch and webhook delivery. It needs
// the item service (wireCore runs first).
func wirePeople(a *App, s *Services) error {
	if a == nil {
		s.registrars = append(s.registrars, (&httpapi.People{}).Register)
		return nil
	}
	if s.Items == nil {
		return errors.New("people: the item service is not wired")
	}
	box, err := a.SecretBox()
	if err != nil {
		return err
	}
	ps := people.New(s.Deps, box, a.outbound.Webhooks)
	s.People = ps
	d := s.Deps
	d.Notifier = lazyNotifier{s}
	ws := webhooks.New(d, webhooks.Options{People: ps, Items: s.Items, Policy: a.outbound.Webhooks, PublicURL: a.Cfg.HTTP.PublicURL,
		Version: a.Version, MaxAttempts: a.Cfg.Webhooks.MaxAttempts, Retention: a.Cfg.Webhooks.Retention, Log: a.Log})
	s.Items.Mentions = ws
	a.Auth.OnUserCreated(ps.CreateHumanTx)
	ctx := audit.WithVia(auth.WithPrincipal(context.Background(), auth.System), "system")
	if err := ps.EnsureHumans(ctx); err != nil {
		return fmt.Errorf("people: create missing persons: %w", err)
	}
	s.registrars = append(s.registrars, (&httpapi.People{Svc: ps, Webhooks: ws}).Register)
	a.RegisterJob(Job{Name: "webhooks.deliver", Interval: a.Cfg.Webhooks.PollInterval, RunAtStart: true, Run: ws.Drain})
	a.RegisterJob(Job{Name: "webhooks.prune", Interval: 6 * time.Hour, RunAtStart: true, Run: ws.Prune})
	return nil
}

// lazyNotifier forwards to the notifier wired into Services.Deps when it is
// called, so feature order does not matter (and tests may replace it). With
// none wired, mentions notify nobody.
type lazyNotifier struct{ s *Services }

func (n lazyNotifier) Notify(ctx context.Context, tx *store.Tx, userID string, m domain.Notification) error {
	if n.s.Deps.Notifier == nil {
		return nil
	}
	return n.s.Deps.Notifier.Notify(ctx, tx, userID, m)
}
