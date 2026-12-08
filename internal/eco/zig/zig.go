package zig

import (
	"context"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/qxbao/bgraph/internal/classify"
	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
	zigscan "github.com/qxbao/bgraph/internal/scan/zig"
	"github.com/qxbao/bgraph/internal/tree"
)

// Eco is the Zig ecosystem.
type Eco struct {
	mu    sync.Mutex
	cache map[tree.Tree]map[string]*project // parsed projects per tree (read-only once built), for Analyze and ClassifyChange
}

func New() *Eco              { return &Eco{} }
func (*Eco) Name() string    { return Name }
func (*Eco) Version() string { return AnalyzerVersion }

// projectsOf returns the Zig projects of t, parsing every manifest once per tree (ClassifyChange runs once per changed file).
func (e *Eco) projectsOf(t tree.Tree) map[string]*project {
	if t == nil {
		return nil
	}
	e.mu.Lock()
	ps, ok := e.cache[t]
	e.mu.Unlock()
	if ok {
		return ps
	}
	ps = loadProjects(t)
	e.mu.Lock()
	if e.cache == nil || len(e.cache) >= 8 {
		e.cache = map[tree.Tree]map[string]*project{}
	}
	e.cache[t] = ps
	e.mu.Unlock()
	return ps
}

type project struct {
	dir     string
	build   string // path to build.zig if present
	zon     string // path to build.zig.zon if present
	bm      *buildManifest
	zm      *zonManifest
	opaque  string
	deps    []string          // resolved local path dependency project dirs
	depMap  map[string]string // zon dep name → resolved project dir
	missing []string          // unresolved local dep dirs
	// outside: local path dependencies whose `.path` leaves the repository (or is absolute). Their files are not in the tree,
	// so no change can reach them: like a url/hash dependency, they are covered only by a change to build.zig.zon.
	outside map[string]bool
}

func isManifest(file string) bool {
	switch path.Base(file) {
	case "build.zig", "build.zig.zon":
		return true
	}
	return false
}

func foreignManifest(file string) bool {
	switch path.Base(file) {
	case "package.json", "Cargo.toml", "go.mod", "pyproject.toml", "composer.json", "pom.xml",
		"build.gradle", "build.gradle.kts", "Package.swift", "pubspec.yaml", "Gemfile", "CMakeLists.txt", "meson.build":
		return true
	}
	switch path.Ext(file) {
	case ".csproj", ".fsproj", ".vbproj":
		return true
	}
	return false
}

func skipDir(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case ".zig-cache", "zig-cache", "zig-out", ".git", "node_modules":
			return true
		}
	}
	return false
}

