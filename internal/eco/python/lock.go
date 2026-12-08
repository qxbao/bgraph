package python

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

// l1Formats are the lockfiles whose closure passed the differential check against the package manager (docs/lockfiles.md);
// every other dependency file stays at level L0.
var l1Formats = map[string]bool{"uv.lock": true, "poetry.lock": true}

// pytestPluginDists are distributions known to register a pytest11 entry point although their name does not mention
// pytest: pytest loads every installed plugin in every run, imported or not.
var pytestPluginDists = map[string]bool{"pluggy": true, "iniconfig": true, "hypothesis": true, "anyio": true, "faker": true,
	"syrupy": true, "typeguard": true, "time-machine": true, "inline-snapshot": true, "logfire": true, "pyfakefs": true,
	"requests-mock": true, "respx": true, "xdoctest": true, "nbval": true, "teamcity-messages": true, "tavern": true,
	"schemathesis": true, "polyfactory": true, "mimesis": true, "jaxtyping": true}

// pluginCandidate reports whether the distribution (normalized name) may be a pytest plugin.
func pluginCandidate(name string) bool {
	return pytestPluginDists[name] || strings.Contains(name, "pytest")
}

// pluginClosure returns the names of the packages reachable from a package that may be a pytest plugin (the plugin and
// what it imports when pytest loads it).
func pluginClosure(g *lockfile.Graph) map[string]bool {
	out := map[string]bool{}
	for id, n := range g.Nodes {
		if n.Project != "" || !pluginCandidate(n.Name) {
			continue
		}
		for _, r := range g.Packages(id) {
			if m, ok := g.Nodes[r]; ok && m.Project == "" {
				out[m.Name] = true
			}
		}
	}
	return out
}

func readLock(t tree.Tree, p string) (*lockfile.Graph, error) {
	if t == nil || !t.Has(p) {
		return nil, fmt.Errorf("lockfile absent")
	}
	b, err := t.Read(p)
	if err != nil {
		return nil, err
	}
	return lockfile.Parse(p, path.Dir(p), b)
}

// pythonToolchainDists are runners, coverage tools, build backends, auto-instrumenters, .pth injectors,
// ambient runtime data packages (CA/tzdata), and plugin frameworks whose changes cannot be safely
// narrowed to direct Python import statements (L2 falls back to L1).
var pythonToolchainDists = map[string]bool{
	"autowrapt": true, "black": true, "celery": true, "certifi": true, "coverage": true,
	"ddtrace": true, "django": true, "editables": true, "eventlet": true, "flake8": true,
	"flit-core": true, "freezegun": true, "gevent": true, "hatchling": true, "isort": true,
	"maturin": true, "meson-python": true, "mypy": true, "newrelic": true, "nose": true,
	"nose2": true, "nox": true, "pdm-backend": true, "pip": true, "pip-system-certs": true,
	"poetry-core": true, "pyright": true, "pytest": true, "responses": true, "ruff": true,
	"scikit-build-core": true, "sentry-sdk": true, "setuptools": true, "sitecustomize": true,
	"tox": true, "truststore": true, "tzdata": true, "unittest2": true, "uvloop": true,
	"vcrpy": true, "virtualenv": true, "wheel": true, "wrapt": true,
}

var pythonToolchainPrefixes = []string{
	"celery-", "coverage-", "django-", "mypy-", "nox-", "opentelemetry-", "pytest-", "sphinx", "tox-",
}

func isPythonToolchain(name string) bool {
	if pythonToolchainDists[name] {
		return true
	}
	for _, pre := range pythonToolchainPrefixes {
		if strings.HasPrefix(name, pre) {
			return true
		}
	}
	return strings.HasSuffix(name, "-plugin") || strings.HasSuffix(name, "-plugins") ||
		strings.HasSuffix(name, "-hook") || strings.HasSuffix(name, "-hooks") ||
		strings.HasSuffix(name, "-pytest") || strings.Contains(name, "-instrumentation")
}

