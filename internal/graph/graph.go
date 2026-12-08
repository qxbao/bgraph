// Package graph holds the file-level graph as the UNION of the Analyses (base tree and current tree, every ecosystem) and walks backwards
// with no depth limit from the set of changed files (docs/architecture.md, "The file graph").
package graph

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/glob"
	"github.com/qxbao/bgraph/internal/model"
)

type patternEdge struct {
	edge model.Edge
	pat  *glob.Pattern
}

// Graph is the reverse graph: for each file To, the edges From→To.
type Graph struct {
	rev      map[string][]model.Edge
	patterns []patternEdge
	// byPrefix: pattern index keyed by the glob's static prefix (directory); "" is a pattern with no prefix (matches anywhere).
	byPrefix   map[string][]int
	badPattern []model.Edge // globs that fail to compile: the selector widens
	roles      map[string]model.Role
	Unresolved []model.Unresolved

	// Lazy forward adjacency index (populated only when ForwardClosure is called: zero overhead on normal selections).
	fwdOnce sync.Once
	fwd     map[string][]model.Edge
	fwdPat  map[string]bool
}

// unresolvedKey identifies an Unresolved for deduplication (every field).
func unresolvedKey(u model.Unresolved) string {
	return strings.Join(append([]string{u.File, u.Spec, string(u.Class), strconv.Itoa(u.Line), fmt.Sprint(u.ScopeTier), u.ScopeDir,
		u.Detail, strconv.FormatBool(u.SkipTests), strconv.FormatBool(u.WidenOrphan), u.Eco}, u.TriggerGlobs...), "\x00")
}

// Build unions the Analyses. Duplicate edges (From, To, Kind) are kept once.
func Build(as ...*eco.Analysis) *Graph {
	g := &Graph{rev: map[string][]model.Edge{}, roles: map[string]model.Role{}}
	type key struct {
		from, to string
		kind     model.EdgeKind
	}
	seen := map[key]bool{}
	seenU := map[string]bool{}
	compiled := map[string]*glob.Pattern{}
	for _, a := range as {
		if a == nil {
			continue
		}
		for p, r := range a.Roles {
			// The test role wins (a file that is a test in either tree is still a test).
			if old, ok := g.roles[p]; !ok || r == model.RoleTest || (old != model.RoleTest && rolePrio(r) > rolePrio(old)) {
				g.roles[p] = r
			}
		}
		for _, e := range a.Edges {
			k := key{e.From, e.To, e.Kind}
			if seen[k] {
				continue
			}
			seen[k] = true
			if e.Kind == model.EdgePattern {
				// The same pattern recurs on many edges (one per project that names it): compile it once.
				pat, ok := compiled[e.To]
				var err error
				if !ok {
					pat, err = glob.Compile(e.To)
					if err == nil {
						compiled[e.To] = pat
					}
				}
				if err != nil {
					g.badPattern = append(g.badPattern, e)
					continue
				}
				if g.byPrefix == nil {
					g.byPrefix = map[string][]int{}
				}
				pre := pat.StaticPrefix()
				g.byPrefix[pre] = append(g.byPrefix[pre], len(g.patterns))
				g.patterns = append(g.patterns, patternEdge{e, pat})
				continue
			}
			g.rev[e.To] = append(g.rev[e.To], e)
		}
		for _, u := range a.Unresolved {
			if k := unresolvedKey(u); !seenU[k] {
				seenU[k] = true
				g.Unresolved = append(g.Unresolved, u)
			}
		}
	}
	for to := range g.rev {
		slices.SortFunc(g.rev[to], func(a, b model.Edge) int {
			if a.From != b.From {
				if a.From < b.From {
					return -1
				}
				return 1
			}
			if a.Kind < b.Kind {
				return -1
			} else if a.Kind > b.Kind {
				return 1
			}
			return 0
		})
	}
	return g
}

func rolePrio(r model.Role) int {
	switch r {
	case model.RoleTest:
		return 5
	case model.RoleSource:
		return 4
	case model.RoleConfig, model.RoleManifest, model.RoleLock:
		return 3
	case model.RoleData, model.RoleGenerated:
		return 2
	}
	return 1
}

// Role returns the role of a file (empty if no ecosystem claims it).
func (g *Graph) Role(p string) model.Role { return g.roles[p] }

