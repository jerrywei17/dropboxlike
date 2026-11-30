//go:build unix

package syncengine

import (
	"fmt"
	"io/fs"
	"syscall"
)

// fileKey returns the inode of a file or folder, 0 if unknown.
func fileKey(_ string, info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino)
	}
	return 0
}

// rootIdentity identifies the sync root's folder itself (device + inode),
// so a replaced or unmounted root is noticed (design.md §7.2).
func rootIdentity(_ string, info fs.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d", uint64(st.Dev), uint64(st.Ino))
	}
	return ""
}
