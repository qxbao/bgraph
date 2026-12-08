package selector

import (
	"strings"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/graph"
	"github.com/qxbao/bgraph/internal/model"
)

// narrowWalk consults any ecosystem implementing eco.Narrower for modified regular source files that passed every
// fail-closed precondition. Returned skipEdges replace only the owning library's direct implicit edge for a narrowed
// file while keeping all other incoming edges (fixture_data, pattern, symlink, ...) active.
func narrowWalk(
	in Input,
	work []Changed,
	info map[string]*ChangeInfo,
	seeds []graph.Seed,
	baseRes, headRes []*eco.Analysis,
	g *graph.Graph,
	units []model.TestUnit,
	unitFiles map[string]bool,
) (map[graph.EdgeKey]bool, []graph.Seed) {
	hasNarrower := false
	for _, e := range in.Ecos {
		if _, ok := e.(eco.Narrower); ok {
			hasNarrower = true
			break
		}
	}
	if !hasNarrower || len(work) == 0 || in.BaseTree == nil || in.HeadTree == nil {
		return nil, nil
	}

	changedSeed := make(map[string]bool, len(seeds))
	nonChangedSeed := map[string]bool{}
	var changedSeeds []graph.Seed
	for _, sd := range seeds {
		if strings.HasPrefix(sd.Reason, "changed") {
			changedSeed[sd.Path] = true
			changedSeeds = append(changedSeeds, sd)
		} else {
			nonChangedSeed[sd.Path] = true
		}
	}

	// Pass 1: the candidates that passed every fail-closed precondition, in change order.
	type candidate struct {
		path     string
		ownerIdx int
		narrower eco.Narrower
	}
	var cands []candidate
	for _, c := range work {
		p := c.Path
		if c.Status != 'M' || c.OldMode != c.NewMode {
			continue
		}
		if c.NewMode != "" && c.NewMode != "100644" && c.NewMode != "100755" {
			continue
		}
		if !changedSeed[p] || nonChangedSeed[p] {
			continue
		}
		ci := info[p]
		if ci == nil || ci.Linked || ci.Global || ci.Rule || ci.Excluded || len(ci.Claimed) > 0 {
			continue
		}

		// Require exactly one ecosystem to claim p as RoleSource on both base and head, with no other ecosystem claiming p.
		ownerIdx := -1
		ambiguous := false
		for i, e := range in.Ecos {
			r := ci.Roles[e.Name()]
			if r[0] == "" && r[1] == "" {
				continue
			}
			if r[0] == model.RoleSource && r[1] == model.RoleSource && ownerIdx < 0 {
				ownerIdx = i
			} else {
				ambiguous = true
				break
			}
		}
		if ownerIdx < 0 || ambiguous {
			continue
		}
		narrower, ok := in.Ecos[ownerIdx].(eco.Narrower)
		if !ok {
			continue
		}
		cands = append(cands, candidate{path: p, ownerIdx: ownerIdx, narrower: narrower})
	}
	if len(cands) == 0 {
		return nil, nil
	}

	// Reach lower bound. Narrowing only ever skips a direct edge into a candidate, so walking from the changed seeds while
	// skipping every direct edge into every candidate not yet known to stay un-narrowed yields nodes the final precise walk
	// (and so the full walk) reaches whatever gets narrowed. When a candidate's skippable owner is already in it, narrowing
	// that candidate cannot shrink the selection: it is left un-narrowed without parsing anything. A candidate left
	// un-narrowed keeps its edges in the final walk, so the bound only grows as candidates settle.
	pending := make(map[string]bool, len(cands))
	skip := map[graph.EdgeKey]bool{}
	for _, c := range cands {
		pending[c.path] = true
		for _, e := range g.Incoming(c.path) {
			skip[graph.EdgeKey{From: e.From, To: e.To, Kind: e.Kind}] = true
		}
	}
	reached := g.WalkSkipping(changedSeeds, skip)
	// settle marks p as staying un-narrowed: its incoming edges become walkable, and whatever they newly reach (from p, a
	// changed seed already in reached) joins the bound. Only edges into p change, so a walk from their unreached sources
	// under the remaining skip set extends the bound exactly.
	settle := func(p string) {
		if !pending[p] {
			return
		}
		delete(pending, p)
		var grow []graph.Seed
		for _, e := range g.Incoming(p) {
			delete(skip, graph.EdgeKey{From: e.From, To: e.To, Kind: e.Kind})
			if _, ok := reached[e.From]; !ok {
				grow = append(grow, graph.Seed{Path: e.From})
			}
		}
		if len(grow) == 0 {
			return
		}
		for n, st := range g.WalkSkipping(grow, skip) {
			if _, ok := reached[n]; !ok {
				reached[n] = st
			}
		}
	}

	var skipEdges map[graph.EdgeKey]bool
	var extraSeeds []graph.Seed

	for _, c := range cands {
		p := c.path
		// Every direct edge into p comes from an already-reached node that is not itself a candidate: whichever edge an
		// ecosystem would skip, its source is walked anyway.
		if ownersReached(g, p, reached, pending) {
			settle(p)
			continue
		}

		nr := c.narrower.NarrowChange(eco.NarrowInput{
			Path:       p,
			BaseTree:   in.BaseTree,
			HeadTree:   in.HeadTree,
			Base:       baseRes[c.ownerIdx],
			Head:       headRes[c.ownerIdx],
			Scanner:    in.Scanner,
			Incoming:   g.Incoming,
			Unresolved: g.Unresolved,
			AlreadyReached: func(n string) bool {
				if pending[n] {
					return false
				}
				_, ok := reached[n]
				return ok
			},
		})
		if !nr.Narrowed || nr.SkipEdge.From == "" || nr.SkipEdge.To != p || nr.SkipEdge.Kind == "" {
			settle(p)
			continue
		}

		cand := make([]graph.Seed, 0, len(nr.Seeds))
		for _, ns := range nr.Seeds {
			cand = append(cand, graph.Seed{Path: ns.Path, Reason: ns.Reason})
		}

		// Compile-safety guard: when the owning package has no test unit of its own (OwnUnit absent from units),
		// never narrow down to zero test units if the un-narrowed library node would reach at least one test unit
		// (ensuring any compile/type error inside the modified function body is still caught by a test build).
		if nr.OwnUnit == "" || !unitFiles[nr.OwnUnit] {
			if !reachesAnyUnit(g.Walk(cand), units) && reachesAnyUnit(g.Walk([]graph.Seed{{Path: nr.SkipEdge.From, Reason: "changed"}}), units) {
				settle(p)
				continue
			}
		}

		if skipEdges == nil {
			skipEdges = map[graph.EdgeKey]bool{}
		}
		skipEdges[graph.EdgeKey{From: nr.SkipEdge.From, To: nr.SkipEdge.To, Kind: nr.SkipEdge.Kind}] = true
		extraSeeds = append(extraSeeds, cand...)
	}
	return skipEdges, extraSeeds
}

// ownersReached reports whether p has at least one direct incoming edge and every one of them comes from a node in reached
// that is not a pending candidate (whose own incoming edges may still be skipped).
func ownersReached(g *graph.Graph, p string, reached graph.Reach, pending map[string]bool) bool {
	es := g.Incoming(p)
	if len(es) == 0 {
		return false
	}
	for _, e := range es {
		if pending[e.From] {
			return false
		}
		if _, ok := reached[e.From]; !ok {
			return false
		}
	}
	return true
}

func reachesAnyUnit(reach graph.Reach, units []model.TestUnit) bool {
	if len(reach) == 0 {
		return false
	}
	for _, u := range units {
		if _, ok := ReachedFile(u, reach); ok {
			return true
		}
	}
	return false
}
