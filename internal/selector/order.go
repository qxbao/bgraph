package selector

import (
	"math"
	"math/bits"
	"path"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
)

type covMask [4]uint64

func (m *covMask) set(bit int) {
	b := uint(bit) & 255
	m[b>>6] |= 1 << (b & 63)
}

func orMask(a, b covMask) covMask {
	return covMask{a[0] | b[0], a[1] | b[1], a[2] | b[2], a[3] | b[3]}
}

func diffCount(m, covered covMask) int {
	return bits.OnesCount64(m[0]&^covered[0]) +
		bits.OnesCount64(m[1]&^covered[1]) +
		bits.OnesCount64(m[2]&^covered[2]) +
		bits.OnesCount64(m[3]&^covered[3])
}

func popCount(m covMask) int {
	return bits.OnesCount64(m[0]) + bits.OnesCount64(m[1]) + bits.OnesCount64(m[2]) + bits.OnesCount64(m[3])
}

// MaxTier2SemanticDist is the maximum semantic hop distance placed in Tier 2 (Google TAP / ICSE-SEIP'19 MinDist <= 10).
const MaxTier2SemanticDist = 10

// OrderFailFast permutes sel.Tests in fail-fast priority order while strictly preserving the selected test set (zero tests omitted):
//   - Tier 0: previously_failed tests first, then directly edited/added test units
//   - Tier 1: 1-hop direct precise dependents ordered by pure-Go greedy RTP_add marginal coverage diversity over touched files/1-hop nodes
//   - Tier 2: transitive precise dependents with 2 <= MinDist <= 10 (shortest semantic hop distance first, RTP_add within each hop)
//   - Tier 3: distant precise dependents (MinDist > 10) followed by widened units (!Whole before Whole, then alphabetical).
func OrderFailFast(sel *model.Selection, res Result, failed []string) {
	if sel == nil || len(sel.Tests) <= 1 {
		return
	}
	if res.Graph == nil {
		sel.Tests = OrderSelectedFailFast(sel.Tests, failed)
		return
	}

	failedSet := buildFailedSet(failed)
	editedTests := map[string]bool{}
	for _, a := range sel.AlwaysRun {
		uid, _, _ := strings.Cut(a, "#")
		if !failedSet[a] && !failedSet[uid] {
			editedTests[a] = true
		}
	}
	for _, ci := range res.Changes {
		if ci.Status == 'D' {
			continue
		}
		if res.Graph.Role(ci.Path) == model.RoleTest {
			editedTests[ci.Path] = true
			continue
		}
		for _, r := range ci.Roles {
			if r[0] == model.RoleTest || r[1] == model.RoleTest {
				editedTests[ci.Path] = true
				break
			}
		}
	}

	semDists := res.Graph.SemanticDists(res.ChangedSeeds)
	covByNode := computeCoverageMasks(res, semDists)

	type cand = orderCand

	var tier0, tier3 []cand
	var tier1 []cand
	tier2ByDist := map[int][]cand{}

	for _, st := range sel.Tests {
		isFailed := failedSet[st.Unit] || slices.Contains(st.Reasons, "previously_failed")
		if isFailed {
			tier0 = append(tier0, cand{st: st, tier: 0, subTier: 0, dist: 0})
			continue
		}
		if unitTouchesEditedTest(st, editedTests) {
			tier0 = append(tier0, cand{st: st, tier: 0, subTier: 1, dist: 0})
			continue
		}
		if st.Widened {
			sub := 1
			if st.Whole {
				sub = 2
			}
			tier3 = append(tier3, cand{st: st, tier: 3, subTier: sub, dist: math.MaxInt32})
			continue
		}

		d, m := unitDistAndMask(st, semDists, covByNode)
		if d <= 1 {
			tier1 = append(tier1, cand{st: st, tier: 1, dist: 1, mask: m})
		} else if d <= MaxTier2SemanticDist {
			tier2ByDist[d] = append(tier2ByDist[d], cand{st: st, tier: 2, dist: d, mask: m})
		} else {
			tier3 = append(tier3, cand{st: st, tier: 3, subTier: 0, dist: d, mask: m})
		}
	}

	slices.SortFunc(tier0, func(a, b cand) int {
		if a.subTier != b.subTier {
			return a.subTier - b.subTier
		}
		return strings.Compare(a.st.Unit, b.st.Unit)
	})

	out := make([]model.SelectedTest, 0, len(sel.Tests))
	for _, c := range tier0 {
		out = append(out, c.st)
	}
	out = append(out, greedyRTPAdd(tier1)...)

	var dists []int
	for d := range tier2ByDist {
		dists = append(dists, d)
	}
	slices.Sort(dists)
	for _, d := range dists {
		out = append(out, greedyRTPAdd(tier2ByDist[d])...)
	}

	slices.SortFunc(tier3, func(a, b cand) int {
		if a.subTier != b.subTier {
			return a.subTier - b.subTier
		}
		if a.dist != b.dist {
			if a.dist < b.dist {
				return -1
			}
			return 1
		}
		return strings.Compare(a.st.Unit, b.st.Unit)
	})
	for _, c := range tier3 {
		out = append(out, c.st)
	}

	sel.Tests = out
}

