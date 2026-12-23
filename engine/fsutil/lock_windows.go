//go:build windows

package fsutil

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	lockfileFailImmediately = 0x1
	lockfileExclusiveLock   = 0x2

	errLockViolation = syscall.Errno(33)
)

var procLockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")

// lock locks one byte far past the end of any database. Windows locks are
// mandatory, so locking the data itself would block ordinary readers such as a
// backup tool.
func lock(f *os.File) error {
	region := syscall.Overlapped{OffsetHigh: 0x7fffffff}
	ok, _, err := procLockFileEx.Call(
		f.Fd(),
		lockfileExclusiveLock|lockfileFailImmediately,
		0,
		1, 0,
		uintptr(unsafe.Pointer(&region)),
	)
	if ok != 0 {
		return nil
	}
	if errors.Is(err, errLockViolation) {
		return ErrLocked
	}
	return fmt.Errorf("fsutil: lock %s: %w", f.Name(), err)
}
