//go:build !windows

package server

import (
	"os"
	"testing"
)

func openEntry(t *testing.T, path string) *os.File {
	t.Helper()
	entry, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return entry
}