func loadProjects(t tree.Tree) map[string]*project {
	if t == nil {
		return nil
	}
	var projects map[string]*project
	record := func(file string) {
		if !isManifest(file) || skipDir(file) {
			return
		}
		if projects == nil {
			projects = map[string]*project{}
		}
		dir := path.Dir(file)
		p := projects[dir]
		if p == nil {
			p = &project{dir: dir, depMap: map[string]string{}}
			projects[dir] = p
		}
		switch path.Base(file) {
		case "build.zig":
			p.build = file
		case "build.zig.zon":
			p.zon = file
		}
	}
	for _, f := range t.Files() {
		record(f)
	}
	for _, l := range tree.LinksOf(t) {
		record(l.Path)
	}
	for _, p := range projects {
		if p.zon != "" {
			src, err := t.Read(p.zon)
			if err != nil {
				p.opaque = "cannot read " + p.zon + ": " + err.Error()
			} else {
				p.zm = parseZon(src)
				if p.zm.opaque != "" && p.opaque == "" {
					p.opaque = p.zm.opaque
				}
			}
		}
		if p.build != "" {
			src, err := t.Read(p.build)
			if err != nil {
				p.opaque = "cannot read " + p.build + ": " + err.Error()
			} else {
				p.bm = parseBuildZig(src)
				if p.bm.opaque != "" && p.opaque == "" {
					p.opaque = p.bm.opaque
				}
			}
		}
	}
	// Resolve local path dependencies declared in build.zig.zon.
	for _, p := range projects {
		if p.zm == nil {
			continue
		}
		names := make([]string, 0, len(p.zm.localDeps))
		for n := range p.zm.localDeps {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, depName := range names {
			rel := p.zm.localDeps[depName]
			d, ok := resolveRelPath(p.dir, rel)
			if !ok {
				// Outside the repository: nothing in the tree can change it, so it must not widen to the whole repository.
				if p.outside == nil {
					p.outside = map[string]bool{}
				}
				p.outside[depName] = true
				continue
			}
			if q := projects[d]; q != nil {
				p.depMap[depName] = q.dir
				if !slices.Contains(p.deps, q.dir) {
					p.deps = append(p.deps, q.dir)
				}
			} else {
				p.missing = append(p.missing, d)
			}
		}
	}
	return projects
}

func resolveRelPath(dir, rel string) (string, bool) {
	if rel == "" || path.IsAbs(rel) || strings.ContainsAny(rel, "\x00\\") || strings.HasPrefix(rel, "~") {
		return "", false
	}
	d := path.Clean(path.Join(dir, rel))
	return d, d != ".." && !strings.HasPrefix(d, "../")
}

func nearest(projects map[string]*project, dir string) *project {
	for ; ; dir = path.Dir(dir) {
		if p := projects[dir]; p != nil {
			return p
		}
		if dir == "." {
			return nil
		}
	}
}

type builder struct {
	t         tree.Tree
	sc        eco.Scanner
	projects  map[string]*project
	a         *eco.Analysis
	files     map[string][]string
	foreign   map[string]bool
	seenEdge  map[edgeKey]bool
	seenUnres map[unresKey]bool
	scanned   map[string]bool
	headers   map[string][]string // project dir → repo-relative header files (.h/.hpp/.hh/.hxx/.inc)
	// quietModules: a named module the project does not bind is not reported (scanning files no test reaches, see analyze).
	quietModules bool
}

type unresKey struct {
	file, spec, scopeDir string
	line                 int
	class                model.UnresolvedClass
	tier                 model.Tier
}

type edgeKey struct {
	from, to string
	kind     model.EdgeKind
}

func (e *Eco) Analyze(ctx context.Context, t tree.Tree, sc eco.Scanner) (*eco.Analysis, error) {
	a := &eco.Analysis{}
	ps := e.projectsOf(t)
	if len(ps) == 0 {
		return a, nil
	}
	a.Roles = map[string]model.Role{}
	b := &builder{
		t:         t,
		sc:        sc,
		projects:  ps,
		a:         a,
		files:     map[string][]string{},
		foreign:   map[string]bool{},
		seenEdge:  map[edgeKey]bool{},
		seenUnres: map[unresKey]bool{},
		scanned:   map[string]bool{},
		headers:   map[string][]string{},
	}
	b.groupFiles()

	dirs := make([]string, 0, len(ps))
	for d := range ps {
		dirs = append(dirs, d)
	}
	slices.Sort(dirs)
	for _, d := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.analyze(ps[d])
	}
	return a, nil
}

func (b *builder) groupFiles() {
	for _, f := range b.t.Files() {
		if skipDir(f) {
			continue
		}
		dir := path.Dir(f)
		p := nearest(b.projects, dir)
		if p == nil {
			continue
		}
		b.files[p.dir] = append(b.files[p.dir], f)
		if dir != p.dir && foreignManifest(f) {
			b.foreign[dir] = true
		}
	}
	// A subtree with a foreign manifest that still contains .zig files belongs to Zig too.
	for _, fs := range b.files {
		for _, f := range fs {
			if path.Ext(f) == ".zig" {
				for d := path.Dir(f); b.projects[d] == nil; d = path.Dir(d) {
					delete(b.foreign, d)
				}
			}
		}
	}
	for d, fs := range b.files {
		p := b.projects[d]
		for _, f := range fs {
			if b.foreignFile(p, f) {
				continue
			}
			switch strings.ToLower(path.Ext(f)) {
			case ".h", ".hh", ".hpp", ".hxx", ".inc":
				b.headers[d] = append(b.headers[d], f)
			}
		}
	}
}

func (b *builder) foreignFile(p *project, f string) bool {
	for d := path.Dir(f); d != p.dir; d = path.Dir(d) {
		if b.foreign[d] {
			return true
		}
	}
	return false
}

func (b *builder) edge(from, to string, kind model.EdgeKind, spec string) {
	if from == "" || to == "" || from == to {
		return
	}
	k := edgeKey{from, to, kind}
	if b.seenEdge[k] {
		return
	}
	b.seenEdge[k] = true
	b.a.Edges = append(b.a.Edges, model.Edge{From: from, To: to, Kind: kind, Spec: spec, Provenance: model.ProvScan})
}

