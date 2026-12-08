package agent

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/qxbao/bgraph"
)

// EstimateTokens estimates context tokens for a wire payload string (~4 UTF-8 bytes per token).
func EstimateTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	return (len(s) + 3) / 4
}

func estimateResultTokens(v texter, textOnly bool) int {
	toks := EstimateTokens(v.Text())
	if !textOnly {
		if b, err := json.Marshal(v); err == nil {
			toks += EstimateTokens(string(b))
		}
	}
	return toks
}

// WaterFill computes a deterministic max-min fair allocation across bucket sizes such that
// 0 <= alloc[i] <= counts[i] and sum(alloc) == min(totalCap, sum(counts)).
// Smaller buckets are preserved completely instead of being starved by one high-fan-out bucket.
func WaterFill(counts []int, totalCap int) []int {
	out := make([]int, len(counts))
	if totalCap <= 0 || len(counts) == 0 {
		return out
	}
	total := 0
	for _, c := range counts {
		if c > 0 {
			total += c
		}
	}
	if total <= totalCap {
		for i, c := range counts {
			if c > 0 {
				out[i] = c
			}
		}
		return out
	}

	rem := totalCap
	active := make([]bool, len(counts))
	activeCnt := 0
	for i, c := range counts {
		if c > 0 {
			active[i] = true
			activeCnt++
		}
	}

	for rem > 0 && activeCnt > 0 {
		share := rem / activeCnt
		if share == 0 {
			for i := range counts {
				if active[i] && rem > 0 {
					out[i]++
					rem--
				}
			}
			break
		}
		progressed := false
		for i, c := range counts {
			if !active[i] {
				continue
			}
			need := c - out[i]
			if need <= share {
				out[i] = c
				rem -= need
				active[i] = false
				activeCnt--
				progressed = true
			}
		}
		if !progressed {
			for i := range counts {
				if active[i] {
					out[i] += share
					rem -= share
				}
			}
			for i := range counts {
				if active[i] && rem > 0 && out[i] < counts[i] {
					out[i]++
					rem--
				}
			}
			break
		}
	}
	return out
}

// waterFillSlice fairly caps items to capItems across buckets defined by bucketOf while preserving
// the original relative order of kept items.
func waterFillSlice[T any](items []T, bucketOf func(T) string, capItems int) ([]T, bool) {
	if capItems >= len(items) {
		return slices.Clone(items), false
	}
	if capItems <= 0 {
		return []T{}, len(items) > 0
	}
	bucketIdx := map[string]int{}
	var counts []int
	itemBucket := make([]int, len(items))
	for i, it := range items {
		k := bucketOf(it)
		idx, ok := bucketIdx[k]
		if !ok {
			idx = len(counts)
			bucketIdx[k] = idx
			counts = append(counts, 0)
		}
		counts[idx]++
		itemBucket[i] = idx
	}
	quota := WaterFill(counts, capItems)
	used := make([]int, len(counts))
	out := make([]T, 0, capItems)
	for i, it := range items {
		b := itemBucket[i]
		if used[b] < quota[b] {
			used[b]++
			out = append(out, it)
		}
	}
	return out, len(out) < len(items)
}

func dependentSeedBucket(d bgraph.Dependent) string {
	if len(d.Chain) > 0 {
		seed, _, _ := strings.Cut(d.Chain[0], " (")
		if seed != "" {
			return seed
		}
	}
	return ""
}

func selectedTestProjectBucket(t bgraph.SelectedTest) string {
	if t.Project != "" {
		return t.Project
	}
	return "."
}

