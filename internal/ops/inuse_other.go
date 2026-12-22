//go:build !unix

package ops

import "context"

// InUse cannot ask here whether another process has the database open, and
// reports false; see the Unix version.
func InUse(string) (bool, error) { return false, nil }

// setAside keeps the database's files as old; see copyAside.
func setAside(ctx context.Context, path, old string) (string, error) {
	return copyAside(ctx, path, old)
}