// OrderSelectedFailFast orders an already-computed SelectedTest slice when the underlying Graph is unavailable
// (e.g. a caller passing an externally deserialized Selection directly to bgraph.Commands with Order="fail-fast"),
// inferring hop counts and seed coverage from each SelectedTest.Reasons chain.
func OrderSelectedFailFast(tests []model.SelectedTest, failed []string) []model.SelectedTest {
	if len(tests) <= 1 {
		return slices.Clone(tests)
	}
	failedSet := buildFailedSet(failed)
	seedIdx := map[string]int{}
	nextBit := 0

	type cand struct {
		st      model.SelectedTest
		subTier int
		dist    int
		mask    covMask
	}
	var tier0, tier1, tier3 []cand
	tier2ByDist := map[int][]cand{}

	for _, st := range tests {
		if failedSet[st.Unit] || slices.Contains(st.Reasons, "previously_failed") {
			tier0 = append(tier0, cand{st: st, subTier: 0})
			continue
		}
		minHops, editedSelf, m := inferFromReasons(st, seedIdx, &nextBit)
		if editedSelf {
			tier0 = append(tier0, cand{st: st, subTier: 1})
			continue
		}
		if st.Widened {
			sub := 1
			if st.Whole {
				sub = 2
			}
			tier3 = append(tier3, cand{st: st, subTier: sub, dist: math.MaxInt32})
			continue
		}
		if minHops <= 1 {
			tier1 = append(tier1, cand{st: st, dist: 1, mask: m})
		} else if minHops <= MaxTier2SemanticDist {
			tier2ByDist[minHops] = append(tier2ByDist[minHops], cand{st: st, dist: minHops, mask: m})
		} else {
			tier3 = append(tier3, cand{st: st, subTier: 0, dist: minHops, mask: m})
		}
	}

	toRTP := func(in []cand) []model.SelectedTest {
		// Reuse greedyRTPAdd via conversion.
		if len(in) == 0 {
			return nil
		}
		rem := slices.Clone(in)
		out := make([]model.SelectedTest, 0, len(rem))
		var covered covMask
		for len(rem) > 0 {
			bestIdx := 0
			bestGain := -1
			bestPop := -1
			for i, c := range rem {
				gain := diffCount(c.mask, covered)
				pop := popCount(c.mask)
				if gain > bestGain ||
					(gain == bestGain && pop > bestPop) ||
					(gain == bestGain && pop == bestPop && c.st.Unit < rem[bestIdx].st.Unit) {
					bestIdx = i
					bestGain = gain
					bestPop = pop
				}
			}
			if bestGain == 0 && covered != (covMask{}) {
				covered = covMask{}
				continue
			}
			chosen := rem[bestIdx]
			covered = orMask(covered, chosen.mask)
			out = append(out, chosen.st)
			rem = slices.Delete(rem, bestIdx, bestIdx+1)
		}
		return out
	}

	slices.SortFunc(tier0, func(a, b cand) int {
		if a.subTier != b.subTier {
			return a.subTier - b.subTier
		}
		return strings.Compare(a.st.Unit, b.st.Unit)
	})
	out := make([]model.SelectedTest, 0, len(tests))
	for _, c := range tier0 {
		out = append(out, c.st)
	}
	out = append(out, toRTP(tier1)...)
	var dists []int
	for d := range tier2ByDist {
		dists = append(dists, d)
	}
	slices.Sort(dists)
	for _, d := range dists {
		out = append(out, toRTP(tier2ByDist[d])...)
	}
	slices.SortFunc(tier3, func(a, b cand) int {
		if a.subTier != b.subTier {
			return a.subTier - b.subTier
		}
		if a.dist != b.dist {
			return a.dist - b.dist
		}
		return strings.Compare(a.st.Unit, b.st.Unit)
	})
	for _, c := range tier3 {
		out = append(out, c.st)
	}
	return out
}

func inferFromReasons(st model.SelectedTest, seedIdx map[string]int, nextBit *int) (minHops int, editedSelf bool, m covMask) {
	minHops = math.MaxInt32
	for _, r := range st.Reasons {
		if !strings.Contains(r, "(changed") {
			if strings.Contains(r, "bgraph.toml rule") {
				minHops = min(minHops, 1)
			}
			continue
		}
		parts := strings.Split(r, " ; ")
		hops := 0
		for _, p := range parts {
			if strings.Contains(p, "->") && !strings.Contains(p, "--implicit->") && !strings.Contains(p, "--symlink->") {
				hops++
			}
		}
		last := parts[len(parts)-1]
		seed, _, _ := strings.Cut(last, " (")
		seed = strings.TrimSpace(seed)
		if seed != "" {
			idx, ok := seedIdx[seed]
			if !ok {
				idx = *nextBit
				*nextBit++
				seedIdx[seed] = idx
			}
			m.set(idx)
			if hops == 0 && (seed == st.Unit || slices.Contains(st.Files, seed)) {
				editedSelf = true
			}
		}
		if hops == 0 {
			hops = 1
		}
		minHops = min(minHops, hops)
	}
	if minHops == math.MaxInt32 {
		minHops = 1
	}
	return minHops, editedSelf, m
}

