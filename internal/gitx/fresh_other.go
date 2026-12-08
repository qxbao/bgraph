//go:build !linux && !aix && !android && !illumos && !solaris && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly && !ios && !windows

package gitx

import (
	"errors"
	"io/fs"
	"os"
)

type platformStat struct{}

func lstatStamp(path string) (statStamp, bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return statStamp{exists: false}, true
		}
		return statStamp{}, false
	}
	mt := fi.ModTime().UnixNano()
	return statStamp{
		exists: true,
		size:   fi.Size(),
		mtime:  mt,
		ctime:  mt,
		fmode:  uint32(fi.Mode()),
	}, true
}
