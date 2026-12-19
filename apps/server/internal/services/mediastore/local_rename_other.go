//go:build !windows

package mediastore

import (
	"context"
	"os"
)

// replaceInRoot atomically replaces newname with oldname. POSIX rename
// replaces the destination even while other processes hold it open.
func replaceInRoot(_ context.Context, root *os.Root, oldname, newname string) error {
	return root.Rename(oldname, newname)
}