func (b *builder) addUnresolved(u model.Unresolved) {
	k := unresKey{file: u.File, spec: u.Spec, line: u.Line, class: u.Class, tier: u.ScopeTier, scopeDir: u.ScopeDir}
	if b.seenUnres[k] {
		return
	}
	b.seenUnres[k] = true
	b.a.Unresolved = append(b.a.Unresolved, u)
}

func (b *builder) setRole(f string, role model.Role) {
	cur := b.a.Roles[f]
	if cur == model.RoleManifest || cur == model.RoleTest {
		return
	}
	if cur == model.RoleSource && role == model.RoleData {
		return
	}
	b.a.Roles[f] = role
}

func (b *builder) analyze(p *project) {
	dir := p.dir
	shared := sharedNode(dir)
	lib := libNode(dir)

	pkgName := ""
	if p.zm != nil {
		pkgName = p.zm.name
	}
	b.a.Projects = append(b.a.Projects, eco.Project{Eco: Name, Dir: dir, Name: pkgName})
	if p.build != "" {
		b.a.Roles[p.build] = model.RoleManifest
	}
	if p.zon != "" {
		b.a.Roles[p.zon] = model.RoleManifest
	}
	b.edge(lib, shared, model.EdgeImplicit, "Zig package inputs")

	for _, miss := range p.missing {
		b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
			File: shared, Spec: miss, Class: model.UnresolvedUnknown,
			ScopeTier: model.TierModule, ScopeDir: miss, Detail: "local Zig dependency is missing",
		})
	}
	for _, name := range slices.Sorted(maps.Keys(p.outside)) {
		b.a.Warnings = append(b.a.Warnings, model.Widening{
			Tier: model.TierNone, Reason: model.ReasonUnknownImport, Path: p.zon, Eco: Name,
			Detail: "local Zig dependency " + strconv.Quote(name) + " is outside the repository: only build.zig.zon changes reach it",
		})
	}
	// Every unit of the project reaches its local dependencies' package inputs: build.zig, build.zig.zon, the C sources and
	// helper files their build.zig compiles (the dependency's Zig sources are reached through the imports that use them).
	for _, depDir := range p.deps {
		b.edge(shared, sharedNode(depDir), model.EdgeProjectRef, "local Zig package dependency")
	}

	// Wire build.zig helper imports & C sources into shared.
	if p.bm != nil {
		for _, imp := range p.bm.localImports {
			if target, ok := resolveRelPath(dir, imp); ok && b.t.Has(target) {
				b.setRole(target, model.RoleConfig)
				b.edge(shared, target, model.EdgeImport, imp)
				b.scanFile(p, target, nil, nil)
			}
		}
		for _, cf := range p.bm.cSourceFiles {
			if target, ok := resolveRelPath(dir, cf); ok && b.t.Has(target) {
				b.setRole(target, model.RoleSource)
				b.edge(shared, target, model.EdgeImplicit, "build.zig C source")
			} else {
				b.addUnresolved(model.Unresolved{
					File: shared, Spec: cf, Class: model.UnresolvedUnknown,
					ScopeTier: model.TierModule, ScopeDir: dir,
					TriggerGlobs: []string{"**/*.c", "**/*.cc", "**/*.cpp", "**/*.cxx", "**/*.m", "**/*.mm", "**/*.s", "**/*.S"},
					Detail:       "build.zig C source file not found",
				})
			}
		}
	}

	hasDeclaredTests := p.bm != nil && len(p.bm.tests) > 0
	opaque := p.opaque
	if opaque == "" && p.build != "" && !hasDeclaredTests {
		// Without addTest targets, standalone test files run with `zig test <file>`, which has no named modules, no C
		// libraries and no build options. One that needs them runs only through build.zig, which declares no test step for it.
		if f := b.standaloneNeedingBuild(p); f != "" {
			opaque = "standalone test " + f + " needs build.zig wiring (named modules or C imports) but build.zig declares no addTest target"
		}
	}

	// Opaque build.zig or build.zig.zon → single project-level unit zig:<dir>::all owning all non-foreign files.
	if opaque != "" {
		unitNode := UnitNode(dir, "")
		b.a.Tests = append(b.a.Tests, model.TestUnit{
			Eco: Name, ID: UnitID(dir, ""), Project: dir, Runner: RunnerZigBuild, Dir: dir,
			Files: []string{unitNode}, Whole: true,
		})
		b.edge(unitNode, shared, model.EdgeImplicit, "opaque Zig project")
		// Which dependency modules an opaque project imports is not known: it reaches all of them.
		for _, depDir := range p.deps {
			b.edge(shared, libNode(depDir), model.EdgeProjectRef, "local Zig package dependency")
		}
		manifest := p.build
		if manifest == "" {
			manifest = p.zon
		}
		b.edge(shared, manifest, model.EdgeImplicit, "opaque Zig manifest")
		b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
			File: manifest, Spec: path.Base(manifest), Class: model.UnresolvedDynamic,
			ScopeTier: model.TierModule, ScopeDir: dir, TriggerGlobs: []string{"**/*.zig"},
			Detail: model.ReasonConfigIsCode + ": " + opaque,
		})
		b.a.Warnings = append(b.a.Warnings, model.Widening{
			Reason: model.ReasonConfigIsCode, Path: manifest, Scope: dir, Eco: Name, Exact: true, Detail: opaque,
		})
		for _, f := range b.files[dir] {
			if isManifest(f) || b.foreignFile(p, f) {
				continue
			}
			if path.Ext(f) == ".zig" {
				b.setRole(f, model.RoleSource)
				b.edge(shared, f, model.EdgeImplicit, "opaque Zig project source")
				b.scanFile(p, f, nil, nil)
			} else if !classify.Harmless(f) && !classify.Doc(f) {
				b.setRole(f, model.RoleData)
				b.edge(shared, f, model.EdgeImplicit, "opaque Zig project input")
			}
		}
		return
	}

	// Connect exported module roots to libNode(dir) so local consumers reach them.
	if p.bm != nil {
		for _, modRoot := range p.bm.modules {
			if target, ok := resolveRelPath(dir, modRoot); ok && b.t.Has(target) {
				b.edge(lib, target, model.EdgeImplicit, "Zig exported module")
			}
		}
	}

	// Build test units from build.zig addTest declarations when present; otherwise discover standalone test-bearing .zig files.
	if hasDeclaredTests {
		// Several addTest declarations may share a root file (different modules, options or steps): they are one unit, which
		// runs every step that runs one of them.
		type unitAcc struct {
			target, rel string
			needBuild   bool
			steps       []string
		}
		var order []string
		units := map[string]*unitAcc{}
		for _, td := range p.bm.tests {
			target, ok := resolveRelPath(dir, td.rootFile)
			if !ok || !b.t.Has(target) {
				// Target file does not exist in this tree: seed sharedNode so adding it later triggers the project's tests.
				b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
					File: shared, Spec: td.rootFile, Class: model.UnresolvedUnknown,
					ScopeTier: model.TierModule, ScopeDir: dir, TriggerGlobs: []string{"**/*.zig"},
					Detail: "build.zig addTest root_source_file not found",
				})
				continue
			}
			relTarget := relToDir(dir, target)
			uid := UnitID(dir, relTarget)
			uNode := UnitNode(dir, relTarget)

			// Scan the test root (and its transitive closure) with this target's module imports.
			b.setRole(target, model.RoleTest)
			b.edge(uNode, target, model.EdgeImplicit, "Zig test root")
			b.edge(uNode, shared, model.EdgeImplicit, "Zig project manifest")
			needBuild := td.needsBuild || td.step != ""
			if b.scanFile(p, target, td.imports, []string{target}) {
				needBuild = true
			}
			u := units[uid]
			if u == nil {
				u = &unitAcc{target: target, rel: relTarget}
				units[uid] = u
				order = append(order, uid)
			}
			u.needBuild = u.needBuild || needBuild
			step := td.step
			if step == "" {
				step = "test"
			}
			if !slices.Contains(u.steps, step) {
				u.steps = append(u.steps, step)
			}
		}
		for _, uid := range order {
			u := units[uid]
			runnerName, pkg := RunnerZigTest, u.rel
			if u.needBuild {
				// Package lists the build steps to run, separated by spaces (`zig build <step>...`).
				slices.Sort(u.steps)
				runnerName, pkg = RunnerZigBuild, strings.Join(u.steps, " ")
			}
			b.a.Tests = append(b.a.Tests, model.TestUnit{
				Eco: Name, ID: uid, Project: dir, Package: pkg, Runner: runnerName, Dir: path.Dir(u.target),
				Files: []string{UnitNode(dir, u.rel)},
			})
		}
	}

	// Scan every remaining .zig file in the project (assigning roles and discovering standalone tests when build.zig has no
	// addTest). A file a declared test already reached keeps the edges that test's module bindings gave it: rescanning it here,
	// without them, would report the named modules only that test binds as unknown and link @import("root") to a guess.
	for _, f := range b.files[dir] {
		if isManifest(f) || b.foreignFile(p, f) || path.Ext(f) != ".zig" {
			continue
		}
		sr, err := b.sc.Scan(b.t, f)
		if err != nil {
			continue
		}
		if !hasDeclaredTests && sr.Zig != nil && sr.Zig.HasTests {
			relTarget := relToDir(dir, f)
			uid := UnitID(dir, relTarget)
			uNode := UnitNode(dir, relTarget)
			b.setRole(f, model.RoleTest)
			b.edge(uNode, f, model.EdgeImplicit, "Zig test file")
			b.edge(uNode, shared, model.EdgeImplicit, "Zig project manifest")
			// A test needing build.zig made the project opaque above (or there is no build.zig to run it through).
			b.scanFile(p, f, nil, []string{f})
			b.a.Tests = append(b.a.Tests, model.TestUnit{
				Eco: Name, ID: uid, Project: dir, Package: relTarget, Runner: RunnerZigTest, Dir: path.Dir(f),
				Files: []string{uNode},
			})
			continue
		}
		b.setRole(f, model.RoleSource)
		if b.scanned[f] {
			continue
		}
		// Not reached by any test: its named modules are bound by whatever artifact compiles it, which no test is.
		b.quietModules = true
		b.scanFile(p, f, nil, nil)
		b.quietModules = false
	}
}

