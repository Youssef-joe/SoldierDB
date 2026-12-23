package fsutil

import (
	"errors"
	"os"
)

// ErrLocked is returned by Lock when another open file holds the lock.
var ErrLocked = errors.New("database is locked by another handle")

// Lock takes an exclusive lock on f without waiting. The lock belongs to this
// open file, so it also excludes a second open in the same process. The
// operating system drops it when f is closed or the process dies, so a crash
// never leaves a stale lock.
func Lock(f *os.File) error {
	return lock(f)
}
