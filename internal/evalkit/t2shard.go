package evalkit

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// Sharded T2 (docs/evaluation.md, "CI evaluation"): one repository's mutants are split over N CI jobs. Every shard generates the same
// seeded mutant list and keeps the mutants whose index i has i % N == K-1, so the shards partition one mutant set; each shard aims at
// ceil(Mutants/N) killed mutants. Each job writes its own t2.json; MergeT2 folds them back into one result per repository.

// T2ShardEcos lists the ecosystems whose oracle builder honours T2Config.Shard/Shards (calls shardMutants and shardKillTarget).
var T2ShardEcos = map[string]bool{"elixir": true, "zig": true, "jvm": true, "dotnet": true, "scala": true, "go": true, "node": true}

// ParseShard parses "K/N" (1 <= K <= N). The empty string means no sharding (1/1).
func ParseShard(s string) (k, n int, err error) {
	if s == "" {
		return 1, 1, nil
	}
	if _, err := fmt.Sscanf(s, "%d/%d", &k, &n); err != nil || n < 1 || k < 1 || k > n || fmt.Sprintf("%d/%d", k, n) != s {
		return 0, 0, fmt.Errorf("--shard %q: want K/N with 1 <= K <= N", s)
	}
	return k, n, nil
}

func (c *T2Config) sharded() bool { return c.Shards > 1 }

// shardMutants keeps this shard's part of the generated mutant list (all of it when not sharded).
func (c *T2Config) shardMutants(muts []T2Mutant) []T2Mutant {
	if !c.sharded() {
		return muts
	}
	var out []T2Mutant
	for i, m := range muts {
		if i%c.Shards == c.Shard-1 {
			out = append(out, m)
		}
	}
	return out
}

// shardKillTarget is this shard's share of the killed-mutant target n (rounded up, so the shards together aim at >= n).
func (c *T2Config) shardKillTarget(n int) int {
	if !c.sharded() {
		return n
	}
	return (n + c.Shards - 1) / c.Shards
}

// LoadT2Results reads every t2.json found under the given files or directories (searched recursively).
func LoadT2Results(paths []string) ([]T2Result, []string, error) {
	var res []T2Result
	var files []string
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, nil, err
		}
		if !st.IsDir() {
			files = append(files, p)
			continue
		}
		filepath.WalkDir(p, func(f string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && d.Name() == "t2.json" {
				files = append(files, f)
			}
			return nil
		})
	}
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, nil, err
		}
		var q T2Result
		if err := json.Unmarshal(b, &q); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		res = append(res, q)
	}
	return res, files, nil
}

// MergeT2 folds shard results into one result per repository: counts add up, checks and violations are concatenated (mutant IDs are
// unique across shards), the baseline is the first non-empty one, and the median selection ratio is recomputed over all checks.
func MergeT2(parts []T2Result) T2Result {
	var out T2Result
	byName := map[string]int{}
	for _, q := range parts {
		out.RunTests = out.RunTests || q.RunTests
		if q.Wall > out.Wall {
			out.Wall = q.Wall
		}
		for _, r := range q.Repos {
			i, ok := byName[r.Repo.Name]
			if !ok {
				byName[r.Repo.Name] = len(out.Repos)
				out.Repos = append(out.Repos, T2RepoResult{Repo: r.Repo, Baseline: r.Baseline})
				i = len(out.Repos) - 1
			}
			m := &out.Repos[i]
			if q.Shards > 1 {
				m.ShardsOf = max(m.ShardsOf, q.Shards)
				if !slices.Contains(m.ShardsSeen, q.Shard) {
					m.ShardsSeen = append(m.ShardsSeen, q.Shard)
				}
			}
			if m.Baseline.R == "" && r.Baseline.R != "" {
				m.Baseline = r.Baseline
			}
			m.Checks = append(m.Checks, r.Checks...)
			m.Violations = append(m.Violations, r.Violations...)
			m.NativeNotSubset = append(m.NativeNotSubset, r.NativeNotSubset...)
			m.Killed += r.Killed
			m.Survived += r.Survived
			m.Timeout += r.Timeout
			m.NoCompile += r.NoCompile
			m.Errors += r.Errors
			m.Full += r.Full
			m.OracleMs += r.OracleMs
			m.CheckMs += r.CheckMs
			m.Generated = max(m.Generated, r.Generated)
			if r.Error != "" {
				m.Error = strings.TrimPrefix(m.Error+"; "+r.Error, "; ")
			}
		}
	}
	for i := range out.Repos {
		m := &out.Repos[i]
		sort.Slice(m.Checks, func(a, b int) bool { return m.Checks[a].Rec.Mutant.ID < m.Checks[b].Rec.Mutant.ID })
		sort.Slice(m.Violations, func(a, b int) bool { return m.Violations[a].Rec.Mutant.ID < m.Violations[b].Rec.Mutant.ID })
		var bg, nv []float64
		for _, c := range m.Checks {
			if c.Err == "" && !c.Full() && c.Units > 0 {
				bg = append(bg, float64(c.Selected)/float64(c.Units))
				if c.Rec.NativeErr == "" {
					nv = append(nv, float64(len(c.Rec.Native))/float64(c.Units))
				}
			}
		}
		m.MedBgraph, m.MedNative = Percentile(bg, 50), Percentile(nv, 50)
		out.Violations += len(m.Violations)
	}
	sort.Slice(out.Repos, func(a, b int) bool { return out.Repos[a].Repo.Name < out.Repos[b].Repo.Name })
	return out
}