// standaloneNeedingBuild returns the first test-bearing .zig file of p whose import closure uses a named module or a C
// import (what `zig test <file>` cannot provide), "" when there is none. It has no side effects on the analysis.
func (b *builder) standaloneNeedingBuild(p *project) string {
	for _, f := range b.files[p.dir] {
		if isManifest(f) || b.foreignFile(p, f) || path.Ext(f) != ".zig" {
			continue
		}
		sr, err := b.sc.Scan(b.t, f)
		if err != nil || sr.Zig == nil || !sr.Zig.HasTests {
			continue
		}
		if b.closureNeedsBuild(f) {
			return f
		}
	}
	return ""
}

// closureNeedsBuild reports whether start or a .zig file it imports (transitively) uses a non-std named module, @cImport or
// @cInclude.
func (b *builder) closureNeedsBuild(start string) bool {
	seen := map[string]bool{start: true}
	queue := []string{start}
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		sr, err := b.sc.Scan(b.t, f)
		if err != nil {
			continue
		}
		if sr.Zig != nil && sr.Zig.HasCImport {
			return true
		}
		for _, im := range sr.Imports {
			switch {
			case im.Kind == model.ImportZigCInclude:
				return true
			case im.Kind != model.ImportZigImport || im.Dynamic:
			case im.Suffix == zigscan.ImportModule && im.Spec != "root": // `zig test` makes the file itself the root module
				return true
			case im.Suffix == zigscan.ImportFile:
				if t, ok := resolveRelPath(path.Dir(f), im.Spec); ok && b.t.Has(t) && !seen[t] {
					seen[t] = true
					queue = append(queue, t)
				}
			}
		}
	}
	return false
}

