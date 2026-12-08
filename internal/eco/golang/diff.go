package golang

// diffHunk is one changed line range between base [b0,b1) and head [h0,h1) using 0-based line indices.
type diffHunk struct{ b0, b1, h0, h1 int }

// myersDiffLines computes the minimal line-level edit hunks between a and b in pure Go using Myers' O(ND) algorithm
// after stripping the common prefix and suffix. When the edit distance exceeds maxMyersDist it returns a single whole-middle
// hunk with exact=false so callers fail closed without spawning git or spending quadratic time on giant diffs.
func myersDiffLines(a, b []string) (hunks []diffHunk, exact bool) {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	a2, b2 := a[pre:len(a)-suf], b[pre:len(b)-suf]
	if len(a2) == 0 && len(b2) == 0 {
		return nil, true
	}
	whole := []diffHunk{{pre, pre + len(a2), pre, pre + len(b2)}}
	if len(a2) == 0 || len(b2) == 0 {
		return whole, true
	}
	ids := make(map[string]int, len(a2)+len(b2))
	intern := func(s string) int {
		if v, ok := ids[s]; ok {
			return v
		}
		v := len(ids)
		ids[s] = v
		return v
	}
	x := make([]int, len(a2))
	for i, s := range a2 {
		x[i] = intern(s)
	}
	y := make([]int, len(b2))
	for i, s := range b2 {
		y[i] = intern(s)
	}
	n, m := len(x), len(y)
	maxD := n + m
	const maxMyersDist = 1000
	if maxD > maxMyersDist {
		maxD = maxMyersDist
	}
	off := maxD + 1
	v := make([]int, 2*maxD+3)
	var trace [][]int
	found := -1
	for d := 0; d <= maxD && found < 0; d++ {
		trace = append(trace, append([]int(nil), v...))
		for k := -d; k <= d; k += 2 {
			var i int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				i = v[off+k+1]
			} else {
				i = v[off+k-1] + 1
			}
			j := i - k
			for i < n && j < m && x[i] == y[j] {
				i++
				j++
			}
			v[off+k] = i
			if i >= n && j >= m {
				found = d
				break
			}
		}
	}
	if found < 0 {
		return whole, false
	}
	type pair struct{ i, j int }
	var diag []pair
	i, j := n, m
	for d := found; d > 0; d-- {
		vv := trace[d]
		k := i - j
		var pk int
		if k == -d || (k != d && vv[off+k-1] < vv[off+k+1]) {
			pk = k + 1
		} else {
			pk = k - 1
		}
		pi := vv[off+pk]
		pj := pi - pk
		mi := pi + 1 // deletion from a
		if pk == k+1 {
			mi = pi // insertion from b
		}
		for i > mi {
			diag = append(diag, pair{i - 1, j - 1})
			i--
			j--
		}
		i, j = pi, pj
	}
	for i > 0 && j > 0 {
		diag = append(diag, pair{i - 1, j - 1})
		i--
		j--
	}
	var out []diffHunk
	ci, cj := 0, 0
	for k := len(diag) - 1; k >= -1; k-- {
		ni, nj := n, m
		if k >= 0 {
			ni, nj = diag[k].i, diag[k].j
		}
		if ni > ci || nj > cj {
			out = append(out, diffHunk{pre + ci, pre + ni, pre + cj, pre + nj})
		}
		ci, cj = ni+1, nj+1
	}
	return out, true
}
