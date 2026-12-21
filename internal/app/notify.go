package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/calendar"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/httpapi"
	"github.com/aurimasniekis/go-orbit/internal/items"
	"github.com/aurimasniekis/go-orbit/internal/notify"
	"github.com/aurimasniekis/go-orbit/internal/push"
	"github.com/aurimasniekis/go-orbit/internal/reminders"
	"github.com/aurimasniekis/go-orbit/internal/telegram"
)

// NotifyFeature holds the reminder and notification services. Push and
// Telegram are nil when not configured.
type NotifyFeature struct {
	Reminders *reminders.Service
	Notify    *notify.Service
	Push      *push.Service
	Telegram  *telegram.Service
}

// systemCtx runs background work as the system principal.
func systemCtx(ctx context.Context) context.Context {
	return audit.WithVia(auth.WithPrincipal(ctx, auth.System), "system")
}

// wireNotify builds reminders, the notify outbox, web push and Telegram. It
// needs the item and attachment services (wireCore runs first).
func wireNotify(a *App, s *Services) error {
	if a == nil {
		s.registrars = append(s.registrars, (&httpapi.Reminders{}).Register, (&httpapi.Notifications{}).Register)
		return nil
	}
	if s.Items == nil || s.Attachments == nil {
		return errors.New("notify: the item and attachment services are not wired")
	}
	c := a.Cfg
	n := notify.New(s.Deps, notify.Options{MaxAttempts: c.Notify.MaxAttempts, Retention: c.Notify.Retention, Log: a.Log})
	// Later features, and the people feature's lazy notifier, see it here.
	s.Deps.Notifier = n
	d := s.Deps
	f := &NotifyFeature{Reminders: reminders.New(d), Notify: n}
	s.Notifications = f
	h := &httpapi.Notifications{Deps: d, Notify: n, Pulse: a.pulseStatus, Calendar: func(ctx context.Context) (*calendar.Status, error) {
		if s.Calendar == nil { // wired by a later feature (calendar.go)
			return nil, nil
		}
		return s.Calendar.Status(ctx)
	}}

	if c.Push.Enabled {
		box, err := a.SecretBox()
		if err != nil {
			return err
		}
		subject := c.Push.Subject
		if subject == "" {
			subject = "orbit@localhost"
			if strings.HasPrefix(c.HTTP.PublicURL, "https://") {
				subject = c.HTTP.PublicURL
			}
		}
		ps, err := push.New(systemCtx(context.Background()), d, push.Options{Box: box, Subject: subject, Policy: a.outbound.Push, ExtraHosts: a.Cfg.Push.AllowedHosts, Log: a.Log})
		if err != nil {
			return err
		}
		f.Push, h.Push = ps, ps
		n.SetSender(notify.ChannelWebPush, ps)
	}

	if t := c.Telegram; t.Enabled {
		client := telegram.NewClient(t.APIBaseURL, t.BotToken, &http.Client{Timeout: t.PollTimeout + 30*time.Second})
		tg := telegram.New(d, client, s.Items, s.Attachments, n, telegram.Options{Mode: t.Mode, WebhookSecret: t.WebhookSecret,
			PublicURL: c.HTTP.PublicURL, PollTimeout: t.PollTimeout, MaxUpload: c.Storage.MaxUploadBytes, Log: a.Log,
			CanAddToCalendar: func(ctx context.Context, userID, itemID string) bool {
				return s.Calendar != nil && s.Calendar.CanPromote(ctx, userID, itemID)
			}})
		f.Telegram, h.Telegram = tg, tg
		n.SetSender(notify.ChannelTelegram, tg)
		if t.Mode == telegram.ModeWebhook {
			a.RegisterJob(Job{Name: "telegram.webhook", Interval: 6 * time.Hour, RunAtStart: true,
				Run: func(ctx context.Context) error { return tg.RegisterWebhook(systemCtx(ctx)) }})
		} else {
			a.RegisterJob(Job{Name: "telegram.poll", Interval: time.Second, RunAtStart: true,
				Run: func(ctx context.Context) error { return tg.Poll(systemCtx(ctx)) }})
		}
		a.RegisterJob(Job{Name: "telegram.prune", Interval: 6 * time.Hour, RunAtStart: true, Run: tg.Prune})
		a.RegisterJob(Job{Name: "telegram.recover", Interval: time.Minute, RunAtStart: true,
			Run: func(ctx context.Context) error { return tg.Recover(systemCtx(ctx)) }})
	}

	// Notification actions run as the caller (a session, a token or a linked
	// Telegram chat's user), so visibility and permissions apply.
	n.SetActions(notify.Actions{
		Complete: func(ctx context.Context, itemID string) error {
			done := "done"
			_, err := s.Items.Update(ctx, itemID, 0, items.PatchItemInput{Status: &done})
			return err
		},
		SnoozeReminder: func(ctx context.Context, id string, until time.Time) error {
			_, err := f.Reminders.Snooze(ctx, id, 0, reminders.SnoozeInput{Until: &until})
			return err
		},
		SnoozeItem: func(ctx context.Context, itemID string, until time.Time) error {
			_, err := f.Reminders.SnoozeItem(ctx, itemID, reminders.SnoozeInput{Until: &until})
			return err
		},
		AddToCalendar: func(ctx context.Context, itemID string) error {
			if s.Calendar == nil { // wired by a later feature (calendar.go)
				return domain.Conflict("calendars are not available on this server")
			}
			_, err := s.Calendar.Promote(ctx, itemID, 0, calendar.PromoteInput{})
			return err
		},
	})

	s.registrars = append(s.registrars, (&httpapi.Reminders{Svc: f.Reminders}).Register, h.Register)
	s.browser = append(s.browser, h.MountBrowserRoutes)

	a.RegisterJob(Job{Name: "reminders.fire", Interval: c.Notify.ReminderInterval, RunAtStart: true, Run: func(ctx context.Context) error {
		ctx = systemCtx(ctx)
		fired, err := f.Reminders.FireDue(ctx)
		if fired > 0 {
			// Deliver at once instead of waiting for the next worker run.
			if _, derr := n.Deliver(ctx); derr != nil && err == nil {
				err = derr
			}
		}
		return err
	}})
	a.RegisterJob(Job{Name: "notify.deliver", Interval: c.Notify.PollInterval, RunAtStart: true, Run: func(ctx context.Context) error {
		_, err := n.Deliver(systemCtx(ctx))
		return err
	}})
	a.RegisterJob(Job{Name: "notify.prune", Interval: 6 * time.Hour, RunAtStart: true, Run: n.Prune})
	return nil
}

// pulseStatus reports whether Pulse is enabled and connected: the shared
// connection is up and the last outbox drain succeeded (see GET
// /pulse/status for consumers and errors).
func (a *App) pulseStatus(ctx context.Context) (enabled, connected bool) {
	if !a.Cfg.Events.Pulse.Enabled {
		return false, false
	}
	drained := false
	for _, c := range a.readiness {
		if c.Name == "pulse" {
			drained = c.Check(ctx) == nil
		}
	}
	if a.PulseSink != nil || a.Svc == nil || a.Svc.Pulse == nil || a.Svc.Pulse.Status == nil {
		// Tests replace the publishing connection: only the drain counts.
		return true, drained
	}
	return true, drained && a.Svc.Pulse.Status.Connected()
}
