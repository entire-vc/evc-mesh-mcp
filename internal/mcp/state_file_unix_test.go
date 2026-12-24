//go:build !windows

package mcp

import (
	"path/filepath"
	"syscall"
	"testing"
)

func makeTestFIFO(t *testing.T, dir string) string {
	t.Helper()
	fifoPath := filepath.Join(dir, "fifo.json")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	return fifoPath
}
