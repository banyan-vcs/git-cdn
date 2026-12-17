//go:build !windows

package cache

import "os"

// openForFlush opens a published entry for the flush. A read-only file
// syncs as well through a read-only handle.
func openForFlush(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil && os.IsPermission(err) {
		return os.Open(path)
	}
	return file, err
}

// openForServe opens a published entry for a lookup.
func openForServe(path string) (*os.File, error) {
	return os.Open(path)
}
