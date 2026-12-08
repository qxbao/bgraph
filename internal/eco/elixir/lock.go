package elixir

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/lockfile"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/tree"
)

// classifyLock compares mix.lock at level L1 (docs/lockfiles.md).
//
// Each owning Mix project (and every umbrella child and transitive in_umbrella/path project) is attached as a
// project node onto the Hex/Git lockfile graph. When only one umbrella child's dependency closure changes (and
// root-level umbrella deps are unchanged), only that child and its dependents are widened — unrelated sibling
// apps in the umbrella are skipped. Parse errors, opaque mix.exs manifests, and git dependencies with changed
// lockfiles fail closed cleanly.
func (e *Eco) classifyLock(f string, base, head tree.Tree, sides []*repo) ([]model.Widening, bool) {
	claimed := false
	for _, r := range sides {
		if r != nil && len(r.lockOwners[f]) > 0 {
			claimed = true
			break
		}
	}
	if !claimed {
		return nil, false
	}

	widenL0 := func(detail string) []model.Widening {
		s := newScopes(sides)
		for _, r := range sides {
			if r == nil {
				continue
			}
			for _, owner := range r.lockOwners[f] {
				s.addWithUmbrella(owner)
				if p := r.projs[owner]; p != nil && p.opaque != "" {
					s.tree[owner] = true
				}
			}
		}
		s.dependents()
		return s.widenings(model.ReasonLockChanged, f, detail)
	}

	if e.rules.LockLevel() == rules.LockL0 {
		return widenL0("mix.lock at level L0 (bgraph.toml [lockfile] level)"), true
	}
	if base == nil || head == nil || !base.Has(f) || !head.Has(f) {
		return widenL0("mix.lock at level L0 (lockfile added or removed)"), true
	}

	dir := path.Dir(f)
	bb, err := base.Read(f)
	if err != nil {
		return widenL0("mix.lock at level L0 (base: " + err.Error() + ")"), true
	}
	hb, err := head.Read(f)
	if err != nil {
		return widenL0("mix.lock at level L0 (head: " + err.Error() + ")"), true
	}
	bg, err := lockfile.ParseMix(dir, bb)
	if err != nil {
		return widenL0("mix.lock at level L0 (base: " + err.Error() + ")"), true
	}
	hg, err := lockfile.ParseMix(dir, hb)
	if err != nil {
		return widenL0("mix.lock at level L0 (head: " + err.Error() + ")"), true
	}

	rb, rh := sides[0], sides[1]
	if err := attachMixProjects(bg, rb, f); err != nil {
		return widenL0("mix.lock at level L0 (base: " + err.Error() + ")"), true
	}
	if err := attachMixProjects(hg, rh, f); err != nil {
		return widenL0("mix.lock at level L0 (head: " + err.Error() + ")"), true
	}

	d, err := lockfile.Compare(bg, hg)
	if err != nil {
		return widenL0("mix.lock at level L0 (" + err.Error() + ")"), true
	}

	// Git dependencies in mix.lock do not list their transitive Hex dependencies: if any locked package
	// changed, any project whose closure reaches a :git dependency must be treated as changed.
	if len(d.ChangedNames()) > 0 {
		for _, g := range []*lockfile.Graph{bg, hg} {
			for pd, id := range g.Projects {
				if d.Changed[pd] {
					continue
				}
				if reachesLocalPkg(g, id) {
					d.Changed[pd] = true
				}
			}
		}
	}

	changed := d.ChangedProjects()
	if len(changed) == 0 {
		return nil, true
	}

	isUmbrellaRoot := map[string]bool{}
	for _, r := range sides {
		if r == nil {
			continue
		}
		for root, children := range r.umbrellaOf {
			if len(children) > 0 {
				isUmbrellaRoot[root] = true
			}
		}
	}

	s := newScopes(sides)
	for _, pd := range changed {
		if isUmbrellaRoot[pd] {
			s.addWithUmbrella(pd)
		} else {
			s.exact[pd] = true
		}
	}
	s.dependents()

	names := d.ChangedNames()
	if len(names) > 8 {
		names = append(slices.Clone(names[:8]), "...")
	}
	changedNames := strings.Join(names, ", ")
	if changedNames == "" {
		changedNames = "none (edges only)"
	}
	return s.widenings(model.ReasonLockChanged, f, "dependency closure changed (L1); changed packages: "+changedNames), true
}

