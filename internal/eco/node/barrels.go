package node

import (
	"bytes"
	"maps"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/node/resolve"
	"github.com/qxbao/bgraph/internal/glob"
	"github.com/qxbao/bgraph/internal/model"
)

func barrelNode(file string) string { return "<node-barrel:" + file + ">" }

func isSideEffectsFalse(pi *pkgInfo) bool {
	if pi == nil || len(pi.SideEffects) == 0 {
		return false
	}
	return bytes.Equal(bytes.TrimSpace(pi.SideEffects), []byte("false"))
}

type rawReExport struct {
	exported string
	local    string
	target   string
	typeOnly bool
}

type rawBarrel struct {
	directTargets []string
	entries       []rawReExport
}

type resolvedBarrel struct {
	names               map[string][]string // exported name -> sorted unique targets (leaf + intermediate barrels)
	directTargets       []string            // sorted unique direct targets of this barrel
	allSideEffectsFalse bool                // barrel's package and all transitively re-exported leaves declare "sideEffects": false
}

// narrowBarrels separates proven pure JS/TS re-export barrels from edits to unrelated leaf modules,
// mirroring internal/eco/dart/exports.go:
//   - Every consumer keeps its direct edge to the barrel file itself, so editing the barrel always selects all consumers.
//   - The barrel's own outgoing re-export edges move onto a virtual hub `<node-barrel:file>` holding the full closure.
//   - Named consumers wire directly to the leaf files (and intermediate barrels) for their imported bindings ONLY when:
//     (a) it is a pure `import type` / `export type` binding (zero runtime execution), OR
//     (b) the barrel and every re-exported leaf belong to packages declaring `"sideEffects": false` (or `[precision] barrel_narrowing = true`).
//   - Any opaque consumer (`import * as`, side-effect `import`, `require`, dynamic `import()`, `jest.mock`/`vi.mock`,
//     `EdgePattern`, unknown binding name, or `Uncertain` file) wires to `<node-barrel:file>`, preserving full closure.
func (e *Eco) narrowBarrels(
	a *eco.Analysis,
	r *resolve.Resolver,
	pkgs map[string]*pkgInfo,
	projectOf func(string) string,
	isTest map[string]bool,
	jestMocks map[string]map[string][]string,
	brokenDirs []string,
	jsScans map[string]*model.JSScan,
	uncertainFiles map[string]bool,
) {
	if len(jsScans) == 0 {
		return
	}

	unresolvedFiles := make(map[string]bool, len(a.Unresolved))
	for _, u := range a.Unresolved {
		unresolvedFiles[u.File] = true
	}
	inBrokenDir := func(p string) bool {
		for _, d := range brokenDirs {
			if eco.Within(p, d) {
				return true
			}
		}
		return false
	}

	// 1. Identify candidate pure re-export barrels whose every re-export resolves cleanly to a single internal file.
	rawBarrels := map[string]*rawBarrel{}
	for _, f := range slices.Sorted(maps.Keys(jsScans)) {
		sc := jsScans[f]
		if !sc.PureBarrel || len(sc.ReExports) == 0 {
			continue
		}
		if uncertainFiles[f] || isTest[f] || a.Roles[f] != model.RoleSource || unresolvedFiles[f] {
			continue
		}
		if strings.Contains("/"+f, "/__mocks__/") || inBrokenDir(f) {
			continue
		}
		proj := projectOf(f)
		mocks := jestMocks[proj]
		rb := &rawBarrel{}
		valid := true
		seenTargets := map[string]bool{}
		for _, re := range sc.ReExports {
			if strings.ContainsAny(re.Spec, "?!") {
				valid = false
				break
			}
			if isBareSpec(re.Spec) && len(mocks[re.Spec]) > 0 {
				valid = false
				break
			}
			res := r.Resolve(f, re.Spec)
			if res.Class != resolve.ClassInternal || len(res.Files) != 1 || res.AlsoGenerated {
				valid = false
				break
			}
			tg := res.Files[0]
			if tg == f {
				valid = false
				break
			}
			if !seenTargets[tg] {
				seenTargets[tg] = true
				rb.directTargets = append(rb.directTargets, tg)
			}
			rb.entries = append(rb.entries, rawReExport{
				exported: re.Exported,
				local:    re.Local,
				target:   tg,
				typeOnly: re.TypeOnly,
			})
		}
		if valid && len(rb.entries) > 0 {
			slices.Sort(rb.directTargets)
			rawBarrels[f] = rb
		}
	}
	if len(rawBarrels) == 0 {
		return
	}

	// 2. Resolve transitive export maps across chained barrels with cycle guards.
	memo := map[string]*resolvedBarrel{}
	var resolveBarrel func(f string) *resolvedBarrel
	resolveBarrel = func(f string) *resolvedBarrel {
		if rb, visited := memo[f]; visited {
			return rb
		}
		memo[f] = nil // cycle guard: recursive cycle fails closed
		raw := rawBarrels[f]
		if raw == nil {
			return nil
		}
		sideOK := isSideEffectsFalse(pkgs[projectOf(f)])
		names := map[string][]string{}
		for _, ent := range raw.entries {
			if rawBarrels[ent.target] != nil {
				child := resolveBarrel(ent.target)
				if child == nil {
					return nil
				}
				childTargets := child.names[ent.local]
				if len(childTargets) == 0 {
					return nil // re-exporting an unknown binding from child barrel: fail closed
				}
				names[ent.exported] = append(names[ent.exported], ent.target)
				names[ent.exported] = append(names[ent.exported], childTargets...)
				sideOK = sideOK && child.allSideEffectsFalse
			} else {
				names[ent.exported] = append(names[ent.exported], ent.target)
				sideOK = sideOK && isSideEffectsFalse(pkgs[projectOf(ent.target)])
			}
		}
		for k, list := range names {
			slices.Sort(list)
			names[k] = slices.Compact(list)
		}
		rb := &resolvedBarrel{
			names:               names,
			directTargets:       raw.directTargets,
			allSideEffectsFalse: sideOK,
		}
		memo[f] = rb
		return rb
	}

	barrels := map[string]*resolvedBarrel{}
	for _, f := range slices.Sorted(maps.Keys(rawBarrels)) {
		if rb := resolveBarrel(f); rb != nil {
			barrels[f] = rb
		}
	}
	if len(barrels) == 0 {
		return
	}
	barrelFiles := slices.Sorted(maps.Keys(barrels))
	optInNarrow := e.Rules.BarrelNarrowing()

	// 3. Create `<node-barrel:file>` virtual hubs and link barrel chains between hubs.
	type edgeKey struct {
		from, to string
		kind     model.EdgeKind
	}
	added := map[edgeKey]bool{}
	var extra []model.Edge
	addEdge := func(from, to string, kind model.EdgeKind, spec string, line int) {
		k := edgeKey{from, to, kind}
		if added[k] {
			return
		}
		added[k] = true
		extra = append(extra, model.Edge{From: from, To: to, Kind: kind, Line: line, Spec: spec, Provenance: model.ProvScan})
	}

	for _, f := range barrelFiles {
		hub := barrelNode(f)
		addEdge(hub, f, model.EdgeImplicit, "JS/TS export barrel", 0)
		for _, tg := range barrels[f].directTargets {
			if barrels[tg] != nil {
				addEdge(hub, barrelNode(tg), model.EdgeReExport, "JS/TS export barrel", 0)
			}
		}
	}

	// Index bindings by consumer file -> (spec, line) for O(1) lookup.
	type bindKey struct {
		spec string
		line int
	}
	consumerBindings := map[string]map[bindKey][]model.JSImportBinding{}
	getBindings := func(file, spec string, line int) []model.JSImportBinding {
		m, ok := consumerBindings[file]
		if !ok {
			sc := jsScans[file]
			if sc == nil {
				consumerBindings[file] = nil
				return nil
			}
			m = make(map[bindKey][]model.JSImportBinding, len(sc.Bindings))
			for _, bd := range sc.Bindings {
				bk := bindKey{bd.Spec, bd.Line}
				m[bk] = append(m[bk], bd)
			}
			consumerBindings[file] = m
		}
		if m == nil {
			return nil
		}
		return m[bindKey{spec, line}]
	}

	// 4. Rewrite barrel outgoing re-export edges onto their hubs and narrow/wire consumers.
	for i := range a.Edges {
		ed := a.Edges[i]
		// Outgoing re-export / type-only re-export edges of a pure barrel move to its hub.
		if barrels[ed.From] != nil {
			if ed.Kind == model.EdgeReExport || ed.Kind == model.EdgeTypeOnly {
				a.Edges[i].From = barrelNode(ed.From)
			}
			continue
		}
		// Any pattern edge matching a barrel fails closed onto its hub.
		if ed.Kind == model.EdgePattern {
			pat, err := glob.Compile(ed.To)
			if err != nil {
				for _, f := range barrelFiles {
					addEdge(ed.From, barrelNode(f), model.EdgeReExport, ed.Spec, ed.Line)
				}
				continue
			}
			for _, f := range barrelFiles {
				if pat.Match(f) {
					addEdge(ed.From, barrelNode(f), model.EdgeReExport, ed.Spec, ed.Line)
				}
			}
			continue
		}
		rb := barrels[ed.To]
		if rb == nil {
			continue
		}
		// Consumer edge targeting barrel `ed.To`: keep `ed` itself (editing barrel selects consumer),
		// and either narrow to imported leaf targets or fail closed to `<node-barrel:ed.To>`.
		runtimeNarrow := rb.allSideEffectsFalse || optInNarrow
		targets, narrowed := narrowTargetsForEdge(ed, rb, runtimeNarrow, uncertainFiles[ed.From], getBindings)
		if !narrowed {
			addEdge(ed.From, barrelNode(ed.To), model.EdgeReExport, ed.Spec, ed.Line)
			continue
		}
		for _, tg := range targets {
			addEdge(ed.From, tg, ed.Kind, ed.Spec, ed.Line)
		}
	}

	a.Edges = append(a.Edges, extra...)
}

