//go:build windows

package winfont

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
)

// AcquireFontLock takes an exclusive lock on the file at path, waiting
// (until ctx is done) while another process holds it. The lock is held
// until the process exits, so it covers a quitting instance that is
// still unloading its fonts after its window has closed: the next
// instance must not adopt fonts that are about to be removed.
func AcquireFontLock(ctx context.Context, path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return fmt.Errorf("open lock file: %w", err)
	}
	for {
		ol := new(windows.Overlapped)
		err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
		if err == nil {
			return nil // the handle is never closed: held for the process's life
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) && !errors.Is(err, windows.ERROR_IO_PENDING) {
			_ = windows.CloseHandle(h)
			return fmt.Errorf("lock file: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = windows.CloseHandle(h)
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
