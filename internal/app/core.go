package app

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/attachments"
	"github.com/aurimasniekis/go-orbit/internal/blob"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/httpapi"
	"github.com/aurimasniekis/go-orbit/internal/items"
	"github.com/aurimasniekis/go-orbit/internal/labels"
	"github.com/aurimasniekis/go-orbit/internal/views"
)

// changeRetention is how long the change feed keeps rows for resuming streams.
const changeRetention = 7 * 24 * time.Hour

// wireCore builds items, labels, views, attachments and the change stream.
func wireCore(a *App, s *Services) error {
	if a == nil {
		s.registrars = append(s.registrars, (&httpapi.Items{}).Register, (&httpapi.Labels{}).Register, (&httpapi.Views{}).Register,
			(&httpapi.Attachments{}).Register)
		return nil
	}
	d := s.Deps
	s.Items = items.New(d)
	s.Items.TrashRetention = a.Cfg.Trash.Retention
	s.Labels = labels.New(d)
	s.Views = views.New(d)
	s.Attachments = attachments.New(d, blob.Local{Dir: a.Cfg.Storage.Path}, a.Cfg.Storage.MaxUploadBytes, a.outbound.Attachments, a.Log)
	s.Attachments.PublicURL = a.Cfg.HTTP.PublicURL
	s.Attachments.Principals = a.Auth.PrincipalFor
	att := &httpapi.Attachments{Svc: s.Attachments}
	watch := &httpapi.Watch{DB: a.DB, Hub: d.Changes, SessionCan: a.Auth.SessionCan}
	s.registrars = append(s.registrars, (&httpapi.Items{Svc: s.Items, Views: s.Views}).Register, (&httpapi.Labels{Svc: s.Labels}).Register,
		(&httpapi.Views{Svc: s.Views}).Register, att.Register)
	s.browser = append(s.browser, att.MountBrowserRoutes, watch.MountBrowserRoutes)

	// Uploads (and MCP calls carrying base64 files) need more than the
	// default request body limit.
	inline := int64(httpapi.MaxJSONUploadBody)
	s.bodyLimits = map[string]int64{
		http.MethodPost + " /attachments":        a.Cfg.Storage.MaxUploadBytes,
		http.MethodPost + " /attachments/upload": inline,
		http.MethodPost + " /mcp":                inline,
	}
	a.onShutdown = append(a.onShutdown, d.Changes.Close)
	a.RegisterJob(Job{Name: "attachments.purge", Interval: time.Hour, RunAtStart: true, Run: s.Attachments.Purge})
	// Crash orphans: blob files without an attachment row, older than a day.
	a.RegisterJob(Job{Name: "attachments.sweep", Interval: 24 * time.Hour, RunAtStart: true, Run: func(ctx context.Context) error {
		_, err := s.Attachments.SweepOrphans(ctx, false)
		return err
	}})
	// Items longer than trash.retention in the trash are deleted for good.
	a.RegisterJob(Job{Name: "items.trash.purge", Interval: time.Hour, RunAtStart: true, Run: func(ctx context.Context) error {
		_, err := s.Items.PurgeTrash(systemCtx(ctx))
		return err
	}})
	a.RegisterJob(Job{Name: "items.idempotency.prune", Interval: time.Hour, RunAtStart: true, Run: s.Items.PruneIdempotency})
	a.RegisterJob(Job{Name: "changes.prune", Interval: 6 * time.Hour, RunAtStart: true, Run: func(ctx context.Context) error {
		return changes.Prune(ctx, a.DB.W, a.Clock.Now().Add(-changeRetention))
	}})
	return nil
}

// bodyLimit returns the request body limit for r (path relative to the API prefix).
func (s *Services) bodyLimit(r *http.Request, def int64) int64 {
	path := r.URL.Path[min(len(api.Prefix), len(r.URL.Path)):]
	if n, ok := s.bodyLimits[r.Method+" "+path]; ok && n > def {
		return n
	}
	// Upload links (PUT or POST /uploads/<token>) take files like the raw
	// browser upload.
	if n, ok := s.bodyLimits[http.MethodPost+" /attachments"]; ok && n > def && strings.HasPrefix(path, attachments.UploadPath) {
		return n
	}
	return def
}
