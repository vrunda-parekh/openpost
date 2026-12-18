//go:build windows

package mediastore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// errorSharingViolation is ERROR_SHARING_VIOLATION, which the syscall
// package does not name.
const errorSharingViolation syscall.Errno = 32

// localReplaceRetry bounds how long Save waits for another process to release
// the destination. Antivirus scanners, indexers, and backup agents commonly
// open files without FILE_SHARE_DELETE for a short time, and Windows refuses
// to replace a file while any such handle is open.
var localReplaceRetry = struct {
	window   time.Duration
	minDelay time.Duration
	maxDelay time.Duration
}{
	window:   2 * time.Second,
	minDelay: 5 * time.Millisecond,
	maxDelay: 100 * time.Millisecond,
}

// replaceInRoot atomically replaces newname with oldname through Root.Rename,
// which keeps both names contained in the root. Windows reports a destination
// held open without delete sharing as ERROR_ACCESS_DENIED or
// ERROR_SHARING_VIOLATION; those failures are retried until the bounded
// window ends or ctx is canceled. Other errors return immediately.
func replaceInRoot(ctx context.Context, root *os.Root, oldname, newname string) error {
	deadline := time.Now().Add(localReplaceRetry.window)
	delay := localReplaceRetry.minDelay
	for {
		err := root.Rename(oldname, newname)
		if err == nil || !replaceBlockedByOpenHandle(root, newname, err) {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return err
		}
		timer := time.NewTimer(min(delay, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-timer.C:
		}
		delay = min(delay*2, localReplaceRetry.maxDelay)
	}
}

func replaceBlockedByOpenHandle(root *os.Root, newname string, err error) bool {
	if errors.Is(err, errorSharingViolation) {
		return true
	}
	if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		return false
	}
	// Replacing a directory is also denied, and waiting cannot change that.
	info, statErr := root.Lstat(newname)
	return statErr != nil || !info.IsDir()
}
