package runner

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/qxbao/bgraph/internal/model"
)

// DefaultMaxShards is the default upper bound on active shards emitted by BuildMatrix (--matrix-json).
const DefaultMaxShards = 8

// ShardInfo describes the shard represented by a sharded Plan (--shard I/N).
type ShardInfo struct {
	Index      int     `json:"index"`       // 1..Total
	Total      int     `json:"total"`       // N >= 1
	Units      int     `json:"units"`       // selected test units assigned to this shard
	EstSeconds float64 `json:"est_seconds"` // estimated weight / historical seconds
}

// MatrixShard is one active shard entry in MatrixPlan.Include (`strategy.matrix.include`).
type MatrixShard struct {
	Shard      string  `json:"shard"`       // "I/K" (ready to pass to `bgraph command --shard ${{ matrix.shard }}`)
	Index      int     `json:"index"`       // 1..Total
	Total      int     `json:"total"`       // active shard count K
	Units      int     `json:"units"`       // selected test units in this shard
	EstSeconds float64 `json:"est_seconds"` // estimated weight / historical seconds
}

// MatrixPlan is the JSON output of `bgraph command --matrix-json`, collapsing empty shards automatically.
type MatrixPlan struct {
	Scope      model.Tier       `json:"scope"`
	Full       bool             `json:"full"`
	ShardCount int              `json:"shard_count"`
	TotalUnits int              `json:"total_units"`
	Include    []MatrixShard    `json:"include"`
	Widening   []model.Widening `json:"widening,omitempty"`
	Notes      []string         `json:"notes,omitempty"`
}

// MatrixOptions configures BuildMatrix.
type MatrixOptions struct {
	MaxShards        int                // maximum active shards K (default DefaultMaxShards = 8)
	MinUnitsPerShard int                // minimum units per shard before spawning additional shards (default 1)
	FullThreshold    float64            // 0 = off; selected/total > FullThreshold -> full
	MaxArgChars      int                // default 8000; checked for runner representability (e.g. PHP command bounds)
	NoRunnerArgs     bool               // omit [runner_args] and [runner_env] during runner representability checks
	UnitDurations    map[string]float64 // optional historical median durations (seconds) by unit ID or file path
}

// ParseShardSpec parses a 1-indexed "I/N" shard specification (`1 <= I <= N`).
func ParseShardSpec(spec string) (index, total int, err error) {
	s := strings.TrimSpace(spec)
	lhs, rhs, ok := strings.Cut(s, "/")
	if !ok {
		return 0, 0, fmt.Errorf("invalid --shard %q (want I/N with 1 <= I <= N)", spec)
	}
	idx, err1 := strconv.Atoi(strings.TrimSpace(lhs))
	tot, err2 := strconv.Atoi(strings.TrimSpace(rhs))
	if err1 != nil || err2 != nil || tot < 1 || idx < 1 || idx > tot {
		return 0, 0, fmt.Errorf("invalid --shard %q (want I/N with 1 <= I <= N)", spec)
	}
	return idx, tot, nil
}

// unitWeight returns the positive LPT scheduling weight (in seconds when durations are recorded, or deterministic
// structural weight otherwise) of a SelectedTest.
func unitWeight(t model.SelectedTest, durations map[string]float64) float64 {
	if len(durations) > 0 {
		if d, ok := durations[t.Unit]; ok && d > 0 && !math.IsNaN(d) && !math.IsInf(d, 0) {
			return d
		}
		var sum float64
		matched := 0
		concreteFiles := 0
		for _, f := range t.Files {
			if strings.HasPrefix(f, "<") {
				continue
			}
			concreteFiles++
			if d, ok := durations[f]; ok && d > 0 && !math.IsNaN(d) && !math.IsInf(d, 0) {
				sum += d
				matched++
			}
		}
		if matched > 0 {
			unmatched := concreteFiles - matched
			if unmatched > 0 {
				sum += float64(unmatched)
			}
			return sum
		}
	}
	if t.Whole {
		return 5.0
	}
	if t.ClassFilter {
		if len(t.Classes) == 0 {
			return 0.5
		}
		return float64(len(t.Classes))
	}
	concrete := 0
	for _, f := range t.Files {
		if !strings.HasPrefix(f, "<") {
			concrete++
		}
	}
	if concrete > 1 {
		return float64(concrete)
	}
	return 1.0
}

type weightedBundle struct {
	projRunner [2]string
	units      []model.SelectedTest
	weight     float64
	atomic     bool // indivisible unit (e.g. single SelectedTest or co-located Whole units of same project+runner)
}

