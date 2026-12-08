// Package lockfile reads lockfiles into a resolved dependency graph and compares the dependency closure of every project
// between two trees (docs/lockfiles.md, levels L1 and L2).
//
// Supported formats: pnpm-lock.yaml (lockfile versions 6.x and 9.0), package-lock.json (lockfileVersion 2 and 3, the
// "packages" section), Cargo.lock (version 3 and 4), uv.lock (version 1), poetry.lock (lock-version 1.x and 2.x),
// yarn.lock (v1 and Berry; see ParseFiles), bun.lock (text), Gemfile.lock / gems.locked, packages.lock.json (NuGet v1/v2),
// and mix.lock (Elixir Hex/Git).
// Anything else, or a file that does not parse, is an error: the caller stays at level L0.
//
// A graph has one node per installed package and one node per project (workspace member). The closure of a project is
// every node reachable from its project node, together with every resolved edge; two closures are equal when the same
// packages (by full lockfile content: version, integrity, source, resolution...) are reached through the same edges.
// The comparison is structural: it compares the reachable graph shape, not only the set of (package, edge) pairs, so
// two copies of one package (same lockfile entry) whose dependencies differ are told apart, as when npm swaps which
// nested copy is hoisted. Every closure equal under this comparison has the same Closure set, never the reverse.
// A project reached through a workspace link is part of the closure of its dependents, so a dependency change of a
// workspace package also changes the closure of every project that depends on it.
package lockfile

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
)

// Formats.
const (
	FormatPnpm  = "pnpm"
	FormatNpm   = "npm"
	FormatCargo = "cargo"
)

// Node is an installed package or a project.
type Node struct {
	ID   string
	Name string // package name as it is imported (npm: the node_modules folder name; cargo: the crate name)
	// Package and Version: the real package name (differs from Name for an npm alias) and its resolved version, for reports.
	Package, Version string
	// Ident is the node's full lockfile content in canonical form: any difference means a different installed package.
	Ident string
	// Deps maps a dependency name to the node it resolves to. An edge to a missing node points to MissingID(name).
	Deps map[string]string
	// Project is the repo-relative directory of the project when the node is a project node.
	Project string
	// Scripts: the package runs install scripts (npm hasInstallScript, pnpm requiresBuild) or, when unknown, true.
	Scripts bool
	// Peer: the package has peer dependencies (its resolution depends on its dependents).
	Peer bool
	// Bins: the executables the package installs (npm "bin"); "*" when it has some whose names are not recorded (pnpm hasBin).
	Bins []string
	// Local: a local (non-registry) package: a workspace link, a file: or path dependency.
	Local bool
}

// Graph is a parsed lockfile.
type Graph struct {
	Format  string
	Version string
	// Extra maps every top-level key of the file outside the per-package graph (resolution settings, ...) to its
	// canonical form. Two graphs whose Extra differ cannot be compared: level L0.
	Extra map[string]string
	// Patches maps a patch selector (pnpm patchedDependencies: "name@version" or "name") to the canonical form of its
	// entry (patch hash, path). A patch that changed, was added or was removed marks every package it selects as changed.
	Patches map[string]string
	Nodes   map[string]*Node
	// Projects maps a project directory (repo-relative, "." for the repo root) to its node ID.
	Projects map[string]string
	// ScriptsKnown: the format records which packages run install scripts (pnpm 9.0 does not).
	ScriptsKnown bool

	// closures memoizes the closure hashes on the first comparison. A Graph must not be modified (Nodes, Projects, a
	// node's Deps or Ident) after it has been compared, unless ResetClosures is called: comparisons would otherwise use
	// stale hashes and miss a change.
	closures atomic.Pointer[closureIndex]
}

// ResetClosures drops the memoized closure hashes, so the next comparison recomputes them. Call it after modifying a
// Graph that has already been compared.
func (g *Graph) ResetClosures() { g.closures.Store(nil) }

// MissingID is the node ID of a dependency the lockfile does not resolve (an optional or peer dependency not installed).
func MissingID(name string) string { return "<missing:" + name + ">" }