func buildFailedSet(failed []string) map[string]bool {
	m := make(map[string]bool, len(failed)*2)
	for _, raw := range failed {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		m[id] = true
		if uid, _, ok := strings.Cut(id, "#"); ok && uid != "" {
			m[uid] = true
		}
	}
	return m
}

func unitTouchesEditedTest(st model.SelectedTest, editedTests map[string]bool) bool {
	if len(editedTests) == 0 {
		return false
	}
	if editedTests[st.Unit] {
		return true
	}
	for _, f := range st.Files {
		if editedTests[f] {
			return true
		}
	}
	if st.Dir != "" {
		for ef := range editedTests {
			if path.Dir(ef) == st.Dir {
				return true
			}
		}
	}
	if !st.Whole && st.Project != "" && len(st.Files) == 1 && strings.HasPrefix(st.Files[0], "<") {
		for ef := range editedTests {
			if eco.Within(ef, st.Project) {
				return true
			}
		}
	}
	return false
}

func computeCoverageMasks(res Result, semDists map[string]int) map[string]covMask {
	cov := make(map[string]covMask, len(res.PreciseReach))
	if res.Graph == nil || len(res.ChangedSeeds) == 0 {
		return cov
	}
	nextBit := 0
	var queue []string
	inQ := make(map[string]bool, len(res.PreciseReach))
	enqueue := func(n string) {
		if !inQ[n] {
			inQ[n] = true
			queue = append(queue, n)
		}
	}

	for _, s := range res.ChangedSeeds {
		m := cov[s]
		m.set(nextBit)
		nextBit++
		cov[s] = m
		enqueue(s)
	}

	// Assign additional feature bits to direct 1-hop non-virtual nodes so RTP_add diversifies across distinct 1-hop modules too.
	var hop1 []string
	for n, d := range semDists {
		if d == 1 && !strings.HasPrefix(n, "<") {
			hop1 = append(hop1, n)
		}
	}
	slices.Sort(hop1)
	for _, n := range hop1 {
		m := cov[n]
		m.set(nextBit)
		nextBit++
		cov[n] = m
		enqueue(n)
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		inQ[cur] = false
		cm := cov[cur]
		for _, dep := range res.Graph.DirectDependents(cur) {
			if _, ok := res.PreciseReach[dep]; !ok {
				continue
			}
			om := cov[dep]
			nm := orMask(om, cm)
			if nm != om {
				cov[dep] = nm
				enqueue(dep)
			}
		}
	}
	return cov
}

func unitDistAndMask(st model.SelectedTest, semDists map[string]int, cov map[string]covMask) (int, covMask) {
	bestDist := -1
	var m covMask
	check := func(node string) {
		if cm, ok := cov[node]; ok {
			m = orMask(m, cm)
		}
		if d, ok := semDists[node]; ok {
			if bestDist < 0 || d < bestDist {
				bestDist = d
			}
		}
	}
	check(st.Unit)
	for _, f := range st.Files {
		check(f)
	}
	if bestDist < 0 {
		// Selected by an explicit [[rule]] target without a graph edge: treat as direct 1-hop.
		bestDist = 1
	} else if bestDist == 0 {
		// Same-package / owning unit of a non-test changed file (edited tests were already placed in Tier 0).
		bestDist = 1
	}
	return bestDist, m
}

type orderCand struct {
	st      model.SelectedTest
	tier    int
	subTier int
	dist    int
	mask    covMask
}

func greedyRTPAdd(items []orderCand) []model.SelectedTest {
	if len(items) == 0 {
		return nil
	}
	rem := slices.Clone(items)
	out := make([]model.SelectedTest, 0, len(rem))
	var covered covMask
	for len(rem) > 0 {
		bestIdx := 0
		bestGain := -1
		bestPop := -1
		for i, c := range rem {
			gain := diffCount(c.mask, covered)
			pop := popCount(c.mask)
			if betterRTPCandidate(gain, pop, c.st, bestGain, bestPop, rem[bestIdx].st) {
				bestIdx = i
				bestGain = gain
				bestPop = pop
			}
		}
		if bestGain == 0 && covered != (covMask{}) {
			// Standard Additional-Greedy reset once all reachable features have been covered at least once.
			covered = covMask{}
			continue
		}
		chosen := rem[bestIdx]
		covered = orMask(covered, chosen.mask)
		out = append(out, chosen.st)
		rem = slices.Delete(rem, bestIdx, bestIdx+1)
	}
	return out
}

func betterRTPCandidate(gainA, popA int, a model.SelectedTest, gainB, popB int, b model.SelectedTest) bool {
	if gainA != gainB {
		return gainA > gainB
	}
	if popA != popB {
		return popA > popB
	}
	if a.Whole != b.Whole {
		return !a.Whole
	}
	if len(a.Files) != len(b.Files) && len(a.Files) > 0 && len(b.Files) > 0 {
		return len(a.Files) < len(b.Files)
	}
	return a.Unit < b.Unit
}