// scanFile scans f and transitively resolves its @import, @embedFile, and @cInclude edges.
// Returns true if f or any transitive dependency uses a non-std named module or @cImport (requiring `zig build`).
func (b *builder) scanFile(p *project, start string, targetImports map[string]moduleRef, roots []string) bool {
	type item struct {
		proj *project
		file string
	}
	queue := []item{{proj: p, file: start}}
	seenLocal := map[string]bool{}
	usesBuild := false

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seenLocal[cur.file] {
			continue
		}
		seenLocal[cur.file] = true

		sr, err := b.sc.Scan(b.t, cur.file)
		if err != nil {
			continue
		}
		if sr.Zig != nil && sr.Zig.HasCImport {
			usesBuild = true
		}

		// Record lexical scan uncertainty once per file.
		alreadyScanned := b.scanned[cur.file]
		b.scanned[cur.file] = true

		if sr.Uncertain && !alreadyScanned {
			b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
				File: cur.file, Spec: "", Class: model.UnresolvedUncertainScan,
				ScopeTier: model.TierModule, ScopeDir: cur.proj.dir, Detail: sr.UncertainReason,
			})
		}

		for _, im := range sr.Imports {
			switch im.Kind {
			case model.ImportZigImport:
				if im.Dynamic {
					if !alreadyScanned {
						b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
							File: cur.file, Spec: im.Spec, Line: im.Line, Class: model.UnresolvedDynamic,
							ScopeTier: model.TierModule, ScopeDir: cur.proj.dir,
							TriggerGlobs: []string{"**/*.zig"}, SkipTests: true,
							Detail: "computed @import argument",
						})
					}
					continue
				}
				switch im.Suffix {
				case zigscan.ImportStd:
					// "std" and "builtin" are provided by the Zig toolchain.
				case zigscan.ImportFile:
					target, ok := resolveRelPath(path.Dir(cur.file), im.Spec)
					if ok && b.t.Has(target) {
						b.setRole(target, model.RoleSource)
						b.edge(cur.file, target, model.EdgeImport, im.Spec)
						nextProj := cur.proj
						if np := nearest(b.projects, path.Dir(target)); np != nil {
							nextProj = np
						}
						queue = append(queue, item{proj: nextProj, file: target})
						continue
					}
					if ok {
						if matches := b.t.FoldLookup(target); len(matches) > 0 {
							for _, m := range matches {
								b.setRole(m, model.RoleSource)
								b.edge(cur.file, m, model.EdgeImport, im.Spec)
								queue = append(queue, item{proj: cur.proj, file: m})
							}
							if !alreadyScanned {
								b.a.Warnings = append(b.a.Warnings, model.Widening{
									Tier: model.TierNone, Reason: model.ReasonCaseMismatch, Path: cur.file,
									Detail: im.Spec + " matches " + matches[0] + " with different case",
								})
							}
							continue
						}
					}
					if !alreadyScanned {
						b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
							File: cur.file, Spec: im.Spec, Line: im.Line, Class: model.UnresolvedUnknown,
							ScopeTier: model.TierModule, ScopeDir: cur.proj.dir,
							TriggerGlobs: []string{"**/*.zig"},
							Detail:       "imported Zig file not found",
						})
					}

				case zigscan.ImportModule:
					usesBuild = true
					if b.resolveNamedModule(cur.proj, p, cur.file, im, targetImports, roots, func(np *project, tf string) {
						queue = append(queue, item{proj: np, file: tf})
					}) {
						continue
					}
				}

			case model.ImportZigEmbed:
				if im.Dynamic {
					if !alreadyScanned {
						b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
							File: cur.file, Spec: im.Spec, Line: im.Line, Class: model.UnresolvedDynamic,
							ScopeTier: model.TierModule, ScopeDir: cur.proj.dir,
							Detail: "computed @embedFile argument",
						})
					}
					continue
				}
				if b.resolveEmbed(cur.proj, cur.file, im, alreadyScanned) {
					continue
				}

			case model.ImportZigCInclude:
				usesBuild = true
				if im.Dynamic {
					if !alreadyScanned {
						b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
							File: cur.file, Spec: im.Spec, Line: im.Line, Class: model.UnresolvedDynamic,
							ScopeTier: model.TierModule, ScopeDir: cur.proj.dir,
							TriggerGlobs: []string{"**/*.h", "**/*.hh", "**/*.hpp", "**/*.hxx", "**/*.inc"},
							Detail:       "computed @cImport/@cInclude",
						})
					}
					continue
				}
				b.resolveCInclude(cur.proj, cur.file, im, alreadyScanned)
			}
		}
	}
	return usesBuild
}

