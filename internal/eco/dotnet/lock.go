package dotnet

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

func isPackagesLock(base string) bool {
	l := strings.ToLower(base)
	return l == "packages.lock.json" || strings.HasSuffix(l, ".packages.lock.json")
}

func readNuGetLock(t tree.Tree, p string) (*lockfile.Graph, error) {
	if t == nil || !t.Has(p) {
		return nil, fmt.Errorf("lockfile absent")
	}
	b, err := t.Read(p)
	if err != nil {
		return nil, err
	}
	return lockfile.ParseNuGet(path.Dir(p), b)
}

// lockOwnerProjects returns the .NET project files in dir that lockfile p belongs to, and whether p is
// a project-specific "<ProjectName>.packages.lock.json" naming one specific project.
func lockOwnerProjects(p string, base, head tree.Tree) (projFiles []string, named bool) {
	dir := path.Dir(p)
	bname := path.Base(p)
	lower := strings.ToLower(bname)
	wantStem := ""
	if stem, ok := strings.CutSuffix(lower, ".packages.lock.json"); ok && stem != "" {
		wantStem = stem
		named = true
	}
	seen := map[string]bool{}
	for _, t := range []tree.Tree{head, base} {
		if t == nil {
			continue
		}
		for _, f := range t.Files() {
			if path.Dir(f) != dir || !IsProjectFile(f) || skipProject(f) || seen[f] {
				continue
			}
			if wantStem != "" {
				stem := strings.ToLower(strings.TrimSuffix(path.Base(f), path.Ext(f)))
				if stem != wantStem {
					continue
				}
			}
			seen[f] = true
			projFiles = append(projFiles, f)
		}
	}
	slices.Sort(projFiles)
	return projFiles, named
}

// classifyLock compares NuGet packages.lock.json / <Project>.packages.lock.json at level L1.
//
// When a project's resolved TFM dependency closure is unchanged (formatting, key order, requested-only edits),
// zero tests are selected. When the closure changes (or falls back to L0 on parse/version error), the owning
// project(s) and all transitive <ProjectReference> dependents (via Seeds) are selected.
func (e *Eco) classifyLock(p string, base, head tree.Tree, _ *eco.Analysis) []model.Widening {
	dir := path.Dir(p)
	projFiles, named := lockOwnerProjects(p, base, head)
	emit := func(detail string) []model.Widening {
		if len(projFiles) > 0 {
			seeds := make([]string, len(projFiles))
			for i, pf := range projFiles {
				seeds[i] = Node(pf)
			}
			if named {
				return []model.Widening{{
					Tier:   model.TierGraph,
					Reason: model.ReasonLockChanged,
					Path:   p,
					Scope:  dir,
					Eco:    Name,
					Exact:  true,
					Seeds:  seeds,
					Detail: detail,
				}}
			}
			return []model.Widening{{
				Tier:   model.TierModule,
				Reason: model.ReasonLockChanged,
				Path:   p,
				Scope:  dir,
				Eco:    Name,
				Exact:  true,
				Seeds:  seeds,
				Detail: detail,
			}}
		}
		return []model.Widening{{
			Tier:   model.TierModule,
			Reason: model.ReasonLockChanged,
			Path:   p,
			Scope:  dir,
			Eco:    Name,
			Detail: detail,
		}}
	}
	if e.rules.LockLevel() == rules.LockL0 {
		return emit("lockfile at level L0 (bgraph.toml [lockfile] level)")
	}
	bg, err := readNuGetLock(base, p)
	if err != nil {
		return emit("lockfile at level L0 (base: " + err.Error() + ")")
	}
	hg, err := readNuGetLock(head, p)
	if err != nil {
		return emit("lockfile at level L0 (head: " + err.Error() + ")")
	}
	d, err := lockfile.Compare(bg, hg)
	if err != nil {
		return emit("lockfile at level L0 (" + err.Error() + ")")
	}
	if !d.Changed[dir] {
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
	return emit("dependency closure changed (L1); changed packages: " + changedNames)
}
