//go:build !windows

package mcp

import (
	"fmt"
	"os"
	"syscall"
)

// openRegularNoFollow opens path read-only without blocking on FIFOs or
// following a symlink final component, verifying the opened descriptor is a
// regular file within maxBytes.
func openRegularNoFollow(path string, maxBytes int64) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		_ = f.Close()
		return nil, fmt.Errorf("runner state file %q is not a regular file within size limit", path)
	}
	return f, nil
}