// resolveNamedModule links file's @import of a named module. p is the project file belongs to; rootProj is the project whose
// build.zig declared the compilation being scanned (the test target), whose bindings targetImports are.
func (b *builder) resolveNamedModule(p, rootProj *project, file string, im model.ImportRef, targetImports map[string]moduleRef, roots []string, enqueue func(*project, string)) bool {
	spec := im.Spec
	if spec == "root" {
		// The root module is the compilation's root file. Without a known compilation (a file no test reaches, an opaque
		// project's file), any guess (src/root.zig, src/main.zig) could be wrong: depend on the project's inputs instead.
		if len(roots) > 0 {
			for _, r := range roots {
				b.edge(file, r, model.EdgeImport, spec)
			}
			return true
		}
		b.edge(file, sharedNode(p.dir), model.EdgeImplicit, spec)
		return true
	}
	if spec == "build_options" {
		b.edge(file, sharedNode(p.dir), model.EdgeImplicit, spec)
		return true
	}

	// 1. Explicit module binding on the test target (paths and dependency names of the target's build.zig) or project build.zig.
	if ref, ok := targetImports[spec]; ok {
		return b.followModuleRef(rootProj, file, im, ref, enqueue)
	}
	if p.bm != nil {
		if modRoot, ok := p.bm.modules[spec]; ok {
			return b.followModuleRef(p, file, im, moduleRef{localFile: modRoot}, enqueue)
		}
		for _, vImps := range p.bm.varImports {
			if ref, ok := vImps[spec]; ok {
				return b.followModuleRef(p, file, im, ref, enqueue)
			}
		}
	}

	// 2. Local path dependency in build.zig.zon whose name matches spec or exports module spec.
	if depDir, ok := p.depMap[spec]; ok {
		return b.followDepModule(p, file, im, depDir, spec, enqueue)
	}
	for _, depDir := range p.deps {
		if q := b.projects[depDir]; q != nil && q.bm != nil {
			if modRoot, ok := q.bm.modules[spec]; ok {
				return b.followModuleRef(q, file, im, moduleRef{localFile: modRoot}, enqueue)
			}
		}
	}

	// 3. External dependency declared in build.zig.zon (url/hash) → covered by build.zig.zon manifest change.
	if p.external(spec) {
		b.edge(file, sharedNode(p.dir), model.EdgeImplicit, spec)
		return true
	}

	// 4. Unknown named module → fail closed (never gated on b.scanned, since different targets can have different bindings),
	// except for a file no test reaches (quietModules): no compilation bgraph runs binds its modules.
	if b.quietModules {
		return false
	}
	b.addUnresolved(model.Unresolved{
		File: file, Spec: spec, Line: im.Line, Class: model.UnresolvedUnknown,
		ScopeTier: model.TierModule, ScopeDir: p.dir,
		TriggerGlobs: []string{"**/*.zig"},
		Detail:       "named Zig module not found in build.zig or build.zig.zon",
	})
	return false
}

