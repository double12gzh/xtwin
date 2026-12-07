//go:build darwin || linux || freebsd || openbsd || netbsd

package kernel

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func tryAcquireCrossProcessFileLock(lockPath string) (func(), bool, error) {
	cleanPath := filepath.Clean(lockPath)
	if err := os.MkdirAll(filepath.Dir(cleanPath), 0o750); err != nil {
		return nil, false, errcode.ErrInternal.WithMsg("failed to create cross-process lock directory").Wrap(err)
	}
	f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- workspace-scoped advisory lockfile path
	if err != nil {
		return nil, false, errcode.ErrInternal.WithMsg("failed to open cross-process lockfile").Wrap(err)
	}
	flockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if flockErr == nil {
		return sync.OnceFunc(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		}), true, nil
	}
	_ = f.Close()
	if errors.Is(flockErr, syscall.EWOULDBLOCK) || errors.Is(flockErr, syscall.EAGAIN) || errors.Is(flockErr, syscall.EINTR) {
		return nil, false, nil
	}
	return nil, false, errcode.ErrInternal.WithMsg("failed to acquire cross-process advisory lock").Wrap(flockErr)
}
