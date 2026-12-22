package app

import (
	"context"
	"errors"

	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
)

// UpgradeDue reports whether New would upgrade the existing database at path:
// apply migrations, or seal the secrets of Orbit 0.4 and older with its first
// keys. It only reads, and closes the database again.
func UpgradeDue(ctx context.Context, path string) (bool, error) {
	err := store.CheckUpgraded(ctx, path, migrations.Main(), func(ctx context.Context, q store.Execer) error {
		var keys int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM keyring_keys`).Scan(&keys); err != nil || keys > 0 {
			return err
		}
		old, err := unsealed(ctx, q)
		if err != nil || len(old) == 0 {
			return err
		}
		return store.ErrUpgradeNeeded
	})
	if errors.Is(err, store.ErrUpgradeNeeded) {
		return true, nil
	}
	return false, err
}
