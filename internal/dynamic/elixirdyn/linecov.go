package elixirdyn

import (
	"slices"
	"strconv"
	"strings"
)

// FormatLineCov formats line hit counts as "<executed ranges>|<unexecuted instrumentable ranges>"
// (matching dynamic.Record.LineCov validation).
func FormatLineCov(hits map[int]int) string {
	var execLines, unexecLines []int
	for ln, cnt := range hits {
		if ln <= 0 {
			continue
		}
		if cnt > 0 {
			execLines = append(execLines, ln)
		} else {
			unexecLines = append(unexecLines, ln)
		}
	}
	return formatRanges(execLines) + "|" + formatRanges(unexecLines)
}

func formatRanges(lines []int) string {
	if len(lines) == 0 {
		return ""
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)
	var b strings.Builder
	start, prev := lines[0], lines[0]
	flush := func() {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(start))
		if prev > start {
			b.WriteByte('-')
			b.WriteString(strconv.Itoa(prev))
		}
	}
	for _, ln := range lines[1:] {
		if ln == prev+1 {
			prev = ln
			continue
		}
		flush()
		start, prev = ln, ln
	}
	flush()
	return b.String()
}

// ParseLineCov decodes a dynamic.Record.LineCov value into sorted [from, to] ranges of executed and unexecuted lines.
func ParseLineCov(s string) (exec, unexec [][2]int, ok bool) {
	a, b, cut := strings.Cut(s, "|")
	if !cut {
		return nil, nil, false
	}
	e, ok1 := parseRanges(a)
	u, ok2 := parseRanges(b)
	if !ok1 || !ok2 {
		return nil, nil, false
	}
	return e, u, true
}

func parseRanges(s string) ([][2]int, bool) {
	if s == "" {
		return nil, true
	}
	parts := strings.Split(s, ",")
	out := make([][2]int, 0, len(parts))
	for _, p := range parts {
		x, y, two := strings.Cut(p, "-")
		a, err1 := strconv.Atoi(x)
		if err1 != nil || a <= 0 {
			return nil, false
		}
		b := a
		if two {
			var err2 error
			b, err2 = strconv.Atoi(y)
			if err2 != nil || b < a {
				return nil, false
			}
		}
		out = append(out, [2]int{a, b})
	}
	return out, true
}

// anyLineIn reports whether any range in rs overlaps [from, to].
func anyLineIn(rs [][2]int, from, to int) bool {
	for _, r := range rs {
		if r[0] <= to && r[1] >= from {
			return true
		}
	}
	return false
}

// anyLineAtOrAfter reports whether any range in rs contains a line >= line.
func anyLineAtOrAfter(rs [][2]int, line int) bool {
	for _, r := range rs {
		if r[1] >= line {
			return true
		}
	}
	return false
}
