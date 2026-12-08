//go:build linux

package evalkit

import (
	"os"
	"strconv"
	"time"
)

func machineMemBytes() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	return parseMemTotal(string(b))
}

// groupRSS sums the resident memory of the processes of process group pgid.
func groupRSS(pgid int) int64 {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	page := int64(os.Getpagesize())
	var total int64
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		if g, rss, ok := parseProcStat(string(b)); ok && g == pgid {
			total += rss * page
		}
	}
	return total
}

// watchGroupMemory calls kill once when process group pgid holds more than limit bytes of resident memory (sampled every 500ms).
// The returned function stops the watch.
func watchGroupMemory(pgid int, limit int64, kill func()) (stop func()) {
	if limit <= 0 {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if groupRSS(pgid) > limit {
					kill()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}
