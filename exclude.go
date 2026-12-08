package bgraph

import (
	"context"
	"sync"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/tree"
)

// excludeEco wraps an ecosystem for bgraph.toml [index] exclude (docs/configuration.md): the ecosystem analyzes a view of the tree
// whose file list omits the excluded files, so it finds no project, test, runner config or import in them, while lookups (Has, Read,
// IsDir) still see them, so imports of analyzed files resolve to them as plain leaf files. What an ecosystem still reports about an
// excluded file (an unresolved import, a test unit made only of excluded files) is dropped.
type excludeEco struct {
	eco.Ecosystem
	rf    *rules.File
	views *views
}

// views keeps one filtered view per underlying tree, so that ecosystems caching per tree (module layouts...) see a stable identity in
// Analyze and ClassifyChange.
type views struct {
	mu sync.Mutex
	m  map[tree.Tree]tree.Tree
}

func (v *views) of(t tree.Tree, rf *rules.File) tree.Tree {
	if t == nil {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if w, ok := v.m[t]; ok {
		return w
	}
	if v.m == nil || len(v.m) >= 8 {
		v.m = map[tree.Tree]tree.Tree{}
	}
	w := excludedView(t, rf)
	v.m[t] = w
	return w
}

func (e excludeEco) ClassifyChange(p string, base, head tree.Tree, a *eco.Analysis) ([]model.Widening, bool) {
	return e.Ecosystem.ClassifyChange(p, e.views.of(base, e.rf), e.views.of(head, e.rf), a)
}

func (e excludeEco) NarrowChange(in eco.NarrowInput) eco.NarrowResult {
	n, ok := e.Ecosystem.(eco.Narrower)
	if !ok {
		return eco.NarrowResult{}
	}
	in.BaseTree = e.views.of(in.BaseTree, e.rf)
	in.HeadTree = e.views.of(in.HeadTree, e.rf)
	return n.NarrowChange(in)
}

func (e excludeEco) Analyze(ctx context.Context, t tree.Tree, sc eco.Scanner) (*eco.Analysis, error) {
	a, err := e.Ecosystem.Analyze(ctx, e.views.of(t, e.rf), sc)
	if err != nil || a == nil {
		return a, err
	}
	out := *a
	out.Unresolved = nil
	for _, u := range a.Unresolved {
		if !e.rf.Excluded(u.File) {
			out.Unresolved = append(out.Unresolved, u)
		}
	}
	out.Tests = nil
	for _, u := range a.Tests {
		keep := len(u.Files) == 0
		for _, f := range u.Files {
			if !e.rf.Excluded(f) {
				keep = true
				break
			}
		}
		if keep {
			out.Tests = append(out.Tests, u)
		}
	}
	out.Warnings = nil
	for _, w := range a.Warnings {
		if !e.rf.Excluded(w.Path) {
			out.Warnings = append(out.Warnings, w)
		}
	}
	return &out, nil
}

// withExclude wraps every ecosystem when rf excludes files.
func withExclude(es []eco.Ecosystem, rf *rules.File) []eco.Ecosystem {
	if !rf.HasExclude() {
		return es
	}
	out := make([]eco.Ecosystem, len(es))
	for i, e := range es {
		out[i] = excludeEco{Ecosystem: e, rf: rf, views: &views{}}
	}
	return out
}

// excludedView returns t without the files rf excludes in its file list (t itself when nothing is excluded).
func excludedView(t tree.Tree, rf *rules.File) tree.Tree {
	if !rf.HasExclude() {
		return t
	}
	return &filteredTree{Tree: t, files: withoutExcluded(t.Files(), rf)}
}

// withoutExcluded returns files minus those rf excludes.
func withoutExcluded(files []string, rf *rules.File) []string {
	if !rf.HasExclude() {
		return files
	}
	out := make([]string, 0, len(files))
	for _, f := range files {
		if !rf.Excluded(f) {
			out = append(out, f)
		}
	}
	return out
}

// filteredTree is a tree whose Files omits excluded files; every lookup goes to the underlying tree. It forwards the symbolic link
// view (tree.Linker) of the underlying tree.
type filteredTree struct {
	tree.Tree
	files []string
}

var _ tree.Linker = (*filteredTree)(nil)

func (t *filteredTree) Files() []string            { return t.files }
func (t *filteredTree) Links() []tree.Link         { return tree.LinksOf(t.Tree) }
func (t *filteredTree) Aliases() map[string]string { return tree.AliasesOf(t.Tree) }
