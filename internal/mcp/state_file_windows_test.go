//go:build windows

package mcp

import "testing"

func makeTestFIFO(t *testing.T, dir string) string {
	t.Helper()
	t.Skip("POSIX FIFOs are not supported on Windows")
	return ""
}