// RoleFiles returns all graph files whose role is in roles, sorted lexicographically.
func (g *Graph) RoleFiles(roles ...model.Role) []string {
	if len(roles) == 0 || len(g.roles) == 0 {
		return nil
	}
	want := make(map[model.Role]bool, len(roles))
	for _, r := range roles {
		want[r] = true
	}
	var out []string
	for p, r := range g.roles {
		if want[r] {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// IsVerifiableEdge reports whether edge kind k is statically verifiable by content hashing (TASTING).
// Glob patterns, fixture data reads, probes, generated outputs, user rules, and unknown kinds fail closed.
func IsVerifiableEdge(k model.EdgeKind) bool {
	switch k {
	case model.EdgeImport, model.EdgeTypeOnly, model.EdgeReExport, model.EdgeMod,
		model.EdgeInclude, model.EdgeProjectRef, model.EdgeConftest, model.EdgeImplicit,
		model.EdgeMock, model.EdgeSymlink:
		return true
	default:
		return false
	}
}

func (g *Graph) ensureForward() {
	g.fwdOnce.Do(func() {
		g.fwd = make(map[string][]model.Edge, len(g.rev))
		for _, es := range g.rev {
			for _, e := range es {
				g.fwd[e.From] = append(g.fwd[e.From], e)
			}
		}
		for from := range g.fwd {
			slices.SortFunc(g.fwd[from], func(a, b model.Edge) int {
				if c := strings.Compare(a.To, b.To); c != 0 {
					return c
				}
				return strings.Compare(string(a.Kind), string(b.Kind))
			})
		}
		if len(g.patterns) > 0 {
			g.fwdPat = make(map[string]bool, len(g.patterns))
			for _, pe := range g.patterns {
				g.fwdPat[pe.edge.From] = true
			}
		}
	})
}

// ForwardClosure computes the deterministic transitive dependency closure reachable forward (From -> To) from roots.
// Cycles are handled deterministically by collecting all reachable nodes and edges and sorting them canonically.
// If any fail-closed invariant is violated (invalid patterns, glob pattern edges, non-verifiable edge kinds such as
// fixture_data/probe/generated/rule, or unresolved/dynamic imports touching or covering the closure), unsafeReason is non-empty.
func (g *Graph) ForwardClosure(roots []string) (nodes []string, edges []model.Edge, unsafeReason string) {
	if g == nil {
		return nil, nil, "no dependency graph"
	}
	if len(g.badPattern) > 0 {
		return nil, nil, "graph contains invalid glob pattern edges"
	}
	if len(roots) == 0 {
		return nil, nil, "unit has no graph root files"
	}
	g.ensureForward()
	visited := make(map[string]bool, len(roots))
	queue := make([]string, 0, len(roots))
	for _, r := range roots {
		if r == "" || visited[r] {
			continue
		}
		visited[r] = true
		queue = append(queue, r)
	}
	if len(queue) == 0 {
		return nil, nil, "unit has no non-empty graph root files"
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if g.fwdPat[cur] {
			return nil, nil, "closure contains glob pattern edge from " + cur
		}
		for _, e := range g.fwd[cur] {
			if !IsVerifiableEdge(e.Kind) {
				return nil, nil, fmt.Sprintf("closure contains non-verifiable %s edge (%s -> %s)", e.Kind, e.From, e.To)
			}
			edges = append(edges, e)
			if !visited[e.To] {
				visited[e.To] = true
				queue = append(queue, e.To)
			}
		}
	}
	nodes = make([]string, 0, len(visited))
	for n := range visited {
		nodes = append(nodes, n)
	}
	slices.Sort(nodes)
	for _, u := range g.Unresolved {
		if visited[u.File] {
			return nil, nil, fmt.Sprintf("closure contains unresolved %s import in %s", u.Class, u.File)
		}
		if u.ScopeTier == model.TierFull {
			return nil, nil, fmt.Sprintf("graph contains repo-wide unresolved %s import in %s", u.Class, u.File)
		}
		if u.ScopeTier != model.TierNone {
			for _, n := range nodes {
				if !strings.HasPrefix(n, "<") && eco.Within(n, u.ScopeDir) {
					return nil, nil, fmt.Sprintf("unresolved %s import in %s covers closure scope %q", u.Class, u.File, u.ScopeDir)
				}
			}
		}
	}
	slices.SortFunc(edges, func(a, b model.Edge) int {
		if c := strings.Compare(a.From, b.From); c != 0 {
			return c
		}
		if c := strings.Compare(a.To, b.To); c != 0 {
			return c
		}
		return strings.Compare(string(a.Kind), string(b.Kind))
	})
	return nodes, edges, ""
}

// BadPatterns returns the glob edges that fail to compile.
func (g *Graph) BadPatterns() []model.Edge { return g.badPattern }

// IsNode: something depends on p (a direct incoming edge or via a glob), or p has a role in an ecosystem.
func (g *Graph) IsNode(p string) bool {
	if _, ok := g.roles[p]; ok {
		return true
	}
	return g.HasDependents(p)
}

// HasDependents: p has an incoming edge (direct or glob). A symlink edge counts only when its alias (the path that reads p through a
// link) is itself a test or has dependents: an alias nobody uses does not make p used.
func (g *Graph) HasDependents(p string) bool { return g.hasDependents(p, map[string]bool{p: true}) }

// HasNonContractDependents reports whether p has an incoming edge (direct or glob) other than EdgeContract.
func (g *Graph) HasNonContractDependents(p string) bool {
	return g.hasNonContractDependents(p, map[string]bool{p: true})
}

// HasNonTestOwner reports whether p has a non-contract build/module/source owner edge (as opposed to a test
// fixture reader edge from a RoleTest file or a test unit node in testNodes).
func (g *Graph) HasNonTestOwner(p string, testNodes map[string]bool) bool {
	return g.hasNonTestOwner(p, testNodes, map[string]bool{p: true})
}

func (g *Graph) hasNonTestOwner(p string, testNodes map[string]bool, seen map[string]bool) bool {
	isOwner := func(e model.Edge) bool {
		if e.Kind == model.EdgeContract {
			return false
		}
		if e.Kind == model.EdgeImplicit {
			// Ecosystem-owned directory/module/package implicit edge (e.g. <maven:core>, <golib:m/schema>).
			return true
		}
		return g.roles[e.From] != model.RoleTest && !testNodes[e.From]
	}
	for _, e := range g.rev[p] {
		if e.Kind == model.EdgeContract {
			continue
		}
		if e.Kind == model.EdgeSymlink {
			if seen[e.From] {
				continue
			}
			seen[e.From] = true
			if g.hasNonTestOwner(e.From, testNodes, seen) {
				return true
			}
			continue
		}
		if isOwner(e) {
			return true
		}
	}
	found := false
	g.candidates(p, func(pe patternEdge) bool {
		if pe.edge.From != p && pe.pat.Match(p) && isOwner(pe.edge) {
			found = true
			return false
		}
		return true
	})
	return found
}

func (g *Graph) hasNonContractDependents(p string, seen map[string]bool) bool {
	for _, e := range g.rev[p] {
		if e.Kind == model.EdgeContract {
			continue
		}
		if e.Kind != model.EdgeSymlink {
			return true
		}
		if seen[e.From] {
			continue
		}
		seen[e.From] = true
		if g.roles[e.From] == model.RoleTest || g.hasNonContractDependents(e.From, seen) {
			return true
		}
	}
	found := false
	g.candidates(p, func(pe patternEdge) bool {
		if pe.edge.Kind != model.EdgeContract && pe.edge.From != p && pe.pat.Match(p) {
			found = true
			return false
		}
		return true
	})
	return found
}

func (g *Graph) hasDependents(p string, seen map[string]bool) bool {
	for _, e := range g.rev[p] {
		if e.Kind != model.EdgeSymlink {
			return true
		}
		if seen[e.From] {
			continue
		}
		seen[e.From] = true
		if g.roles[e.From] == model.RoleTest || g.hasDependents(e.From, seen) {
			return true
		}
	}
	found := false
	g.candidates(p, func(pe patternEdge) bool {
		if pe.edge.From != p && pe.pat.Match(p) {
			found = true
			return false
		}
		return true
	})
	return found
}

// Referenced: something refers to p by more than ownership. Every incoming edge counts (an import, embed, include, path literal,
// glob...) except an implicit edge from a virtual node (a Go module or package, a Cargo package, a Maven module, an MSBuild
// project owning the files under its directory).
func (g *Graph) Referenced(p string) bool {
	for _, e := range g.rev[p] {
		if e.Kind != model.EdgeImplicit || !strings.HasPrefix(e.From, "<") {
			return true
		}
	}
	found := false
	g.candidates(p, func(pe patternEdge) bool {
		if pe.edge.From != p && pe.pat.Match(p) {
			found = true
			return false
		}
		return true
	})
	return found
}

// ReadAsData reports whether any incoming edge (direct or pattern) treats p as raw text, fixture data,
// embedded content, or a raw/loader query import (EdgeFixtureData, EdgeInclude, EdgePattern such as Go
// //go:embed or fixture directories, or Vite/webpack ?raw / loader! imports). Such files must never be
// skipped by the semantic no-op filter because callers may inspect their exact bytes or comments.
func (g *Graph) ReadAsData(p string) bool {
	for _, e := range g.rev[p] {
		switch e.Kind {
		case model.EdgeFixtureData, model.EdgeInclude:
			return true
		case model.EdgeImport, model.EdgeReExport, model.EdgeTypeOnly:
			if strings.ContainsAny(e.Spec, "?!") {
				return true
			}
		}
	}
	found := false
	g.candidates(p, func(pe patternEdge) bool {
		if pe.edge.From != p && pe.pat.Match(p) {
			found = true
			return false
		}
		return true
	})
	return found
}

// IsBuildScript reports whether p is a Cargo build script or a module belonging to one.
func (g *Graph) IsBuildScript(p string) bool {
	for _, e := range g.rev[p] {
		if e.Kind == model.EdgeImplicit && (e.Spec == "build script" || e.Spec == "build script module") {
			return true
		}
	}
	return false
}

// Aliases returns the paths that read p through a symbolic link (the sources of the symlink edges to p), sorted.
func (g *Graph) Aliases(p string) []string {
	var out []string
	for _, e := range g.rev[p] {
		if e.Kind == model.EdgeSymlink {
			out = append(out, e.From)
		}
	}
	return out
}

// candidates calls f with every pattern that could match p: those whose static prefix is "" or an ancestor directory of p
// (a glob only matches paths under its static prefix). f returns false to stop.
func (g *Graph) candidates(p string, f func(patternEdge) bool) {
	if len(g.byPrefix) == 0 {
		return
	}
	for d := p; ; {
		i := strings.LastIndexByte(d, '/')
		if i < 0 {
			d = ""
		} else {
			d = d[:i]
		}
		for _, idx := range g.byPrefix[d] {
			if !f(g.patterns[idx]) {
				return
			}
		}
		if d == "" {
			return
		}
	}
}

// Step is one step on the backward path: a file reached through Edge from file Via (empty Via: a seed).
type Step struct {
	Via    string
	Edge   model.Edge
	Seed   bool
	Reason string // the seed's reason (changed, unresolved...)
	Dist   int    // shortest BFS edge distance from a seed (0 for seeds)
}

// Reach is the set of files reached when walking backwards.
type Reach map[string]Step

// Seed is the starting point of the backward walk.
type Seed struct {
	Path   string
	Reason string
}

// EdgeKey identifies one directed edge in the graph (From depends on To, of Kind).
type EdgeKey struct {
	From, To string
	Kind     model.EdgeKind
}

// Incoming returns the direct reverse edges pointing to target to (edges with Edge.To == to), sorted.
// Callers must not mutate the returned slice.
func (g *Graph) Incoming(to string) []model.Edge { return g.rev[to] }

// Walk walks backwards from seeds over every edge kind with no depth limit. The traversal order is deterministic (BFS in seed order,
// edges sorted).
func (g *Graph) Walk(seeds []Seed) Reach {
	return g.WalkSkipping(seeds, nil)
}

// WalkSkipping walks backwards from seeds like Walk, skipping any direct edge present in skip.
// Pattern edges and all other direct edges are traversed normally.
func (g *Graph) WalkSkipping(seeds []Seed, skip map[EdgeKey]bool) Reach {
	r := Reach{}
	queue := make([]string, 0, len(seeds))
	for _, s := range seeds {
		if _, ok := r[s.Path]; ok {
			continue
		}
		r[s.Path] = Step{Seed: true, Reason: s.Reason}
		queue = append(queue, s.Path)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		curStep := r[cur]
		for _, e := range g.rev[cur] {
			if len(skip) > 0 && skip[EdgeKey{From: e.From, To: e.To, Kind: e.Kind}] {
				continue
			}
			if _, ok := r[e.From]; ok {
				continue
			}
			r[e.From] = Step{Via: cur, Edge: e, Dist: curStep.Dist + 1}
			queue = append(queue, e.From)
		}
		g.candidates(cur, func(pe patternEdge) bool {
			if pe.edge.From == cur {
				return true
			}
			if _, ok := r[pe.edge.From]; ok {
				return true
			}
			if !pe.pat.Match(cur) {
				return true
			}
			r[pe.edge.From] = Step{Via: cur, Edge: pe.edge, Dist: curStep.Dist + 1}
			queue = append(queue, pe.edge.From)
			return true
		})
	}
	return r
}

// WalkTainted walks backwards from seeds like Walk and returns the files reached through at least one edge that plain rejects
// (a path from a seed whose every edge is plain does not count). Dynamic layers use it to find the units the static graph
// reaches through an edge their records cannot judge (a fixture read, a program a test builds).
func (g *Graph) WalkTainted(seeds []string, plain func(model.Edge) bool) map[string]bool {
	type state struct {
		p       string
		tainted bool
	}
	seen := map[state]bool{}
	var queue []state
	push := func(s state) {
		if !seen[s] {
			seen[s] = true
			queue = append(queue, s)
		}
	}
	for _, s := range seeds {
		push(state{s, false})
	}
	out := map[string]bool{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.tainted {
			out[cur.p] = true
		}
		for _, e := range g.rev[cur.p] {
			push(state{e.From, cur.tainted || !plain(e)})
		}
		g.candidates(cur.p, func(pe patternEdge) bool {
			if pe.edge.From != cur.p && pe.pat.Match(cur.p) {
				push(state{pe.edge.From, cur.tainted || !plain(pe.edge)})
			}
			return true
		})
	}
	return out
}

// Chain returns the reason chain from p back to the seed: "p ← a (import) ← b (changed)".
func (r Reach) Chain(p string) []string {
	var out []string
	for i := 0; i < 1000; i++ {
		s, ok := r[p]
		if !ok {
			break
		}
		if s.Seed {
			out = append(out, p+" ("+s.Reason+")")
			break
		}
		out = append(out, p+" --"+string(s.Edge.Kind)+"-> "+s.Via)
		p = s.Via
	}
	return out
}

// DirectDependents returns the distinct nodes that have a direct or pattern reverse edge to p (excluding p itself), sorted.
func (g *Graph) DirectDependents(p string) []string {
	var out []string
	seen := map[string]bool{p: true}
	for _, e := range g.rev[p] {
		if !seen[e.From] {
			seen[e.From] = true
			out = append(out, e.From)
		}
	}
	g.candidates(p, func(pe patternEdge) bool {
		if !seen[pe.edge.From] && pe.pat.Match(p) {
			seen[pe.edge.From] = true
			out = append(out, pe.edge.From)
		}
		return true
	})
	slices.Sort(out)
	return out
}

// SemanticDists computes the shortest semantic hop distance backwards from seeds via 0-1 BFS:
// ownership/alias glue edges (EdgeImplicit, EdgeSymlink) cost 0 hops and real dependency edges cost 1 hop.
func (g *Graph) SemanticDists(seeds []string) map[string]int {
	dist := make(map[string]int, len(seeds)*4)
	if len(seeds) == 0 {
		return dist
	}
	// Two-slice deque: front grows backwards (pushed at end of head, popped from end of head), back is tail.
	var head, tail []string
	for _, s := range seeds {
		if _, ok := dist[s]; ok {
			continue
		}
		dist[s] = 0
		tail = append(tail, s)
	}
	popFront := func() (string, bool) {
		if len(head) > 0 {
			v := head[len(head)-1]
			head = head[:len(head)-1]
			return v, true
		}
		if len(tail) > 0 {
			v := tail[0]
			tail = tail[1:]
			return v, true
		}
		return "", false
	}
	relax := func(from string, baseDist, cost int) {
		nd := baseDist + cost
		if old, ok := dist[from]; ok && old <= nd {
			return
		}
		dist[from] = nd
		if cost == 0 {
			head = append(head, from)
		} else {
			tail = append(tail, from)
		}
	}
	for {
		cur, ok := popFront()
		if !ok {
			break
		}
		d := dist[cur]
		for _, e := range g.rev[cur] {
			cost := 1
			if e.Kind == model.EdgeImplicit || e.Kind == model.EdgeSymlink {
				cost = 0
			}
			relax(e.From, d, cost)
		}
		g.candidates(cur, func(pe patternEdge) bool {
			if pe.edge.From != cur && pe.pat.Match(cur) {
				relax(pe.edge.From, d, 1)
			}
			return true
		})
	}
	return dist
}
