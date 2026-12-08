// Package eco defines the interface of an ecosystem (node, python, rust...) towards the selector (docs/architecture.md).
//
// An ecosystem analyzes ONE tree (base or current) into an Analysis; the selector takes the union of the Analyses of both trees.
// It also classifies a changed file as its own manifest/config (widened by its own rules), based on both trees.
package eco

import (
	"context"
	"path"
	"strings"

	"github.com/qxbao/bgraph/internal/glob"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

// Project is a project of the ecosystem (package.json, crate, module...). Dir is the project root directory ("." is the repo root).
type Project struct {
	Eco  string `json:"eco"`
	Dir  string `json:"dir"`
	Name string `json:"name,omitempty"`
}

// Analysis is the result of analyzing one tree.
type Analysis struct {
	Projects   []Project
	Roles      map[string]model.Role // files claimed by this ecosystem (source, test, config, manifest, lock, data)
	Edges      []model.Edge          // From depends on To; when Kind=pattern, To is a glob evaluated on both trees
	Unresolved []model.Unresolved
	Tests      []model.TestUnit
	// Warnings do not change the scope (case_mismatch...); Path is the file containing the problem.
	Warnings []model.Widening
}

// Scanner returns the import scan result of a file, cached by content key.
type Scanner interface {
	Scan(t tree.Tree, p string) (model.ScanResult, error)
}

// Ecosystem is an ecosystem.
type Ecosystem interface {
	Name() string
	// Version changes when the analysis rules change (invalidates stored analysis snapshots).
	Version() string
	// Analyze analyzes tree t. A returned error makes the selector widen to full (internal_error); local errors should become Unresolved.
	Analyze(ctx context.Context, t tree.Tree, sc Scanner) (*Analysis, error)
	// ClassifyChange: is p (changed between base and head) a manifest/config/lockfile of this ecosystem? Returns the widenings and
	// true if the file was claimed. base may be nil (no base).
	ClassifyChange(p string, base, head tree.Tree, a *Analysis) ([]model.Widening, bool)
}

// NarrowInput is the per-change context passed to an Ecosystem implementing Narrower.
type NarrowInput struct {
	Path     string
	BaseTree tree.Tree
	HeadTree tree.Tree
	Base     *Analysis
	Head     *Analysis
	Scanner  Scanner
	// Incoming returns the direct reverse edges in the union graph pointing to node to (Edge.To == to).
	Incoming func(to string) []model.Edge
	// Unresolved is the union graph's unresolved import list.
	Unresolved []model.Unresolved
	// AlreadyReached reports nodes the precise walk from the changed files reaches whatever gets narrowed (nil: none known).
	// Narrowing only removes what the skipped ownership edge alone would reach, so when the owner node, or every dependent
	// the narrowing could prune, is already reached, an implementation returns NarrowResult{} before parsing anything:
	// the selection is the same either way.
	AlreadyReached func(node string) bool
}

// NarrowEdge identifies one direct edge (From depends on To, of Kind) to skip during the backward walk.
type NarrowEdge struct {
	From, To string
	Kind     model.EdgeKind
}

// NarrowSeed is an additional walk seed added when SkipEdge is narrowed.
type NarrowSeed struct {
	Path   string
	Reason string
}

// NarrowResult describes a fail-closed narrowing of one modified source file's graph propagation.
// Narrowed=false leaves the standard backward walk unchanged.
type NarrowResult struct {
	Narrowed bool
	// SkipEdge is the single direct ownership edge replaced by Seeds (other edges to Path, e.g. fixture_data or pattern, remain active).
	SkipEdge NarrowEdge
	// OwnUnit is the owning package's own test unit node (e.g. "<go:dir>"), if any, which always runs when present.
	OwnUnit string
	// Seeds are the exact nodes (OwnUnit and non-pruned direct dependents) seeded in place of traversing SkipEdge.
	Seeds []NarrowSeed
}

// Narrower is an optional interface an Ecosystem may implement to fail-closed narrow backward propagation of a modified source file.
// Implementations must fast-return NarrowResult{} in O(1) for non-eligible paths and return NarrowResult{} on any uncertainty.
type Narrower interface {
	NarrowChange(in NarrowInput) NarrowResult
}

// Within reports whether p lies inside directory dir (dir "." or "" contains everything).
func Within(p, dir string) bool {
	if dir == "" || dir == "." {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// Triggers reports whether the changed path p makes the unresolved import u fire: p lies within u.ScopeDir and, when u.TriggerGlobs is
// set, matches one of them.
func Triggers(u model.Unresolved, p string) bool {
	if !Within(p, u.ScopeDir) {
		return false
	}
	if len(u.TriggerGlobs) == 0 {
		return true
	}
	for _, g := range u.TriggerGlobs {
		if glob.Match(g, p) {
			return true
		}
	}
	return false
}

// TriggerMatcher evaluates Unresolved.TriggerGlobs while compiling each unique glob pattern once.
// Not safe for concurrent use; create one per selection.
type TriggerMatcher struct {
	pats map[string]*glob.Pattern // nil entry caches an invalid glob (never matches, matching glob.Match)
}

func (m *TriggerMatcher) match(pattern, p string) bool {
	if m.pats == nil {
		m.pats = map[string]*glob.Pattern{}
	}
	pat, ok := m.pats[pattern]
	if !ok {
		pat, _ = glob.Compile(pattern)
		m.pats[pattern] = pat
	}
	return pat != nil && pat.Match(p)
}

// Triggers reports whether the changed path p makes u fire (identical to Triggers(u, p), with compiled glob memoization).
func (m *TriggerMatcher) Triggers(u model.Unresolved, p string) bool {
	if !Within(p, u.ScopeDir) {
		return false
	}
	if len(u.TriggerGlobs) == 0 {
		return true
	}
	for _, g := range u.TriggerGlobs {
		if m.match(g, p) {
			return true
		}
	}
	return false
}

// NearestProject returns the deepest project containing p.
func NearestProject(projects []Project, p string) (Project, bool) {
	best, ok := Project{}, false
	for _, pr := range projects {
		if Within(p, pr.Dir) && (!ok || depth(pr.Dir) > depth(best.Dir)) {
			best, ok = pr, true
		}
	}
	return best, ok
}

func depth(dir string) int {
	if dir == "." || dir == "" {
		return 0
	}
	return strings.Count(path.Clean(dir), "/") + 1
}

// LinkAnalysis returns the edges that tie every alias of t (a path that reads another file through a symbolic link) to the file
// it reads (model.EdgeSymlink); nil when t has no alias. The selector and graph queries add it to the ecosystems' analyses, so
// that a change to a link's target reaches whatever depends on the link path, in every ecosystem.
func LinkAnalysis(t tree.Tree) *Analysis {
	al := tree.AliasesOf(t)
	if len(al) == 0 {
		return nil
	}
	a := &Analysis{Roles: map[string]model.Role{}}
	for from, to := range al {
		a.Edges = append(a.Edges, model.Edge{From: from, To: to, Kind: model.EdgeSymlink, Provenance: model.ProvScan})
	}
	return a
}
