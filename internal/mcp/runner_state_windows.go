//go:build windows

package mcp

import (
	"fmt"
	"os"
)

// openRegularNoFollow checks path with Lstat before opening read-only and
// confirms with Stat + SameFile that the opened descriptor is the same regular
// file within maxBytes.
func openRegularNoFollow(path string, maxBytes int64) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	mode := before.Mode()
	if mode&os.ModeSymlink != 0 || !mode.IsRegular() || before.Size() > maxBytes {
		return nil, fmt.Errorf("runner state file %q is not a regular file within size limit", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) || !opened.Mode().IsRegular() || opened.Size() > maxBytes {
		_ = f.Close()
		return nil, fmt.Errorf("runner state file %q changed or is invalid while opening", path)
	}
	return f, nil
}
