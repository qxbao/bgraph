//go:build windows

package gitx

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

type platformStat struct {
	attrs uint32
}

func lstatStamp(path string) (statStamp, bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return statStamp{exists: false}, true
		}
		return statStamp{}, false
	}
	st, ok := fi.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return statStamp{}, false
	}
	return statStamp{
		exists: true,
		size:   (int64(st.FileSizeHigh) << 32) | int64(st.FileSizeLow),
		mtime:  st.LastWriteTime.Nanoseconds(),
		ctime:  st.CreationTime.Nanoseconds(),
		fmode:  uint32(fi.Mode()),
		extra: platformStat{
			attrs: st.FileAttributes,
		},
	}, true
}