func narrowTargetsForEdge(
	ed model.Edge,
	rb *resolvedBarrel,
	runtimeNarrow bool,
	consumerUncertain bool,
	getBindings func(file, spec string, line int) []model.JSImportBinding,
) ([]string, bool) {
	if consumerUncertain {
		return nil, false
	}
	if ed.Kind != model.EdgeImport && ed.Kind != model.EdgeTypeOnly && ed.Kind != model.EdgeReExport {
		return nil, false
	}
	if strings.ContainsAny(ed.Spec, "?!") {
		return nil, false
	}
	bds := getBindings(ed.From, ed.Spec, ed.Line)
	if len(bds) == 0 {
		return nil, false
	}
	var targets []string
	for _, bd := range bds {
		if bd.Opaque || len(bd.Names) == 0 {
			return nil, false
		}
		if !runtimeNarrow {
			// Without "sideEffects": false (or explicit opt-in), only pure `import type` / `export type` narrows.
			if ed.Kind != model.EdgeTypeOnly || !bd.TypeOnly {
				return nil, false
			}
		}
		for _, name := range bd.Names {
			tgs := rb.names[name]
			if len(tgs) == 0 {
				return nil, false
			}
			targets = append(targets, tgs...)
		}
	}
	slices.Sort(targets)
	targets = slices.Compact(targets)
	return targets, len(targets) > 0
}
