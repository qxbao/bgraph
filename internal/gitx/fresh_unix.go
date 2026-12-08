//go:build linux || aix || android || illumos || solaris

package gitx

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

type platformStat struct {
	ino  uint64
	dev  uint64
	mode uint32
}

func lstatStamp(path string) (statStamp, bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return statStamp{exists: false}, true
		}
		return statStamp{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return statStamp{}, false
	}
	return statStamp{
		exists: true,
		size:   st.Size,
		mtime:  int64(st.Mtim.Sec)*1e9 + int64(st.Mtim.Nsec),
		ctime:  int64(st.Ctim.Sec)*1e9 + int64(st.Ctim.Nsec),
		fmode:  uint32(fi.Mode()),
		extra: platformStat{
			ino:  uint64(st.Ino),
			dev:  uint64(st.Dev),
			mode: uint32(st.Mode),
		},
	}, true
}