// fitAffectedBudget trims only non-fail-closed lists (Tests, Changed, Narrowed, CachedPassed) using fair project-bucketed
// waterFill to stay within budgetTokens; fail-closed Scope, Risk, Widening, Warnings, AlwaysRun, and *_total counts are NEVER cut.
func fitAffectedBudget(out *AffectedOutput, allChanged []string, allTests []bgraph.SelectedTest, allNarrowed []bgraph.NarrowedTest, allCached []bgraph.CachedTest, compact bool, budgetTokens int, textOnly bool) {
	if budgetTokens <= 0 {
		return
	}
	out.BudgetTokens = budgetTokens
	if estimateResultTokens(*out, textOnly) <= budgetTokens {
		return
	}
	maxN := max(len(out.Tests), max(len(out.Changed), max(len(out.Narrowed), len(out.CachedPassed))))
	if maxN == 0 {
		return
	}
	cappedChanged, _, _ := capList(allChanged, out.Limit)
	cappedTests, _ := waterFillSlice(allTests, selectedTestProjectBucket, out.Limit)
	cappedNarrowed, _, _ := capList(allNarrowed, out.Limit)
	var cappedCached []bgraph.CachedTest
	if len(allCached) > 0 {
		cappedCached, _, _ = capList(allCached, out.Limit)
	}

	buildAt := func(k int) AffectedOutput {
		cand := *out
		kt, tc := waterFillSlice(cappedTests, selectedTestProjectBucket, k)
		cand.Tests = toSelectedTests(kt, compact)
		var cc, nc, pc bool
		cand.Changed, _, cc = capList(cappedChanged, k)
		cand.Narrowed, _, nc = capList(cappedNarrowed, k)
		if len(cappedCached) > 0 {
			cand.CachedPassed, _, pc = capList(cappedCached, k)
		}
		cand.Truncated = out.Truncated || tc || cc || nc || pc
		return cand
	}

	lo, hi := 0, maxN
	best := buildAt(0)
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := buildAt(mid)
		if estimateResultTokens(cand, textOnly) <= budgetTokens {
			best = cand
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	*out = best
}

// fitDependentsBudget trims only Dependents and Tests using fair per-queried-file / per-project waterFill
// to stay within budgetTokens; fail-closed Unresolved, Missing, Files, and *_total counts are NEVER cut.
func fitDependentsBudget(out *DependentsOutput, rawDeps []bgraph.Dependent, rawTests []bgraph.SelectedTest, compact bool, budgetTokens int, textOnly bool) {
	if budgetTokens <= 0 {
		return
	}
	out.BudgetTokens = budgetTokens
	if estimateResultTokens(*out, textOnly) <= budgetTokens {
		return
	}
	cappedDeps, _ := waterFillSlice(rawDeps, dependentSeedBucket, out.Limit)
	cappedTests, _ := waterFillSlice(rawTests, selectedTestProjectBucket, out.Limit)
	maxN := max(len(cappedDeps), len(cappedTests))
	if maxN == 0 {
		return
	}

	buildAt := func(k int) DependentsOutput {
		cand := *out
		kd, dc := waterFillSlice(cappedDeps, dependentSeedBucket, k)
		cand.Dependents = toDependents(kd, compact)
		kt, tc := waterFillSlice(cappedTests, selectedTestProjectBucket, k)
		cand.Tests = toSelectedTests(kt, compact)
		cand.Truncated = out.Truncated || dc || tc
		return cand
	}

	lo, hi := 0, maxN
	best := buildAt(0)
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := buildAt(mid)
		if estimateResultTokens(cand, textOnly) <= budgetTokens {
			best = cand
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	*out = best
}

// fitImpactBudget trims only the preview Tests list using fair project-bucketed waterFill to fit budgetTokens;
// fail-closed Scope, Risk, BlastShare, Widening, Warnings, Unresolved, Hubs, and preview Commands are NEVER cut.
func fitImpactBudget(out *ImpactPreviewOutput, rawTests []bgraph.SelectedTest, compact bool, budgetTokens int, textOnly bool) {
	if budgetTokens <= 0 {
		return
	}
	out.BudgetTokens = budgetTokens
	if estimateResultTokens(*out, textOnly) <= budgetTokens {
		return
	}
	cappedTests, _ := waterFillSlice(rawTests, selectedTestProjectBucket, out.Limit)
	if len(cappedTests) == 0 {
		return
	}

	buildAt := func(k int) ImpactPreviewOutput {
		cand := *out
		kt, tc := waterFillSlice(cappedTests, selectedTestProjectBucket, k)
		cand.Tests = toSelectedTests(kt, compact)
		cand.Truncated = out.Truncated || tc
		return cand
	}

	lo, hi := 0, len(cappedTests)
	best := buildAt(0)
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := buildAt(mid)
		if estimateResultTokens(cand, textOnly) <= budgetTokens {
			best = cand
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	*out = best
}
