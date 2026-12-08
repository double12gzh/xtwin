//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd

package execrt

func tryAcquireCrossProcessFileLock(_ string) (func(), bool, error) {
	return func() {}, true, nil
}