// PartitionTests deterministically partitions tests into k shards (`len == k`) using Longest-Processing-Time (LPT)
// bin-packing with (project, runner) locality. Every input SelectedTest appears in EXACTLY ONE shard (0 dropped,
// 0 duplicated). When len(tests) < k, the first len(tests) shards receive 1 unit each and trailing shards are empty.
func PartitionTests(tests []model.SelectedTest, k int, durations map[string]float64) ([][]model.SelectedTest, []float64) {
	if k <= 0 {
		k = 1
	}
	shards := make([][]model.SelectedTest, k)
	loads := make([]float64, k)
	if len(tests) == 0 {
		return shards, loads
	}
	if k == 1 {
		cp := slices.Clone(tests)
		sort.Slice(cp, func(i, j int) bool { return cp[i].Unit < cp[j].Unit })
		var total float64
		for _, t := range cp {
			total += unitWeight(t, durations)
		}
		shards[0] = cp
		loads[0] = roundMillis(total)
		return shards, loads
	}

	sortedTests := slices.Clone(tests)
	sort.Slice(sortedTests, func(i, j int) bool {
		if sortedTests[i].Unit != sortedTests[j].Unit {
			return sortedTests[i].Unit < sortedTests[j].Unit
		}
		if sortedTests[i].Project != sortedTests[j].Project {
			return sortedTests[i].Project < sortedTests[j].Project
		}
		return sortedTests[i].Runner < sortedTests[j].Runner
	})

	// Co-locate units when a (project, runner) includes a Whole fallback so two shards do not redundantly run the
	// whole project alongside individual files, while keeping distinct non-Whole units splittable across shards.
	type prKey = [2]string
	byPR := map[prKey][]model.SelectedTest{}
	var prOrder []prKey
	var totalWeight float64
	for _, t := range sortedTests {
		pk := prKey{cleanProject(t.Project), t.Runner}
		if _, ok := byPR[pk]; !ok {
			prOrder = append(prOrder, pk)
		}
		byPR[pk] = append(byPR[pk], t)
		totalWeight += unitWeight(t, durations)
	}
	sort.Slice(prOrder, func(i, j int) bool {
		if prOrder[i][0] != prOrder[j][0] {
			return prOrder[i][0] < prOrder[j][0]
		}
		return prOrder[i][1] < prOrder[j][1]
	})

	// Build LPT scheduling items: keep a (project, runner) group together as a single locality bundle ONLY when
	// doing so still leaves enough independent items to populate all targetShards AND the group does not exceed
	// 1.10x of a shard's fair share (or when a Whole unit already runs the entire (project, runner) suite).
	type groupCandidate struct {
		pk         prKey
		wholeUnits []model.SelectedTest
		otherUnits []model.SelectedTest
		wholeW     float64
		otherW     float64
	}
	var groups []groupCandidate
	minItemsIfSplit := 0
	for _, pk := range prOrder {
		var gc groupCandidate
		gc.pk = pk
		for _, u := range byPR[pk] {
			w := unitWeight(u, durations)
			if u.Whole {
				gc.wholeUnits = append(gc.wholeUnits, u)
				gc.wholeW += w
			} else {
				gc.otherUnits = append(gc.otherUnits, u)
				gc.otherW += w
			}
		}
		if len(gc.wholeUnits) > 0 {
			minItemsIfSplit++
		} else {
			minItemsIfSplit += len(gc.otherUnits)
		}
		groups = append(groups, gc)
	}

	targetShards := min(k, minItemsIfSplit)
	if targetShards < 1 {
		targetShards = 1
	}
	fairShare := totalWeight / float64(targetShards)

	// Start with all non-Whole groups split into atomic bundles, then coalesce small single-(project, runner) groups
	// that fit within fairShare as long as total item count remains >= targetShards.
	var items []weightedBundle
	remainingItems := minItemsIfSplit
	for _, gc := range groups {
		groupTotal := gc.wholeW + gc.otherW
		if len(gc.wholeUnits) > 0 {
			all := append(slices.Clone(gc.wholeUnits), gc.otherUnits...)
			sort.Slice(all, func(i, j int) bool { return all[i].Unit < all[j].Unit })
			items = append(items, weightedBundle{
				projRunner: gc.pk,
				units:      all,
				weight:     groupTotal,
				atomic:     true,
			})
			continue
		}
		groupAtomicCount := len(gc.otherUnits)
		canCoalesce := groupAtomicCount > 1 &&
			groupTotal <= fairShare*1.10 &&
			(remainingItems-(groupAtomicCount-1)) >= targetShards
		if canCoalesce {
			all := slices.Clone(gc.otherUnits)
			sort.Slice(all, func(i, j int) bool { return all[i].Unit < all[j].Unit })
			items = append(items, weightedBundle{
				projRunner: gc.pk,
				units:      all,
				weight:     groupTotal,
				atomic:     true,
			})
			remainingItems -= (groupAtomicCount - 1)
			continue
		}
		for _, u := range gc.otherUnits {
			items = append(items, weightedBundle{
				projRunner: gc.pk,
				units:      []model.SelectedTest{u},
				weight:     unitWeight(u, durations),
				atomic:     true,
			})
		}
	}

	// Deterministic LPT sort: heaviest first; ties broken by (project, runner, first Unit ID).
	sort.Slice(items, func(i, j int) bool {
		if items[i].weight != items[j].weight {
			return items[i].weight > items[j].weight
		}
		if items[i].projRunner[0] != items[j].projRunner[0] {
			return items[i].projRunner[0] < items[j].projRunner[0]
		}
		if items[i].projRunner[1] != items[j].projRunner[1] {
			return items[i].projRunner[1] < items[j].projRunner[1]
		}
		return items[i].units[0].Unit < items[j].units[0].Unit
	})

	hasPR := make([]map[prKey]bool, k)
	for i := range hasPR {
		hasPR[i] = map[prKey]bool{}
	}
	emptyCount := targetShards
	for idx, it := range items {
		itemsLeftAfter := len(items) - idx - 1
		mustFillEmpty := emptyCount > 0 && itemsLeftAfter < emptyCount

		// Find minimum load among eligible shards within [0, targetShards).
		minLoad := math.Inf(1)
		best := 0
		for s := 0; s < targetShards; s++ {
			if mustFillEmpty && len(shards[s]) > 0 {
				continue
			}
			if loads[s] < minLoad {
				minLoad = loads[s]
				best = s
			}
		}
		// Locality tie-breaker: if a shard in [0, targetShards) already holds this (project, runner) and is within
		// 5% of minLoad (and we don't need this item to populate a still-empty shard), reuse it to keep runner warm.
		if !mustFillEmpty {
			threshold := minLoad*1.05 + 1e-9
			for s := 0; s < targetShards; s++ {
				if hasPR[s][it.projRunner] && loads[s] <= threshold {
					best = s
					break
				}
			}
		}
		if len(shards[best]) == 0 && best < targetShards {
			emptyCount--
		}
		shards[best] = append(shards[best], it.units...)
		loads[best] += it.weight
		hasPR[best][it.projRunner] = true
	}

	for s := range shards {
		if len(shards[s]) > 1 {
			sort.Slice(shards[s], func(i, j int) bool { return shards[s][i].Unit < shards[s][j].Unit })
		}
		loads[s] = roundMillis(loads[s])
	}
	return shards, loads
}