// classifyLock compares the resolved dependency closure of every project of the uv.lock or poetry.lock p (levels L1/L2,
// docs/lockfiles.md).
//
// L1: a lockfile project (uv: a workspace member or path dependency in the repo, and the lockfile's own directory; poetry:
// the lockfile's directory) whose closure changed → every test under its directory, and every file of it counts as
// changed so that importers in other projects follow. The lockfile's root project carries the dependency groups uv
// installs with every member: when its closure changes in a multi-project workspace, every project under the lockfile's
// directory is selected.
//
// L2 (opt-in, uv.lock only): narrows a pure-wheel (-none-any.whl) registry dependency bump within a project to the
// importers of its `<pyext:top>` external modules, strictly falling back to L1 for editable/path/git/sdist-only/native
// wheels, pytest plugins/hooks/toolchains, dynamic imports, config-mentioned packages, unexplained imports, or unknown
// distribution-to-import mappings.
//
// The environment is shared (one virtual environment per lockfile), so a package outside a project's closure can still
// reach its tests:
//   - pytest loads every installed plugin: a changed package that may be a pytest plugin (named after pytest, or a known
//     plugin distribution) or that such a package depends on selects every project under the lockfile's directory;
//   - an import no package of the project's closure (nor of the root's) provides by name may come from any package of the
//     environment: when packages changed, such a project is selected.
func (e *Eco) classifyLock(p string, base, head tree.Tree, a *eco.Analysis) []model.Widening {
	dir := path.Dir(p)
	l0 := func(detail string) []model.Widening {
		return []model.Widening{w(model.ReasonLockChanged, p, projectDir(a, p), "lockfile at level L0 ("+detail+")")}
	}
	level := e.rules.LockLevel()
	if level == rules.LockL0 {
		return l0("bgraph.toml [lockfile] level")
	}
	if a == nil {
		return l0("no analysis")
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
	type wid struct {
		detail string
		exact  bool
	}
	widen := map[string]wid{}
	narrow := map[string][]string{}
	covered := func(pd string) bool {
		for s, x := range widen {
			if (x.exact && s == pd) || (!x.exact && eco.Within(pd, s)) {
				return true
			}
		}
		return false
	}

	names := d.ChangedNames()
	// Check environment-wide pytest plugin guard first: a changed pytest plugin (or any of its dependencies)
	// affects every project in the shared virtualenv, preventing L2 narrowing.
	if len(names) > 0 {
		bp, hp := pluginClosure(bg), pluginClosure(hg)
		for _, n := range names {
			if bp[n] || hp[n] {
				widen[dir] = wid{detail: fmt.Sprintf("changed package %q may be (or be loaded by) a pytest plugin, which pytest loads in every test run of the lockfile's environment (L1)", n)}
				break
			}
		}
	}

	// Collect unexplained external imports across projects under dir before attempting L2.
	unexplained := map[string]string{}
	if len(names) > 0 && !covered(dir) {
		for _, pd := range e.unexplainedImports(a, dir, bg, hg) {
			unexplained[pd[0]] = pd[1]
		}
	}

	singleProject := len(bg.Projects) == 1 && len(hg.Projects) == 1 &&
		bg.Nodes[bg.Projects[dir]] != nil && hg.Nodes[hg.Projects[dir]] != nil &&
		bg.Nodes[bg.Projects[dir]].Package != "" && hg.Nodes[hg.Projects[dir]].Package != ""
	canL2 := level == rules.LockL2 && path.Base(p) == "uv.lock"
	mentions := pyRunnerConfigMentions(head, dir)

	for _, pr := range d.ChangedProjects() {
		if !eco.Within(pr, dir) {
			continue
		}
		if covered(pr) {
			continue
		}
		detail := "dependency closure changed (L1)"
		if pr == dir && !singleProject {
			detail = "dependency closure of the lockfile's root project changed: its dependency groups are installed with every project (L1)"
		}
		if canL2 {
			if pr == dir && !singleProject {
				detail += "; L2 not applicable: workspace root dependency groups are installed with every member"
			} else if mod := unexplained[pr]; mod != "" {
				detail += fmt.Sprintf("; L2 not applicable: imports %q which no package of its closure provides by name", mod)
			} else {
				seeds, why := pyL2Seeds(d, pr, dir, a, mentions)
				if why == "" {
					narrow[pr] = seeds
					continue
				}
				detail += "; L2 not applicable: " + why
			}
		}
		widen[pr] = wid{detail: detail}
	}

	if len(names) > 0 && !covered(dir) {
		pds := make([]string, 0, len(unexplained))
		for pd := range unexplained {
			pds = append(pds, pd)
		}
		slices.Sort(pds)
		for _, pd := range pds {
			if !covered(pd) {
				delete(narrow, pd)
				widen[pd] = wid{exact: true, detail: fmt.Sprintf("imports %q, which no package of its lockfile closure provides by name: "+
					"it may come from a changed package of the shared environment (L1)", unexplained[pd])}
			}
		}
	}

	shown := names
	if len(shown) > 8 {
		shown = append(slices.Clone(shown[:8]), "...")
	}
	changedNames := strings.Join(shown, ", ")
	if changedNames == "" {
		changedNames = "none (edges only)"
	}
	dirs := make([]string, 0, len(widen))
	for pr := range widen {
		dirs = append(dirs, pr)
	}
	slices.Sort(dirs)
	var out []model.Widening
	for _, pr := range dirs {
		x := widen[pr]
		wd := w(model.ReasonLockChanged, p, pr, x.detail+"; changed packages: "+changedNames)
		wd.Exact = x.exact
		for f, r := range a.Roles {
			if r != model.RoleSource && r != model.RoleTest && r != model.RoleConfig && r != model.RoleData {
				continue
			}
			if (x.exact && projectDir(a, f) == pr) || (!x.exact && eco.Within(f, pr)) {
				wd.Seeds = append(wd.Seeds, f)
			}
		}
		slices.Sort(wd.Seeds)
		out = append(out, wd)
	}
	var nd []string
	for pr := range narrow {
		if !covered(pr) {
			nd = append(nd, pr)
		}
	}
	slices.Sort(nd)
	for _, pr := range nd {
		var mods []string
		for _, s := range narrow[pr] {
			mods = append(mods, strings.TrimSuffix(strings.TrimPrefix(s, extPrefix), ">"))
		}
		out = append(out, model.Widening{
			Tier:   model.TierGraph,
			Reason: model.ReasonLockChanged,
			Path:   p,
			Scope:  pr,
			Eco:    Name,
			Detail: "dependency closure changed (L2): importers of " + strings.Join(mods, ", "),
			Seeds:  narrow[pr],
		})
	}
	return out
}

// pyL2Seeds returns the <pyext:top> virtual nodes whose importers are the only tests of project pr
// affected by a pure-wheel uv.lock change, or explains why L2 must fall back to L1.
func pyL2Seeds(d *lockfile.Diff, pr, lockDir string, a *eco.Analysis, mentions func(string) string) ([]string, string) {
	// Dynamic or uncertain imports within pr could load a changed distribution without a static <pyext:top> edge.
	for _, u := range a.Unresolved {
		if u.Class != model.UnresolvedDynamic && u.Class != model.UnresolvedUncertainScan {
			continue
		}
		pd := projectDir(a, u.File)
		if eco.Within(pd, lockDir) && lockProject(d.Head, pd, lockDir) == pr {
			return nil, fmt.Sprintf("%s has dynamic or uncertain imports (%s)", u.File, u.Spec)
		}
	}

	dc := d.DirectChanges(pr)
	if dc.Risky != "" {
		return nil, dc.Risky
	}
	if len(dc.Deps) == 0 {
		return nil, "no direct dependency carries the change"
	}

	bi, hi := d.Base.Projects[pr], d.Head.Projects[pr]
	bn, hn := d.Base.Nodes[bi], d.Head.Nodes[hi]
	var directDists []string
	seenDirect := map[string]bool{}
	for _, depKey := range dc.Deps {
		bt, ht := bn.Deps[depKey], hn.Deps[depKey]
		bNode, okB := d.Base.Nodes[bt]
		hNode, okH := d.Head.Nodes[ht]
		if !okB || !okH || bNode.Package == "" || hNode.Package == "" {
			return nil, fmt.Sprintf("cannot identify changed direct dependency %q", depKey)
		}
		if bNode.Local || hNode.Local {
			return nil, fmt.Sprintf("dependency %q is a non-registry/local package", bNode.Package)
		}
		for _, pkg := range []string{normDist(bNode.Package), normDist(hNode.Package)} {
			if pluginCandidate(pkg) || isPythonToolchain(pkg) {
				return nil, fmt.Sprintf("%q is a runner/plugin/hook/toolchain package (loaded without an import)", pkg)
			}
			if !seenDirect[pkg] {
				seenDirect[pkg] = true
				directDists = append(directDists, pkg)
			}
		}
	}
	slices.Sort(directDists)

	// Inspect every package that differs anywhere in pr's transitive closure.
	bc, hc := d.Base.Packages(bi), d.Head.Packages(hi)
	bIdent, hIdent := map[string]bool{}, map[string]bool{}
	for _, id := range bc {
		if n := d.Base.Nodes[id]; n != nil {
			bIdent[n.Ident] = true
		}
	}
	for _, id := range hc {
		if n := d.Head.Nodes[id]; n != nil {
			hIdent[n.Ident] = true
		}
	}
	closureChanged := map[string]bool{}
	checkClosure := func(g *lockfile.Graph, ids []string, other map[string]bool) string {
		for _, id := range ids {
			n := g.Nodes[id]
			if n == nil || n.Project != "" || other[n.Ident] {
				continue
			}
			if n.Local {
				return fmt.Sprintf("changed package %q is a non-registry/local dependency", n.Package)
			}
			dn := normDist(n.Package)
			if dn == "" {
				return "changed package has no distribution name"
			}
			if pluginCandidate(dn) || isPythonToolchain(dn) {
				return fmt.Sprintf("%q is a runner/plugin/hook/toolchain package (loaded without an import)", dn)
			}
			closureChanged[dn] = true
		}
		return ""
	}
	if why := checkClosure(d.Base, bc, hIdent); why != "" {
		return nil, why
	}
	if why := checkClosure(d.Head, hc, bIdent); why != "" {
		return nil, why
	}

	allChanged := map[string]bool{}
	for _, dist := range directDists {
		allChanged[dist] = true
	}
	for dist := range closureChanged {
		allChanged[dist] = true
	}
	allSorted := make([]string, 0, len(allChanged))
	for dist := range allChanged {
		allSorted = append(allSorted, dist)
	}
	slices.Sort(allSorted)
	for _, dist := range allSorted {
		if f := mentions(dist); f != "" {
			return nil, fmt.Sprintf("%q is named in runner config %s", dist, f)
		}
		if us := strings.ReplaceAll(dist, "-", "_"); us != dist {
			if f := mentions(us); f != "" {
				return nil, fmt.Sprintf("%q is named in runner config %s", dist, f)
			}
		}
	}

	// Collect all external top-level modules imported by files belonging to pr.
	importedSet := map[string]bool{}
	for _, ed := range a.Edges {
		top, ok := strings.CutPrefix(ed.To, extPrefix)
		if !ok {
			continue
		}
		pd := projectDir(a, ed.From)
		if !eco.Within(pd, lockDir) {
			continue
		}
		if lockProject(d.Head, pd, lockDir) == pr {
			importedSet[strings.TrimSuffix(top, ">")] = true
		}
	}
	imported := make([]string, 0, len(importedSet))
	for top := range importedSet {
		imported = append(imported, top)
	}
	slices.Sort(imported)

	// Map every changed direct dependency to imported <pyext:top> nodes using exact duality with
	// declared.isDeclared. Every changed direct dep must match at least one imported module in pr
	// (otherwise its import mapping is unknown or it is invoked outside imports -> L1).
	seedSet := map[string]bool{}
	for _, dist := range directDists {
		one := declared{dist: true}
		matched := false
		for _, top := range imported {
			if one.isDeclared(top) {
				seedSet[extNode(top)] = true
				matched = true
			}
		}
		if !matched {
			return nil, fmt.Sprintf("%q does not map to any imported module of %s (unknown import mapping or non-import use)", dist, pr)
		}
	}
	// In Python's flat virtual environment, code may also import transitive packages directly:
	// seed <pyext:top> for every changed transitive package in pr's closure whose module is imported.
	for _, dist := range allSorted {
		one := declared{dist: true}
		for _, top := range imported {
			if one.isDeclared(top) {
				seedSet[extNode(top)] = true
			}
		}
	}

	seeds := make([]string, 0, len(seedSet))
	for s := range seedSet {
		seeds = append(seeds, s)
	}
	slices.Sort(seeds)
	return seeds, ""
}

func pyRunnerConfigMentions(t tree.Tree, dir string) func(string) string {
	type doc struct{ path, text string }
	var docs []doc
	loaded := false
	load := func() {
		loaded = true
		if t == nil {
			return
		}
		var paths []string
		for _, f := range t.Files() {
			if eco.Within(f, dir) && RunnerConfigFile(f) {
				paths = append(paths, f)
			}
		}
		slices.Sort(paths)
		for _, f := range paths {
			b, err := t.Read(f)
			if err != nil {
				continue
			}
			part := RunnerConfigPart(f, b)
			if part != "" {
				docs = append(docs, doc{f, strings.ToLower(part)})
			}
		}
	}
	return func(name string) string {
		if !loaded {
			load()
		}
		needle := strings.ToLower(name)
		for _, d := range docs {
			for i := 0; ; {
				j := strings.Index(d.text[i:], needle)
				if j < 0 {
					break
				}
				j += i
				end := j + len(needle)
				before := byte(' ')
				if j > 0 {
					before = d.text[j-1]
				}
				after := byte(' ')
				if end < len(d.text) {
					after = d.text[end]
				}
				if !isPyNameByte(before) && !isPyNameByte(after) {
					return d.path
				}
				i = j + 1
			}
		}
		return ""
	}
}

func isPyNameByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
}