// Parse reads a lockfile by its base name. dir is the repo-relative directory of the lockfile.
func Parse(name, dir string, data []byte) (*Graph, error) {
	base := path.Base(name)
	switch base {
	case "pnpm-lock.yaml":
		return ParsePnpm(dir, data)
	case "package-lock.json", "npm-shrinkwrap.json":
		return ParseNpm(dir, data)
	case "Cargo.lock":
		return ParseCargo(dir, data)
	case "uv.lock":
		return ParseUv(dir, data)
	case "poetry.lock":
		return ParsePoetry(dir, data)
	case "yarn.lock", "bun.lock":
		return ParseFiles(name, dir, data, nil)
	case "Gemfile.lock", "gems.locked":
		return ParseGemfile(dir, data)
	case "mix.lock":
		return ParseMix(dir, data)
	}
	if isNuGetLockName(base) {
		return ParseNuGet(dir, data)
	}
	return nil, fmt.Errorf("unsupported lockfile %s", name)
}

// Supported reports whether Parse handles the lockfile base name.
func Supported(name string) bool {
	base := path.Base(name)
	switch base {
	case "pnpm-lock.yaml", "package-lock.json", "npm-shrinkwrap.json", "Cargo.lock", "uv.lock", "poetry.lock", "yarn.lock", "bun.lock",
		"Gemfile.lock", "gems.locked", "mix.lock":
		return true
	}
	return isNuGetLockName(base)
}

func isNuGetLockName(base string) bool {
	l := strings.ToLower(base)
	return l == "packages.lock.json" || strings.HasSuffix(l, ".packages.lock.json")
}

func (g *Graph) ident(id string) string {
	if n, ok := g.Nodes[id]; ok {
		return n.Ident
	}
	return id
}

// Closure returns the closure of the node id: one string per reached node ("N <ident>") and per resolved edge
// ("E <ident> <dep name> <dep ident>").
func (g *Graph) Closure(id string) map[string]bool {
	out := map[string]bool{}
	seen := map[string]bool{id: true}
	queue := []string{id}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		n, ok := g.Nodes[cur]
		if !ok {
			out["N "+cur] = true
			continue
		}
		out["N "+n.Ident] = true
		for name, to := range n.Deps {
			out["E "+n.Ident+" "+name+" "+g.ident(to)] = true
			if !seen[to] {
				seen[to] = true
				queue = append(queue, to)
			}
		}
	}
	return out
}

