//go:build darwin || linux || freebsd || openbsd || netbsd

package knowledge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func acquireGitVaultProcessLock(ctx context.Context, canonRoot string) (func(), error) {
	parentDir := filepath.Dir(canonRoot)
	if err := os.MkdirAll(parentDir, 0o750); err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed to create git vault lock directory").Wrap(err)
	}
	lockPath := filepath.Join(parentDir, ".xtwin-git-"+ComputeSHA256Hex([]byte(canonRoot))[:16]+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- lockPath deterministically derived from normalized absRoot
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed to open git vault lockfile").Wrap(err)
	}

	for {
		flockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if flockErr == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(flockErr, syscall.EWOULDBLOCK) && !errors.Is(flockErr, syscall.EAGAIN) && !errors.Is(flockErr, syscall.EINTR) {
			_ = f.Close()
			return nil, errcode.ErrInternal.WithMsg("failed to acquire git vault advisory lock").Wrap(flockErr)
		}
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}
		timer := time.NewTimer(15 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