// unexplainedImports returns, for every Python project under dir, its first external top-level import (sorted) that no
// package of its lockfile closure provides by name ([project dir, module] pairs). The closure is the one of the deepest
// lockfile project containing the project, together with the lockfile root's (its dependency groups are installed with
// every member), on both sides. A name provides a module when it is the module's name normalized, a known distribution
// of it, or a namespace distribution under it (declared.isDeclared).
func (e *Eco) unexplainedImports(a *eco.Analysis, dir string, graphs ...*lockfile.Graph) [][2]string {
	tops := map[string]map[string]bool{} // project dir → external top-level modules imported by its files
	projOf := map[string]string{}
	for _, ed := range a.Edges {
		top, ok := strings.CutPrefix(ed.To, extPrefix)
		if !ok {
			continue
		}
		fd := path.Dir(ed.From)
		pd, ok := projOf[fd]
		if !ok {
			pd = projectDir(a, ed.From)
			projOf[fd] = pd
		}
		if !eco.Within(pd, dir) {
			continue
		}
		if tops[pd] == nil {
			tops[pd] = map[string]bool{}
		}
		tops[pd][strings.TrimSuffix(top, ">")] = true
	}
	var out [][2]string
	pds := make([]string, 0, len(tops))
	for pd := range tops {
		pds = append(pds, pd)
	}
	slices.Sort(pds)
	for _, pd := range pds {
		provided := declared{}
		for _, g := range graphs {
			for _, lp := range []string{lockProject(g, pd, dir), dir} {
				id, ok := g.Projects[lp]
				if !ok {
					continue
				}
				for _, nid := range g.Packages(id) {
					if n, ok := g.Nodes[nid]; ok && n.Package != "" {
						provided[normDist(n.Package)] = true
					}
				}
			}
		}
		mods := make([]string, 0, len(tops[pd]))
		for m := range tops[pd] {
			mods = append(mods, m)
		}
		slices.Sort(mods)
		for _, m := range mods {
			if !provided.isDeclared(m) {
				out = append(out, [2]string{pd, m})
				break
			}
		}
	}
	return out
}

// lockProject returns the deepest project of g whose directory contains pd (dir, the lockfile's directory, otherwise).
func lockProject(g *lockfile.Graph, pd, dir string) string {
	best := dir
	for lp := range g.Projects {
		if eco.Within(pd, lp) && eco.Within(lp, dir) && len(lp) > len(best) {
			best = lp
		}
	}
	return best
}
