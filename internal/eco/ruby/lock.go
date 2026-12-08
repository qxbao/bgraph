package ruby

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/lockfile"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/tree"
)

func readLock(t tree.Tree, p string) (*lockfile.Graph, error) {
	if t == nil || !t.Has(p) {
		return nil, fmt.Errorf("lockfile absent")
	}
	b, err := t.Read(p)
	if err != nil {
		return nil, err
	}
	return lockfile.ParseGemfile(path.Dir(p), b)
}

// classifyLock compares Gemfile.lock / gems.locked at level L1 (docs/lockfiles.md).
//
// Global sections (PLATFORMS, RUBY VERSION, BUNDLED WITH) and parse errors fall back to L0 at dir.
// When only specific PATH subprojects (engines/gems) change closure and the root shared DEPENDENCIES closure
// is unchanged, only the changed subprojects (with their files seeded for cross-project feature importers) and
// exact root tests (Exact: true) are widened — leaving independent sibling engines untouched.
func (e *Eco) classifyLock(p string, base, head tree.Tree, a *eco.Analysis) []model.Widening {
	dir := path.Dir(p)
	l0 := func(detail string) []model.Widening {
		return []model.Widening{w(model.ReasonLockChanged, p, dir, "Bundler lockfile at level L0 ("+detail+")")}
	}
	if e.rules.LockLevel() == rules.LockL0 {
		return l0("bgraph.toml [lockfile] level")
	}
	bg, err := readLock(base, p)
	if err != nil {
		return l0("base: " + err.Error())
	}
	hg, err := readLock(head, p)
	if err != nil {
		return l0("head: " + err.Error())
	}
	d, err := lockfile.Compare(bg, hg)
	if err != nil {
		return l0(err.Error())
	}
	changed := d.ChangedProjects()
	if len(changed) == 0 {
		return nil
	}
	names := d.ChangedNames()
	if len(names) > 8 {
		names = append(slices.Clone(names[:8]), "...")
	}
	changedNames := strings.Join(names, ", ")
	if changedNames == "" {
		changedNames = "none (edges only)"
	}

	// If shared root dependencies (outside local PATH subprojects) changed, widen every Ruby project under dir.
	if lockfile.GemfileSharedRootChanged(d, dir) {
		wd := w(model.ReasonLockChanged, p, dir, "dependency closure of root Gemfile changed (L1); changed gems: "+changedNames)
		wd.Seeds = rubyProjectSeeds(a, dir, false)
		return []model.Widening{wd}
	}

	var out []model.Widening
	for _, pr := range changed {
		exact := pr == dir
		detail := "dependency closure changed (L1); changed gems: " + changedNames
		if exact {
			detail = "root Gemfile depends on changed path gem (L1); changed gems: " + changedNames
		}
		wd := w(model.ReasonLockChanged, p, pr, detail)
		wd.Exact = exact
		wd.Seeds = rubyProjectSeeds(a, pr, exact)
		out = append(out, wd)
	}
	return out
}

func rubyProjectSeeds(a *eco.Analysis, dir string, exact bool) []string {
	if a == nil {
		return nil
	}
	var seeds []string
	for f, r := range a.Roles {
		if r != model.RoleSource && r != model.RoleTest && r != model.RoleConfig && r != model.RoleData {
			continue
		}
		if exact {
			if pd, ok := projectOf(a, f); ok && pd == dir {
				seeds = append(seeds, f)
			}
		} else if eco.Within(f, dir) {
			seeds = append(seeds, f)
		}
	}
	slices.Sort(seeds)
	return seeds
}