// Packages returns the IDs of every node reachable from id (id included).
func (g *Graph) Packages(id string) []string {
	seen := map[string]bool{id: true}
	queue := []string{id}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if n, ok := g.Nodes[cur]; ok {
			for _, to := range n.Deps {
				if !seen[to] {
					seen[to] = true
					queue = append(queue, to)
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type closureIndex struct {
	hashes map[string][32]byte
}

type sccEdge struct {
	from  string
	dep   string
	to    string
	child [32]byte
	ext   bool
}

func compareSCCEdge(a, b sccEdge) int {
	if c := strings.Compare(a.from, b.from); c != 0 {
		return c
	}
	if c := strings.Compare(a.dep, b.dep); c != 0 {
		return c
	}
	if c := strings.Compare(a.to, b.to); c != 0 {
		return c
	}
	if a.ext != b.ext {
		if !a.ext {
			return -1
		}
		return 1
	}
	return bytes.Compare(a.child[:], b.child[:])
}

func hashLeaf(ident string) [32]byte {
	h := sha256.New()
	var lenBuf [8]byte
	h.Write([]byte{1})
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(ident)))
	h.Write(lenBuf[:])
	_, _ = io.WriteString(h, ident)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func (g *Graph) closureIndex() *closureIndex {
	if idx := g.closures.Load(); idx != nil {
		return idx
	}
	idx := computeClosureIndex(g)
	if g.closures.CompareAndSwap(nil, idx) {
		return idx
	}
	return g.closures.Load()
}

// closureHash returns the memoized structural SHA-256 fingerprint of node id's transitive closure.
// Two closures with equal hashes always have equal Closure(id) sets.
func (g *Graph) closureHash(id string) [32]byte {
	if idx := g.closureIndex(); idx != nil {
		if h, ok := idx.hashes[id]; ok {
			return h
		}
	}
	return hashLeaf(id)
}

// computeClosureIndex computes structural closure hashes for every node of g in O(V + E log d) time
// using Tarjan's strongly connected components (which pop in reverse topological order).
func computeClosureIndex(g *Graph) *closureIndex {
	hashes := make(map[string][32]byte, len(g.Nodes))
	index := make(map[string]int, len(g.Nodes))
	low := make(map[string]int, len(g.Nodes))
	onStack := make(map[string]bool, len(g.Nodes))
	var stack []string
	nextIdx := 1

	h := sha256.New()
	var lenBuf [8]byte
	writeStr := func(s string) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(s)))
		h.Write(lenBuf[:])
		_, _ = io.WriteString(h, s)
	}
	hashOf := func(id string) [32]byte {
		if v, ok := hashes[id]; ok {
			return v
		}
		return hashLeaf(id)
	}

	var idents []string
	var edges []sccEdge

	hashComp := func(comp []string) [32]byte {
		h.Reset()
		if len(comp) == 1 {
			id := comp[0]
			n := g.Nodes[id]
			if n == nil {
				return hashLeaf(id)
			}
			h.Write([]byte{1})
			writeStr(n.Ident)
			if len(n.Deps) > 0 {
				edges = edges[:0]
				for dep, to := range n.Deps {
					if to == id {
						edges = append(edges, sccEdge{from: n.Ident, dep: dep, to: n.Ident})
					} else {
						edges = append(edges, sccEdge{from: n.Ident, dep: dep, to: g.ident(to), child: hashOf(to), ext: true})
					}
				}
				slices.SortFunc(edges, compareSCCEdge)
				for _, e := range edges {
					h.Write([]byte{2})
					writeStr(e.from)
					writeStr(e.dep)
					writeStr(e.to)
					if e.ext {
						h.Write([]byte{1})
						h.Write(e.child[:])
					} else {
						h.Write([]byte{0})
					}
				}
			}
			var sum [32]byte
			h.Sum(sum[:0])
			return sum
		}

		inComp := make(map[string]bool, len(comp))
		idents = idents[:0]
		edges = edges[:0]
		for _, id := range comp {
			inComp[id] = true
			if n := g.Nodes[id]; n != nil {
				idents = append(idents, n.Ident)
			} else {
				idents = append(idents, id)
			}
		}
		slices.Sort(idents)
		idents = slices.Compact(idents)
		for _, id := range comp {
			n := g.Nodes[id]
			if n == nil {
				continue
			}
			for dep, to := range n.Deps {
				if inComp[to] {
					edges = append(edges, sccEdge{from: n.Ident, dep: dep, to: g.ident(to)})
				} else {
					edges = append(edges, sccEdge{from: n.Ident, dep: dep, to: g.ident(to), child: hashOf(to), ext: true})
				}
			}
		}
		slices.SortFunc(edges, compareSCCEdge)
		edges = slices.Compact(edges)
		for _, ident := range idents {
			h.Write([]byte{1})
			writeStr(ident)
		}
		for _, e := range edges {
			h.Write([]byte{2})
			writeStr(e.from)
			writeStr(e.dep)
			writeStr(e.to)
			if e.ext {
				h.Write([]byte{1})
				h.Write(e.child[:])
			} else {
				h.Write([]byte{0})
			}
		}
		var sum [32]byte
		h.Sum(sum[:0])
		return sum
	}

	var strongConnect func(v string)
	strongConnect = func(v string) {
		index[v] = nextIdx
		low[v] = nextIdx
		nextIdx++
		stack = append(stack, v)
		onStack[v] = true

		if n := g.Nodes[v]; n != nil {
			for _, w := range n.Deps {
				if _, ok := g.Nodes[w]; !ok {
					continue
				}
				if index[w] == 0 {
					strongConnect(w)
					if low[w] < low[v] {
						low[v] = low[w]
					}
				} else if onStack[w] {
					if index[w] < low[v] {
						low[v] = index[w]
					}
				}
			}
		}

		if low[v] == index[v] {
			i := len(stack) - 1
			for stack[i] != v {
				onStack[stack[i]] = false
				i--
			}
			onStack[v] = false
			comp := stack[i:]
			sum := hashComp(comp)
			for _, id := range comp {
				hashes[id] = sum
			}
			stack = stack[:i]
		}
	}

	for id := range g.Nodes {
		if index[id] == 0 {
			strongConnect(id)
		}
	}
	return &closureIndex{hashes: hashes}
}

