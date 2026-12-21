//go:build windows

package server

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// openEntry opens a stored entry the way the cache does on Windows, with
// every sharing flag: the file then takes a rename and a removal while the
// test still holds it, as it does on other systems.
func openEntry(t *testing.T, path string) *os.File {
	t.Helper()
	name, err := windows.UTF16PtrFromString(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return os.NewFile(uintptr(handle), path)
}