func attachMixProjects(g *lockfile.Graph, r *repo, lockPath string) error {
	if r == nil {
		return fmt.Errorf("no Mix projects")
	}
	owners := r.lockOwners[lockPath]
	if len(owners) == 0 {
		return fmt.Errorf("no owning mix.exs")
	}
	for _, owner := range owners {
		p := r.projs[owner]
		if p == nil || p.opaque != "" {
			return fmt.Errorf("owning mix.exs in %s is opaque", owner)
		}
	}

	// Collect all locked package node IDs before replacing the default root project node.
	var allLocked []string
	for id, n := range g.Nodes {
		if n != nil && n.Project == "" {
			allLocked = append(allLocked, id)
		}
	}
	slices.Sort(allLocked)

	defaultRootID := "mix-project:" + path.Dir(lockPath)
	delete(g.Nodes, defaultRootID)
	clear(g.Projects)

	// Discover every participating project: lock owners, their umbrella children, and transitive
	// in_umbrella / path dependencies so a local dep's locked Hex dependencies are in the consumer's closure.
	participating := map[string]bool{}
	var queue []string
	enqueue := func(pd string) {
		if !participating[pd] {
			participating[pd] = true
			queue = append(queue, pd)
		}
	}
	for _, owner := range owners {
		enqueue(owner)
		for _, child := range r.umbrellaOf[owner] {
			enqueue(child)
		}
	}
	for len(queue) > 0 {
		pd := queue[0]
		queue = queue[1:]
		p := r.projs[pd]
		if p == nil || p.opaque != "" {
			continue
		}
		for _, dep := range p.deps {
			if dep.inUmbrella && p.umbrellaRoot != "" {
				for _, sib := range r.appInUmb[p.umbrellaRoot][dep.name] {
					enqueue(sib)
				}
			} else if dep.path != "" {
				target := path.Clean(joinDir(pd, dep.path))
				if !outside(target) && r.projs[target] != nil {
					enqueue(target)
				}
			}
		}
	}

	dirs := sortedKeys(participating)
	for _, pd := range dirs {
		id := "mix-project:" + pd
		node := &lockfile.Node{
			ID:      id,
			Name:    pd,
			Ident:   "mix-project " + pd,
			Project: pd,
			Local:   true,
			Deps:    map[string]string{},
		}
		p := r.projs[pd]
		attachAll := func() {
			for _, pkgID := range allLocked {
				node.Deps["all:"+pkgID] = pkgID
			}
		}
		if p == nil || p.opaque != "" {
			attachAll()
		} else {
			unknownDep := false
			for _, dep := range p.deps {
				switch {
				case dep.inUmbrella:
					var sibs []string
					if p.umbrellaRoot != "" {
						sibs = r.appInUmb[p.umbrellaRoot][dep.name]
					}
					if len(sibs) == 0 {
						unknownDep = true
					} else {
						for _, sib := range sibs {
							node.Deps["umb:"+dep.name+":"+sib] = "mix-project:" + sib
						}
					}
				case dep.path != "":
					target := path.Clean(joinDir(pd, dep.path))
					if outside(target) || r.projs[target] == nil {
						unknownDep = true
					} else {
						node.Deps["path:"+dep.name+":"+target] = "mix-project:" + target
					}
				default:
					pkgID := "mix:" + dep.name
					if _, ok := g.Nodes[pkgID]; ok {
						node.Deps[dep.name] = pkgID
					} else {
						node.Deps[dep.name] = lockfile.MissingID(dep.name)
					}
				}
			}
			if unknownDep {
				attachAll()
			}
		}
		g.Nodes[id] = node
		g.Projects[pd] = id
	}
	return nil
}

func reachesLocalPkg(g *lockfile.Graph, projID string) bool {
	for _, id := range g.Packages(projID) {
		if n := g.Nodes[id]; n != nil && n.Local && n.Project == "" {
			return true
		}
	}
	return false
}