func (b *builder) followModuleRef(p *project, file string, im model.ImportRef, ref moduleRef, enqueue func(*project, string)) bool {
	if ref.localFile != "" {
		if target, ok := resolveRelPath(p.dir, ref.localFile); ok && b.t.Has(target) {
			b.setRole(target, model.RoleSource)
			b.edge(file, target, model.EdgeImport, im.Spec)
			enqueue(b.projectOf(target, p), target)
			return true
		}
	}
	if ref.depName != "" {
		if depDir, ok := p.depMap[ref.depName]; ok {
			return b.followDepModule(p, file, im, depDir, ref.depMod, enqueue)
		}
		if p.external(ref.depName) {
			b.edge(file, sharedNode(p.dir), model.EdgeImplicit, im.Spec)
			return true
		}
	}
	b.addUnresolved(model.Unresolved{
		File: file, Spec: im.Spec, Line: im.Line, Class: model.UnresolvedUnknown,
		ScopeTier: model.TierModule, ScopeDir: p.dir,
		TriggerGlobs: []string{"**/*.zig"},
		Detail:       "module target in build.zig could not be resolved",
	})
	return false
}

func (b *builder) followDepModule(p *project, file string, im model.ImportRef, depDir, modName string, enqueue func(*project, string)) bool {
	q := b.projects[depDir]
	if q == nil {
		return false
	}
	if q.opaque == "" && q.bm != nil {
		if modRoot, ok := q.bm.modules[modName]; ok {
			if target, ok := resolveRelPath(q.dir, modRoot); ok && b.t.Has(target) {
				b.setRole(target, model.RoleSource)
				b.edge(file, target, model.EdgeImport, im.Spec)
				enqueue(q, target)
				return true
			}
		}
	}
	// Fallback: link to the dependency package's library node (fail-closed).
	b.edge(file, libNode(q.dir), model.EdgeProjectRef, im.Spec)
	return true
}

