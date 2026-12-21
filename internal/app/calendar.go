package app

import (
	"errors"
	"net/url"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/calendar"
	"github.com/aurimasniekis/go-orbit/internal/httpapi"
)

// wireCalendar builds calendar accounts, item promotion, the Google connect
// flow and the sync worker. It needs the item service (core) and the
// reminder service (notify); see the features list in wire.go.
func wireCalendar(a *App, s *Services) error {
	if a == nil {
		h := &httpapi.Calendar{}
		s.registrars = append(s.registrars, h.Register)
		return nil
	}
	if s.Items == nil || s.Notifications == nil {
		return errors.New("calendar: the item and reminder services are not wired")
	}
	box, err := a.SecretBox()
	if err != nil {
		return err
	}
	c := a.Cfg.Calendar
	redirect, _ := url.JoinPath(a.Cfg.HTTP.PublicURL, api.Prefix, "calendar/google/callback")
	cs := calendar.New(s.Deps, calendar.Options{Box: box, Policy: a.outbound.Calendar, Items: s.Items, MaxAttempts: c.MaxAttempts, Log: a.Log,
		Build: calendar.BuildOptions{PublicURL: a.Cfg.HTTP.PublicURL, Loc: s.Loc, DefaultDuration: c.DefaultDuration, MarkCompleted: c.Completed == "mark"},
		Google: calendar.GoogleConfig{ClientID: c.Google.ClientID, ClientSecret: c.Google.ClientSecret, AuthURL: c.Google.AuthURL,
			TokenURL: c.Google.TokenURL, RevokeURL: c.Google.RevokeURL, APIBaseURL: c.Google.APIBaseURL, RedirectURL: redirect}})
	s.Calendar = cs
	s.Items.Calendar = cs
	s.Notifications.Reminders.Calendar = cs
	h := &httpapi.Calendar{Svc: cs}
	s.registrars = append(s.registrars, h.Register)
	s.browser = append(s.browser, h.MountBrowserRoutes)
	a.RegisterJob(Job{Name: "calendar.sync", Interval: c.PollInterval, RunAtStart: true, Run: cs.Drain})
	a.RegisterJob(Job{Name: "calendar.prune", Interval: time.Hour, RunAtStart: true, Run: cs.PruneStates})
	return nil
}
