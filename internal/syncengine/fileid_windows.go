//go:build windows

package syncengine

import (
	"fmt"
	"io/fs"
	"syscall"
)

// byHandle reads the volume serial number and file index of path.
// FILE_FLAG_BACKUP_SEMANTICS lets it open folders too.
func byHandle(path string) (syscall.ByHandleFileInformation, error) {
	var d syscall.ByHandleFileInformation
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return d, err
	}
	h, err := syscall.CreateFile(p, 0, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return d, err
	}
	defer syscall.CloseHandle(h)
	err = syscall.GetFileInformationByHandle(h, &d)
	return d, err
}

// fileKey returns the NTFS file index of a file or folder, 0 if unknown.
func fileKey(path string, _ fs.FileInfo) uint64 {
	d, err := byHandle(path)
	if err != nil {
		return 0
	}
	return uint64(d.FileIndexHigh)<<32 | uint64(d.FileIndexLow)
}

// rootIdentity identifies the sync root's folder itself (volume + index).
func rootIdentity(path string, _ fs.FileInfo) string {
	d, err := byHandle(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", d.VolumeSerialNumber, uint64(d.FileIndexHigh)<<32|uint64(d.FileIndexLow))
}
