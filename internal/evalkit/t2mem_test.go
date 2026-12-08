package evalkit

import (
	"strings"
	"testing"
)

func TestMemLimitFrom(t *testing.T) {
	const gib = int64(1) << 30
	for _, c := range []struct {
		env   string
		total int64
		want  int64
	}{
		{"", 16 * gib, 16 * gib * 7 / 10},
		{"2048", 16 * gib, 2 * gib},
		{"0", 16 * gib, 0},          // guard disabled
		{"", 0, 0},                  // unknown machine memory: no limit
		{"lots", 10 * gib, 7 * gib}, // unparsable: default
	} {
		if got := memLimitFrom(c.env, c.total); got != c.want {
			t.Errorf("memLimitFrom(%q, %d) = %d, want %d", c.env, c.total, got, c.want)
		}
	}
	if got := parseMemTotal("MemTotal:       16314664 kB\nMemFree: 1 kB\n"); got != 16314664<<10 {
		t.Errorf("parseMemTotal = %d", got)
	}
}

func TestParseProcStat(t *testing.T) {
	// beam.smp with a command name holding spaces and parentheses; pgrp 4242, rss 123456 pages.
	stat := "4250 (beam (x) smp) S 4242 4242 4242 0 -1 4194560 100 0 0 0 5 1 0 0 20 0 30 0 9999 1048576 123456 18446744073709551615 0 0 0 0 0 0 0 0 0"
	g, rss, ok := parseProcStat(stat)
	if !ok || g != 4242 || rss != 123456 {
		t.Errorf("parseProcStat = %d %d %v", g, rss, ok)
	}
	if _, _, ok := parseProcStat("garbage"); ok {
		t.Error("garbage must not parse")
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	b := &tailBuffer{max: 8}
	b.Write([]byte("0123"))
	b.Write([]byte("45678"))
	if got := b.String(); got != "12345678" {
		t.Errorf("tail = %q", got)
	}
	b.Write([]byte(strings.Repeat("x", 20) + "END"))
	if got := b.String(); got != "xxxxxEND" {
		t.Errorf("tail after a long write = %q", got)
	}
}

func TestCapBufferKeepsTheHeadAndSignalsOnce(t *testing.T) {
	calls := 0
	b := &capBuffer{max: 8, over: func() { calls++ }}
	for _, w := range []string{"abc", "defgh", "ij", "kl"} {
		if n, err := b.Write([]byte(w)); n != len(w) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", w, n, err)
		}
	}
	if got := b.String(); got != "abcdefgh" {
		t.Errorf("kept %q, want abcdefgh", got)
	}
	if calls != 1 {
		t.Errorf("over called %d times, want 1", calls)
	}
}