// Diff is the comparison of two graphs of the same lockfile.
type Diff struct {
	Base, Head *Graph
	// Changed: project directories (of either side) whose closure differs, or that exist on one side only.
	Changed map[string]bool
	// Names: names of the packages whose content differs between the sides (a node identity present on one side only).
	Names map[string]bool

	basePatched        map[string]bool // base node IDs selected by a changed patch
	headPatched        map[string]bool // head node IDs selected by a changed patch
	baseReachesPatched map[string]bool // base node IDs whose closure reaches basePatched
	headReachesPatched map[string]bool // head node IDs whose closure reaches headPatched
}

// IncomparableError is returned by Compare when two graphs cannot be compared (level L0).
type IncomparableError struct {
	// Reasons: short names of what prevents the comparison: "format", "version", the top-level keys outside the package
	// graph that changed, "patch selector".
	Reasons []string
	Msg     string
}

func (e *IncomparableError) Error() string { return e.Msg }

// ExtraChanged returns the sorted top-level keys outside the package graph whose content differs between the graphs.
func ExtraChanged(base, head *Graph) []string {
	var out []string
	for k, v := range base.Extra {
		if hv, ok := head.Extra[k]; !ok || hv != v {
			out = append(out, k)
		}
	}
	for k := range head.Extra {
		if _, ok := base.Extra[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Compare compares two graphs. It returns an *IncomparableError when they cannot be compared (different format, format
// version or Extra, or a changed patch whose packages cannot be identified).
func Compare(base, head *Graph) (*Diff, error) {
	if base.Format != head.Format {
		return nil, &IncomparableError{Reasons: []string{"format"}, Msg: fmt.Sprintf("lockfile format changed (%s → %s)", base.Format, head.Format)}
	}
	if base.Version != head.Version {
		return nil, &IncomparableError{Reasons: []string{"version"}, Msg: fmt.Sprintf("lockfile version changed (%s → %s)", base.Version, head.Version)}
	}
	if keys := ExtraChanged(base, head); len(keys) > 0 {
		return nil, &IncomparableError{Reasons: keys, Msg: "lockfile settings outside the package graph changed (" + strings.Join(keys, ", ") + ")"}
	}
	bp, hp, err := patchedNodes(base, head)
	if err != nil {
		return nil, err
	}
	d := &Diff{
		Base:               base,
		Head:               head,
		Changed:            map[string]bool{},
		Names:              map[string]bool{},
		basePatched:        bp,
		headPatched:        hp,
		baseReachesPatched: ancestorsOf(base, bp),
		headReachesPatched: ancestorsOf(head, hp),
	}
	dirs := map[string]bool{}
	for p := range base.Projects {
		dirs[p] = true
	}
	for p := range head.Projects {
		dirs[p] = true
	}
	for p := range dirs {
		bi, ok1 := base.Projects[p]
		hi, ok2 := head.Projects[p]
		if !ok1 || !ok2 || base.closureHash(bi) != head.closureHash(hi) || d.baseReachesPatched[bi] || d.headReachesPatched[hi] {
			d.Changed[p] = true
		}
	}
	for _, m := range []struct {
		g   *Graph
		ids map[string]bool
	}{{base, bp}, {head, hp}} {
		for id := range m.ids {
			d.Names[m.g.Nodes[id].Name] = true
		}
	}
	bid, hid := map[string]bool{}, map[string]bool{}
	for _, n := range base.Nodes {
		bid[n.Ident] = true
	}
	for _, n := range head.Nodes {
		hid[n.Ident] = true
	}
	for _, n := range base.Nodes {
		if !hid[n.Ident] && n.Project == "" {
			d.Names[n.Name] = true
		}
	}
	for _, n := range head.Nodes {
		if !bid[n.Ident] && n.Project == "" {
			d.Names[n.Name] = true
		}
	}
	return d, nil
}

// reExactVersion matches an exact semver version (no range).
var reExactVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)

// patchedNodes returns, on each side, the package nodes selected by a patch whose entry differs between the sides
// (changed, added or removed). A selector is "name" (every version) or "name@version"; a range, or a changed patch
// that selects no package on either side, cannot be resolved: the graphs are not comparable.
func patchedNodes(base, head *Graph) (bp, hp map[string]bool, err error) {
	bp, hp = map[string]bool{}, map[string]bool{}
	sels := map[string]bool{}
	for k, v := range base.Patches {
		if hv, ok := head.Patches[k]; !ok || hv != v {
			sels[k] = true
		}
	}
	for k := range head.Patches {
		if _, ok := base.Patches[k]; !ok {
			sels[k] = true
		}
	}
	for sel := range sels {
		name, ver := sel, ""
		if i := strings.LastIndexByte(sel, '@'); i > 0 {
			name, ver = sel[:i], sel[i+1:]
			if !reExactVersion.MatchString(ver) {
				return nil, nil, &IncomparableError{Reasons: []string{"patch selector"},
					Msg: fmt.Sprintf("changed patch %q does not name an exact version", sel)}
			}
		}
		found := false
		for _, m := range []struct {
			g   *Graph
			ids map[string]bool
		}{{base, bp}, {head, hp}} {
			for id, n := range m.g.Nodes {
				if n.Project == "" && n.Package == name && (ver == "" || n.Version == ver) {
					m.ids[id] = true
					found = true
				}
			}
		}
		if !found {
			return nil, nil, &IncomparableError{Reasons: []string{"patch selector"},
				Msg: fmt.Sprintf("changed patch %q selects no package of the lockfile", sel)}
		}
	}
	return bp, hp, nil
}

// ancestorsOf returns the set of node IDs in g whose closure reaches at least one node in targets.
func ancestorsOf(g *Graph, targets map[string]bool) map[string]bool {
	if len(targets) == 0 {
		return nil
	}
	rev := make(map[string][]string, len(g.Nodes))
	for from, n := range g.Nodes {
		if n == nil {
			continue
		}
		for _, to := range n.Deps {
			rev[to] = append(rev[to], from)
		}
	}
	seen := make(map[string]bool, len(targets))
	queue := make([]string, 0, len(targets))
	for id := range targets {
		if !seen[id] {
			seen[id] = true
			queue = append(queue, id)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, prev := range rev[cur] {
			if !seen[prev] {
				seen[prev] = true
				queue = append(queue, prev)
			}
		}
	}
	return seen
}

// ChangedProjects returns the sorted directories of the projects whose closure changed.
func (d *Diff) ChangedProjects() []string {
	out := make([]string, 0, len(d.Changed))
	for p := range d.Changed {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ChangedNames returns the sorted names of the packages whose content changed.
func (d *Diff) ChangedNames() []string {
	out := make([]string, 0, len(d.Names))
	for p := range d.Names {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Direct describes, for one project whose closure changed, which of its direct dependencies carry the change (level L2).
type Direct struct {
	// Deps: names of the direct dependencies whose own closure changed, added or removed.
	Deps []string
	// Risky: when not empty, the change cannot be narrowed to importers of Deps (level L2 falls back to L1) and says why.
	Risky string
	// Bins: executables installed by the packages that differ in the project's closure ("*": names not recorded); a script
	// that runs one is not an import.
	Bins []string
}

// DirectChanges computes the direct dependencies of project dir whose closure changed.
func (d *Diff) DirectChanges(dir string) Direct {
	bi, ok1 := d.Base.Projects[dir]
	hi, ok2 := d.Head.Projects[dir]
	if !ok1 || !ok2 {
		return Direct{Risky: "project added or removed in the lockfile"}
	}
	bn, hn := d.Base.Nodes[bi], d.Head.Nodes[hi]
	var out Direct
	names := map[string]bool{}
	for k := range bn.Deps {
		names[k] = true
	}
	for k := range hn.Deps {
		names[k] = true
	}
	for name := range names {
		bt, okb := bn.Deps[name]
		ht, okh := hn.Deps[name]
		if !okb || !okh {
			return Direct{Risky: fmt.Sprintf("direct dependency %q added or removed", name)}
		}
		if d.Base.ident(bt) == d.Head.ident(ht) && d.Base.closureHash(bt) == d.Head.closureHash(ht) &&
			!d.baseReachesPatched[bt] && !d.headReachesPatched[ht] {
			continue
		}
		for _, g := range []struct {
			g  *Graph
			id string
		}{{d.Base, bt}, {d.Head, ht}} {
			if n, ok := g.g.Nodes[g.id]; ok && (n.Local || n.Project != "") {
				return Direct{Risky: fmt.Sprintf("dependency %q is a local or workspace package", name)}
			}
		}
		out.Deps = append(out.Deps, name)
	}
	slices.Sort(out.Deps)
	// Every package that differs inside the project's closure: install scripts and peer dependencies cannot be narrowed.
	bc, hc := d.Base.Packages(bi), d.Head.Packages(hi)
	bIdent, hIdent := map[string]bool{}, map[string]bool{}
	for _, id := range bc {
		bIdent[d.Base.ident(id)] = true
	}
	for _, id := range hc {
		hIdent[d.Head.ident(id)] = true
	}
	bins := map[string]bool{}
	check := func(g *Graph, ids []string, other, patched map[string]bool) string {
		for _, id := range ids {
			n, ok := g.Nodes[id]
			if !ok || (other[n.Ident] && !patched[id]) {
				continue
			}
			for _, b := range n.Bins {
				bins[b] = true
			}
			switch {
			case n.Scripts && g.ScriptsKnown:
				return fmt.Sprintf("changed package %q runs install scripts", n.Name)
			case n.Scripts:
				return fmt.Sprintf("the lockfile format does not record install scripts (changed package %q)", n.Name)
			case n.Peer:
				return fmt.Sprintf("changed package %q has peer dependencies", n.Name)
			}
		}
		return ""
	}
	if r := check(d.Base, bc, hIdent, d.basePatched); r != "" {
		return Direct{Deps: out.Deps, Risky: r}
	}
	if r := check(d.Head, hc, bIdent, d.headPatched); r != "" {
		return Direct{Deps: out.Deps, Risky: r}
	}
	for b := range bins {
		out.Bins = append(out.Bins, b)
	}
	slices.Sort(out.Bins)
	return out
}

// canonMap returns the canonical form of every value of m.
func canonMap(m map[string]any) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = canon(v)
	}
	return out
}

// canon returns a canonical JSON form of v (map keys sorted by encoding/json).
func canon(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// join joins a lockfile-relative path to the lockfile directory; ok=false when the result leaves the repo.
func join(dir, rel string) (string, bool) {
	p := path.Join(dir, rel)
	if p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
		return p, false
	}
	return p, true
}

// ClosureChanged reports whether the closure of node bid in base differs from the closure of node hid in head.
// The comparison is structural (see the package comment): it reports a change whenever the Closure sets differ, and
// also when they are equal but two copies of one package swapped their dependencies. The hashes are memoized on the
// graphs; see Graph.ResetClosures.
func ClosureChanged(base, head *Graph, bid, hid string) bool {
	return base.closureHash(bid) != head.closureHash(hid)
}
