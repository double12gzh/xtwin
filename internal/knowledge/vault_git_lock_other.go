//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd

package knowledge

import "context"

func acquireGitVaultProcessLock(_ context.Context, _ string) (func(), error) {
	return func() {}, nil
}