func (b *builder) resolveEmbed(p *project, file string, im model.ImportRef, alreadyScanned bool) bool {
	if target, ok := resolveRelPath(path.Dir(file), im.Spec); ok {
		if b.t.Has(target) {
			b.setRole(target, model.RoleData)
			b.edge(file, target, model.EdgeFixtureData, im.Spec)
			return true
		}
		if matches := b.t.FoldLookup(target); len(matches) > 0 {
			for _, m := range matches {
				b.setRole(m, model.RoleData)
				b.edge(file, m, model.EdgeFixtureData, im.Spec)
			}
			if !alreadyScanned {
				b.a.Warnings = append(b.a.Warnings, model.Widening{
					Tier: model.TierNone, Reason: model.ReasonCaseMismatch, Path: file,
					Detail: im.Spec + " matches " + matches[0] + " with different case",
				})
			}
			return true
		}
	}
	// Check build.zig addAnonymousImport("name", ...).
	if p.bm != nil {
		if anon, ok := p.bm.anonymousImports[im.Spec]; ok {
			if target, ok := resolveRelPath(p.dir, anon); ok && b.t.Has(target) {
				b.setRole(target, model.RoleData)
				b.edge(file, target, model.EdgeFixtureData, im.Spec)
				return true
			}
		}
	}
	if !alreadyScanned {
		b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
			File: file, Spec: im.Spec, Line: im.Line, Class: model.UnresolvedUnknown,
			ScopeTier: model.TierModule, ScopeDir: p.dir,
			Detail: "embedded file not found",
		})
	}
	return false
}

func (b *builder) resolveCInclude(p *project, file string, im model.ImportRef, alreadyScanned bool) {
	spec := strings.ReplaceAll(im.Spec, "\\", "/")
	clean := path.Clean(spec)
	// Try relative to importing file, project dir, and declared addIncludePath dirs.
	var bases []string
	bases = append(bases, path.Dir(file), p.dir)
	if p.bm != nil {
		for _, inc := range p.bm.includeDirs {
			if d, ok := resolveRelPath(p.dir, inc); ok {
				bases = append(bases, d)
			}
		}
	}
	found := false
	for _, base := range bases {
		if target, ok := resolveRelPath(base, clean); ok && b.t.Has(target) {
			b.setRole(target, model.RoleSource)
			b.edge(file, target, model.EdgeInclude, im.Spec)
			found = true
		}
	}
	if found {
		return
	}
	// Suffix match against header files inside the project (covers indirect -I roots).
	suffix := "/" + strings.ToLower(strings.TrimPrefix(clean, "./"))
	for _, h := range b.headers[p.dir] {
		if strings.HasSuffix("/"+strings.ToLower(h), suffix) {
			b.setRole(h, model.RoleSource)
			b.edge(file, h, model.EdgeInclude, im.Spec)
			found = true
		}
	}
	if found || isStdCHeader(clean) {
		return
	}
	// Non-standard header not found in repo: fail closed for header changes in this project.
	if !alreadyScanned {
		b.a.Unresolved = append(b.a.Unresolved, model.Unresolved{
			File: file, Spec: im.Spec, Line: im.Line, Class: model.UnresolvedUnknown,
			ScopeTier: model.TierModule, ScopeDir: p.dir,
			TriggerGlobs: []string{"**/*.h", "**/*.hh", "**/*.hpp", "**/*.hxx", "**/*.inc"},
			Detail:       "C header referenced by @cInclude not found in project",
		})
	}
}

func isStdCHeader(h string) bool {
	switch h {
	case "assert.h", "ctype.h", "errno.h", "fenv.h", "float.h", "inttypes.h", "iso646.h", "limits.h",
		"locale.h", "math.h", "setjmp.h", "signal.h", "stdalign.h", "stdarg.h", "stdatomic.h",
		"stdbool.h", "stddef.h", "stdint.h", "stdio.h", "stdlib.h", "stdnoreturn.h", "string.h",
		"tgmath.h", "threads.h", "time.h", "uchar.h", "wchar.h", "wctype.h",
		"unistd.h", "fcntl.h", "pthread.h", "dlfcn.h", "sys/types.h", "sys/stat.h", "sys/socket.h",
		"windows.h", "winsock2.h":
		return true
	}
	return false
}

// external reports whether the zon dependency name is not in the tree: a url/hash package, or a .path outside the repository.
func (p *project) external(name string) bool {
	return p.outside[name] || p.zm != nil && p.zm.externalDeps[name]
}

// relToDir returns f (repo-relative) relative to the project directory dir, with "../" segments when f is outside it.
func relToDir(dir, f string) string {
	if dir == "" || dir == "." {
		return f
	}
	if rest, ok := strings.CutPrefix(f, dir+"/"); ok {
		return rest
	}
	up := ""
	for d := dir; d != "."; d = path.Dir(d) {
		if rest, ok := strings.CutPrefix(f, d+"/"); ok {
			return up + rest
		}
		up += "../"
	}
	return up + f
}

// projectOf returns the Zig project owning repo file f, or def when f is in none.
func (b *builder) projectOf(f string, def *project) *project {
	if q := nearest(b.projects, path.Dir(f)); q != nil {
		return q
	}
	return def
}