// T2Incomplete lists the repositories without usable evidence: an error, or no killed mutant to check bgraph against.
func T2Incomplete(q T2Result) []string {
	var out []string
	for _, r := range q.Repos {
		if miss := missingShards(r); len(miss) > 0 {
			out = append(out, fmt.Sprintf("%s: no result from shard(s) %v of %d (the shard job died or uploaded nothing)", r.Repo.Name, miss, r.ShardsOf))
		}
		switch {
		case r.Error != "":
			out = append(out, r.Repo.Name+": "+r.Error)
		case r.Killed == 0:
			out = append(out, fmt.Sprintf("%s: no killed mutant (survived %d, nocompile %d, timeout %d, errors %d)", r.Repo.Name, r.Survived, r.NoCompile, r.Timeout, r.Errors))
		}
	}
	return out
}

// T2Summary is a short Markdown summary for a CI step summary: one row per repository, then every violation with its mutant.
func T2Summary(q T2Result) string {
	var b strings.Builder
	verdict := "PASS"
	if q.Violations > 0 {
		verdict = fmt.Sprintf("FAIL: %d safety violation(s)", q.Violations)
	} else if len(T2Incomplete(q)) > 0 {
		verdict = "INCOMPLETE"
	}
	fmt.Fprintf(&b, "## T2 mutation evaluation: %s\n\n", verdict)
	b.WriteString("| repo | eco | generated | killed | survived | nocompile | timeout | errors | full widening | violations | median selected/units |\n|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range q.Repos {
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %d | %d | %d | %d | %.3f |\n", r.Repo.Name, r.Repo.Eco, r.Generated, r.Killed, r.Survived, r.NoCompile, r.Timeout, r.Errors, r.Full, len(r.Violations), r.MedBgraph)
	}
	if inc := T2Incomplete(q); len(inc) > 0 {
		b.WriteString("\n### Incomplete\n\n")
		for _, s := range inc {
			fmt.Fprintf(&b, "- %s\n", s)
		}
	}
	if q.Violations > 0 {
		b.WriteString("\n### Violations (killed by the full suite, missed by bgraph's selection)\n\n")
		for _, r := range q.Repos {
			for _, c := range r.Violations {
				m := c.Rec.Mutant
				fmt.Fprintf(&b, "- `%s` %s `%s:%d` (%s): red outside the selection %v; scope=%s, selected %d/%d\n  ```diff\n  - %s\n  + %s\n  ```\n",
					r.Repo.Name, m.ID, m.File, m.Line, m.Op, c.Missed, c.Scope, c.Selected, c.Units, strings.TrimSpace(m.Before), strings.TrimSpace(m.After))
			}
		}
	}
	fmt.Fprintf(&b, "\nLongest shard: %s\n", q.Wall.Round(time.Second))
	return b.String()
}

// missingShards lists the shards (1-based) of a merged repository result that contributed nothing.
func missingShards(r T2RepoResult) []int {
	var miss []int
	for k := 1; k <= r.ShardsOf; k++ {
		if !slices.Contains(r.ShardsSeen, k) {
			miss = append(miss, k)
		}
	}
	return miss
}
