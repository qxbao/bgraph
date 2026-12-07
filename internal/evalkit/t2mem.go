package evalkit

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
)

// errMemoryLimit is returned by runGroup when the process group was killed for using more memory than the limit (memLimitBytes).
// The run counts as timed out: a mutant that makes a build or suite allocate without bound (nimble_parsec-54 turns a
// compile-time `n - 1` recursion into `n + 1`) would otherwise take the whole CI runner down with it.
var errMemoryLimit = errors.New("killed: the process group exceeded the memory limit")

// memLimitBytes is the resident-memory limit of one runGroup process group: BGRAPH_EVAL_MEM_LIMIT_MB when set (0 disables the
// guard), else 70% of the machine's memory (Linux; no limit where it is unknown).
func memLimitBytes() int64 {
	return memLimitFrom(os.Getenv("BGRAPH_EVAL_MEM_LIMIT_MB"), machineMemBytes())
}

func memLimitFrom(env string, total int64) int64 {
	if env = strings.TrimSpace(env); env != "" {
		if mb, err := strconv.ParseInt(env, 10, 64); err == nil && mb >= 0 {
			return mb << 20
		}
	}
	return total * 7 / 10
}

// parseMemTotal reads MemTotal from /proc/meminfo content, in bytes (0 when absent).
func parseMemTotal(meminfo string) int64 {
	for _, l := range strings.Split(meminfo, "\n") {
		if v, ok := strings.CutPrefix(l, "MemTotal:"); ok {
			f := strings.Fields(v)
			if len(f) > 0 {
				if kb, err := strconv.ParseInt(f[0], 10, 64); err == nil {
					return kb << 10
				}
			}
		}
	}
	return 0
}

// parseProcStat returns the process group and resident set size (in pages) from /proc/<pid>/stat content. The command name
// (field 2) may hold spaces and parentheses, so fields are counted after its last ')'.
func parseProcStat(stat string) (pgrp int, rssPages int64, ok bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, 0, false
	}
	f := strings.Fields(stat[i+1:])
	// f[0] is field 3 (state): pgrp is field 5, rss field 24.
	if len(f) < 22 {
		return 0, 0, false
	}
	g, err1 := strconv.Atoi(f[2])
	rss, err2 := strconv.ParseInt(f[21], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return g, rss, true
}

// tailBuffer keeps the last max bytes written to it, so a run printing without bound cannot exhaust bgraph-eval's own memory.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if len(p) >= t.max {
		t.buf.Reset()
		t.buf.Write(p[len(p)-t.max:])
		return n, nil
	}
	t.buf.Write(p)
	if over := t.buf.Len() - t.max; over > 0 {
		b := append([]byte(nil), t.buf.Bytes()[over:]...)
		t.buf.Reset()
		t.buf.Write(b)
	}
	return n, nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}
