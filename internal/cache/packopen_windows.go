//go:build windows

package cache

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// openShared opens a response-pack file with every sharing flag, so that
// the flush's rename and pruning's removal go through while another reader
// holds the file, as they do on other systems.
func openShared(path string, access uint32) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(filepath.Clean(path))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

// openForFlush opens a published entry for the flush. Windows flushes only
// a handle opened for writing.
func openForFlush(path string) (*os.File, error) {
	return openShared(path, windows.GENERIC_READ|windows.GENERIC_WRITE)
}

// openForServe opens a published entry for a lookup.
func openForServe(path string) (*os.File, error) {
	return openShared(path, windows.GENERIC_READ)
}
