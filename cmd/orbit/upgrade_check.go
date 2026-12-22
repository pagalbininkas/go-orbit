package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/ops"
)

// serveUpgradeWait is how long serve waits for another process to close a
// database it has to upgrade, and upgradePoll how often it looks. Tests shorten
// them.
var (
	serveUpgradeWait = 30 * time.Second
	upgradePoll      = 500 * time.Millisecond
)

// waitUnused refuses to upgrade a database that another process has open:
// Orbit 0.4.1 and older take no lock of store.Lock, so an old server is only
// seen by its SQLite locks. It looks again for wait before it gives up. A
// database that needs no upgrade passes, in use or not.
//
// The caller holds store.Lock and must not have the database open. This is a
// check, not a lock: an old server can still start right after it. On Windows
// it always passes.
func waitUnused(ctx context.Context, path string, wait time.Duration, log *slog.Logger) error {
	deadline := time.Now().Add(wait)
	for first := true; ; first = false {
		held, err := ops.InUse(path)
		if err != nil || !held {
			return err
		}
		// Reading fails too while the other process locks everything out.
		due, err := app.UpgradeDue(ctx, path)
		if err == nil && !due {
			return nil
		}
		if !time.Now().Before(deadline) {
			if err != nil {
				return err
			}
			return fmt.Errorf("database %s needs an upgrade, but another process has it open (an older Orbit server, "+
				"a running backup or a sqlite3 shell); stop or close it and try again", path)
		}
		if first {
			log.Warn("db.upgrade.waiting", "db", path, "timeout", wait.String(),
				"hint", "another process has the database open; stop an older Orbit server that uses it")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(upgradePoll):
		}
	}
}