// BuildMatrix computes a dynamic CI shard matrix with empty-shard collapsing for `bgraph command --matrix-json`.
func BuildMatrix(sel model.Selection, opt MatrixOptions) (MatrixPlan, error) {
	maxShards := opt.MaxShards
	if maxShards <= 0 {
		maxShards = DefaultMaxShards
	}
	minUnits := opt.MinUnitsPerShard
	if minUnits <= 0 {
		minUnits = 1
	}

	out := MatrixPlan{
		Scope:      sel.Scope,
		TotalUnits: len(sel.Tests),
		Include:    []MatrixShard{},
	}
	if len(sel.Widening) > 0 {
		out.Widening = slices.Clone(sel.Widening)
	}

	fullPlan := func(note string) MatrixPlan {
		out.Scope = model.TierFull
		out.Full = true
		out.ShardCount = 0
		out.Include = []MatrixShard{}
		if note != "" {
			out.Notes = append(out.Notes, note)
		}
		return out
	}

	switch sel.Scope {
	case model.TierNone:
		out.Notes = append(out.Notes, "no test is affected: 0 shards needed")
		return out, nil
	case model.TierFull:
		return fullPlan("run the full suite"), nil
	}
	if len(sel.Tests) == 0 {
		return fullPlan("scope " + string(sel.Scope) + " but no test was selected: run the full suite"), nil
	}
	if total := sel.IndexStats["units"]; opt.FullThreshold > 0 && total > 0 &&
		float64(len(sel.Tests))/float64(total) > opt.FullThreshold {
		return fullPlan(fmt.Sprintf("selected %d/%d units, exceeding threshold %.2f: run the full suite",
			len(sel.Tests), total, opt.FullThreshold)), nil
	}
	if note := unrepresentableSelectionNote(sel.Tests, Options{
		MaxArgChars:  opt.MaxArgChars,
		NoRunnerArgs: opt.NoRunnerArgs,
	}); note != "" {
		return fullPlan(note), nil
	}

	// Empty-shard collapsing: cap active shards to min(maxShards, ceil(units / minUnits), actual non-empty partitions).
	desired := (len(sel.Tests) + minUnits - 1) / minUnits
	if desired > maxShards {
		desired = maxShards
	}
	if desired > len(sel.Tests) {
		desired = len(sel.Tests)
	}
	if desired < 1 {
		desired = 1
	}

	parts, loads := PartitionTests(sel.Tests, desired, opt.UnitDurations)
	var active [][]model.SelectedTest
	var activeLoads []float64
	for i := range parts {
		if len(parts[i]) > 0 {
			active = append(active, parts[i])
			activeLoads = append(activeLoads, loads[i])
		}
	}
	k := len(active)
	if k > 0 && k < desired {
		// Re-partition directly at k so MatrixShard metadata matches `bgraph command --shard I/k` bit-for-bit.
		active, activeLoads = PartitionTests(sel.Tests, k, opt.UnitDurations)
	}
	out.ShardCount = k
	for i := 0; i < k; i++ {
		out.Include = append(out.Include, MatrixShard{
			Shard:      fmt.Sprintf("%d/%d", i+1, k),
			Index:      i + 1,
			Total:      k,
			Units:      len(active[i]),
			EstSeconds: activeLoads[i],
		})
	}
	return out, nil
}

func roundMillis(v float64) float64 {
	return math.Round(v*1000) / 1000
}
