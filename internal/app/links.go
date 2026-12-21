package app

import (
	"time"

	"github.com/aurimasniekis/go-orbit/internal/httpapi"
	"github.com/aurimasniekis/go-orbit/internal/links"
)

// wireLinks builds link previews (POST /links/preview and its cache).
func wireLinks(a *App, s *Services) error {
	if a == nil {
		s.registrars = append(s.registrars, (&httpapi.Links{}).Register)
		return nil
	}
	if s.Items == nil {
		return errItemsNotWired("links")
	}
	c := a.Cfg.Links
	s.Links = links.New(s.Deps, links.Options{Enabled: c.Previews, PerMinute: c.PerMinute, Policy: a.outbound.Links, Version: a.Version, Log: a.Log})
	s.registrars = append(s.registrars, (&httpapi.Links{Svc: s.Links}).Register)
	a.RegisterJob(Job{Name: "links.prune", Interval: 24 * time.Hour, RunAtStart: true, Run: s.Links.Prune})
	return nil
}
