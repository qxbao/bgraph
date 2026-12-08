// Package elixir is bgraph's Elixir (Mix / ExUnit) ecosystem, at test-file granularity (docs/ecosystems/elixir.md).
//
// # Projects
//
// A Mix project is a directory with a mix.exs (outside _build, deps, .elixir_ls, node_modules, and test/fixture directories).
// Umbrella roots declare `apps_path: "apps"` and own child apps at `<apps_path>/*/mix.exs`; child apps link to siblings via
// `{:app, in_umbrella: true}` and to local packages via `{:app, path: "..."}`.
// A repository with no mix.exs returns immediately with no projects or roles so stray .ex/.exs files are left to general rules.
//
// # Test units
//
// One model.TestUnit per ExUnit test file (`test/**/*_test.exs`, or literal `test_paths` / `test_pattern` from mix.exs):
// Eco "elixir", ID = repo-relative test file path (UnitID), Files = [the test file], Project = the Mix project directory,
// Runner = "mix". When mix.exs is unreadable or uses computed `test_paths`, `test_pattern`, `apps_path`, or `path:` deps,
// the project gets one whole-suite unit ID = WholeUnitID(dir) = "<elixir-all-tests:<dir>>" with Whole: true.
//
// # Graph (From depends on To)
//
//   - Every test unit in a Mix project has EdgeImplicit to `<test_path>/test_helper.exs` and `<test_path>/support/**/*.{ex,exs}`.
//   - Module references (alias, import, require, use, defdelegate to:, @behaviour/@impl, qualified calls, structs, bare module
//     aliases) link to all files defining that module (defmodule / defprotocol) in the project and its transitive visible
//     in_umbrella/path dependencies.
//   - Protocol implementations (`defimpl Proto, for: Target`) are indexed by both Proto and Target, so callers referencing
//     either the protocol or the implemented struct module depend on the defimpl file.
//   - `@external_resource` and `Code.require_file` / `Code.eval_file` with literal or `__DIR__`-relative paths emit
//     EdgeFixtureData (or EdgeImport for .ex/.exs); dynamic expressions fail closed as UnresolvedDynamic.
//   - Dynamic dispatch (`Module.concat`/`Module.safe_concat` with non-literal args, 3-arity `apply` with non-literal module,
//     `Code.compile_file`/`eval_string`/`eval_quoted`, dynamic `use`, or unresolved repo-namespace `use`) emits Unresolved
//     scoped to the project/umbrella with TriggerGlobs on `**/*.ex` and `**/*.exs` and SkipTests = true.
package elixir

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/glob"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	exscan "github.com/qxbao/bgraph/internal/scan/elixir"
	"github.com/qxbao/bgraph/internal/tree"
)

// Eco is the Elixir ecosystem.
type Eco struct {
	rules *rules.File
	mu    sync.Mutex
	cache map[tree.Tree]*repo
}

// New creates the Elixir ecosystem.
func New(rf ...*rules.File) *Eco {
	var r *rules.File
	if len(rf) > 0 {
		r = rf[0]
	}
	return &Eco{rules: r}
}

func (*Eco) Name() string    { return Name }
func (*Eco) Version() string { return AnalyzerVersion }

func (e *Eco) repoOf(t tree.Tree) *repo {
	if t == nil {
		return nil
	}
	e.mu.Lock()
	r, ok := e.cache[t]
	e.mu.Unlock()
	if ok {
		return r
	}
	r = loadRepo(t)
	e.mu.Lock()
	if e.cache == nil || len(e.cache) >= 8 {
		e.cache = map[tree.Tree]*repo{}
	}
	e.cache[t] = r
	e.mu.Unlock()
	return r
}

var elixirTriggers = []string{"**/*.ex", "**/*.exs"}

var foreignManifests = map[string]bool{
	"package.json": true, "pyproject.toml": true, "setup.py": true, "go.mod": true,
	"Cargo.toml": true, "pom.xml": true, "build.gradle": true, "build.gradle.kts": true,
	"Gemfile": true, "gems.rb": true, "composer.json": true, "Package.swift": true,
	"CMakeLists.txt": true, "meson.build": true, "pubspec.yaml": true, "build.zig": true,
}

type edgeKey struct {
	from, to string
	kind     model.EdgeKind
}

type builder struct {
	t  tree.Tree
	sc eco.Scanner
	r  *repo
	a  *eco.Analysis

	scans      map[string]model.ScanResult
	modFiles   map[string]map[string][]string // projDir → module → files
	protoImpls map[string]map[string][]string // projDir → protocol → defimpl files
	forImpls   map[string]map[string][]string // projDir → target module → defimpl files
	roots      map[string]map[string]bool     // projDir → top-level module namespace segments
	prefixes   map[string]map[string]bool     // projDir → strict dotted prefixes of defined modules

	seenEdge map[edgeKey]bool
	seenUnr  map[string]bool
}

// Analyze analyzes tree t.
func (e *Eco) Analyze(ctx context.Context, t tree.Tree, sc eco.Scanner) (*eco.Analysis, error) {
	a := &eco.Analysis{}
	r := e.repoOf(t)
	if r == nil {
		return a, nil
	}
	a.Roles = map[string]model.Role{}
	b := &builder{
		t:          t,
		sc:         sc,
		r:          r,
		a:          a,
		scans:      map[string]model.ScanResult{},
		modFiles:   map[string]map[string][]string{},
		protoImpls: map[string]map[string][]string{},
		forImpls:   map[string]map[string][]string{},
		roots:      map[string]map[string]bool{},
		prefixes:   map[string]map[string]bool{},
		seenEdge:   map[edgeKey]bool{},
		seenUnr:    map[string]bool{},
	}

	dirs := sortedKeys(r.projs)
	for _, d := range dirs {
		p := r.projs[d]
		a.Projects = append(a.Projects, eco.Project{Eco: Name, Dir: d, Name: p.app})
		b.modFiles[d] = map[string][]string{}
		b.protoImpls[d] = map[string][]string{}
		b.forImpls[d] = map[string][]string{}
		b.roots[d] = map[string]bool{}
		b.prefixes[d] = map[string]bool{}
		if p.app != "" {
			b.roots[d][camelCase(p.app)] = true
		}
	}

	// Pass 1: partition .ex/.exs files by nearest Mix project and assign roles.
	projFiles := map[string][]string{}
	var orphanFiles []string
	var nonElixirFiles []string

	for _, f := range t.Files() {
		if skipPath(f) {
			continue
		}
		base := path.Base(f)
		dir := path.Dir(f)
		if isElixirFile(f) {
			p := r.nearest(dir)
			if p == nil {
				orphanFiles = append(orphanFiles, f)
				a.Roles[f] = model.RoleSource
				continue
			}
			// Mark manifest and config roles; other .ex/.exs start as RoleSource (tests promoted below).
			switch {
			case base == "mix.exs" && dir == p.dir:
				a.Roles[f] = model.RoleManifest
			case isConfigExs(f, p, r):
				a.Roles[f] = model.RoleConfig
			case isHarmlessConfig(base) && dir == p.dir:
				a.Roles[f] = model.RoleConfig
			default:
				a.Roles[f] = model.RoleSource
				projFiles[p.dir] = append(projFiles[p.dir], f)
			}
			continue
		}
		nonElixirFiles = append(nonElixirFiles, f)
	}

	// Assign roles to non-Elixir files owned by Mix projects (skipping foreign subtrees).
	for _, f := range nonElixirFiles {
		base := path.Base(f)
		dir := path.Dir(f)
		if base == "mix.lock" && len(r.lockOwners[f]) > 0 {
			a.Roles[f] = model.RoleLock
			continue
		}
		p := r.nearest(dir)
		if p == nil || !r.inElixir(f, p.dir) {
			continue
		}
		switch {
		case isErlangSrc(f, p):
			a.Roles[f] = model.RoleSource
		case isTemplateExt(f) || inPrivDir(f, p) || inTestDir(f, p):
			a.Roles[f] = model.RoleData
		}
	}

	// Pass 2: scan all Elixir source/test files and build per-project module & protocol indices.
	for _, d := range dirs {
		for _, f := range projFiles[d] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			sr, err := sc.Scan(t, f)
			if err != nil {
				return nil, fmt.Errorf("scan %s: %w", f, err)
			}
			b.scans[f] = sr
			if sr.Elixir != nil {
				for _, m := range sr.Elixir.Modules {
					b.modFiles[d][m] = appendUnique(b.modFiles[d][m], f)
					root, _, _ := strings.Cut(m, ".")
					if root != "" {
						b.roots[d][root] = true
					}
					for idx := strings.IndexByte(m, '.'); idx >= 0; {
						b.prefixes[d][m[:idx]] = true
						next := strings.IndexByte(m[idx+1:], '.')
						if next < 0 {
							break
						}
						idx += 1 + next
					}
				}
				for _, im := range sr.Elixir.Impls {
					if im.Protocol != "" {
						b.protoImpls[d][im.Protocol] = appendUnique(b.protoImpls[d][im.Protocol], f)
					}
					if im.For != "" {
						b.forImpls[d][im.For] = appendUnique(b.forImpls[d][im.For], f)
					}
				}
			}
		}
	}
	for _, f := range orphanFiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sr, err := sc.Scan(t, f)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", f, err)
		}
		b.scans[f] = sr
	}

	// Pass 3: emit test units, implicit test_helper / test/support edges, and module/resource/dynamic edges.
	for _, d := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.buildProject(r.projs[d], projFiles[d])
	}
	// Also emit edges/unresolveds for orphan .ex/.exs files (outside every Mix project) in case a test loads them.
	if len(orphanFiles) > 0 {
		allRoots := map[string]bool{}
		allPrefixes := map[string]bool{}
		for _, d := range dirs {
			for rt := range b.roots[d] {
				allRoots[rt] = true
			}
			for pf := range b.prefixes[d] {
				allPrefixes[pf] = true
			}
		}
		for _, f := range orphanFiles {
			b.emitFileEdges(f, ".", ".", dirs, allRoots, allPrefixes, true)
		}
	}

	// Sort edges deterministically.
	slices.SortFunc(a.Edges, func(x, y model.Edge) int {
		if c := strings.Compare(x.From, y.From); c != 0 {
			return c
		}
		if c := strings.Compare(x.To, y.To); c != 0 {
			return c
		}
		return strings.Compare(string(x.Kind), string(y.Kind))
	})
	return a, nil
}

func (b *builder) buildProject(p *project, files []string) {
	visible := b.r.visibleProjects(p)
	scopeDir := b.scopeDirFor(p, visible)

	// Build union of known in-repo root namespaces / prefixes and check whether any visible project has external deps.
	visRoots := map[string]bool{}
	visPrefixes := map[string]bool{}
	anyExtDeps := false
	for _, vd := range visible {
		for rt := range b.roots[vd] {
			visRoots[rt] = true
		}
		for pf := range b.prefixes[vd] {
			visPrefixes[pf] = true
		}
		if vp := b.r.projs[vd]; vp != nil && vp.hasExternalDeps {
			anyExtDeps = true
		}
	}

	if p.opaque != "" {
		b.a.Tests = append(b.a.Tests, model.TestUnit{
			Eco:     Name,
			ID:      WholeUnitID(p.dir),
			Project: p.dir,
			Runner:  RunnerMix,
			Whole:   true,
		})
		b.unresolved(model.Unresolved{
			File:      p.manifestPath,
			Spec:      "mix.exs",
			Class:     model.UnresolvedUnknown,
			ScopeTier: model.TierNone,
			Detail:    p.opaque + ": the project's whole suite is one unit",
		})
	} else {
		var testUnits []string
		var helpers []string
		for _, tp := range p.testPaths {
			helper := joinDir(p.dir, path.Join(tp, "test_helper.exs"))
			if b.t.Has(helper) {
				helpers = appendUnique(helpers, helper)
			}
		}
		var supportFiles []string
		for _, f := range files {
			if isTestSupport(f, p) {
				supportFiles = appendUnique(supportFiles, f)
			}
			if isTestUnitFile(f, p) {
				b.a.Roles[f] = model.RoleTest
				testUnits = append(testUnits, f)
				b.a.Tests = append(b.a.Tests, model.TestUnit{
					Eco:     Name,
					ID:      f,
					Project: p.dir,
					Files:   []string{f},
					Runner:  RunnerMix,
				})
			}
		}
		for _, tf := range testUnits {
			for _, h := range helpers {
				b.edge(tf, h, model.EdgeImplicit, "test_helper.exs", 0)
			}
			for _, sf := range supportFiles {
				b.edge(tf, sf, model.EdgeImplicit, "test/support", 0)
			}
		}
	}

	// Emit module, protocol, resource, and dynamic edges for every Elixir file in p.
	for _, f := range files {
		b.emitFileEdges(f, p.dir, scopeDir, visible, visRoots, visPrefixes, anyExtDeps)
	}
}

func (b *builder) emitFileEdges(f, projDir, scopeDir string, visible []string, visRoots, visPrefixes map[string]bool, anyExtDeps bool) {
	sr := b.scans[f]
	if sr.Uncertain {
		b.unresolved(model.Unresolved{
			File:         f,
			Spec:         f,
			Class:        model.UnresolvedUncertainScan,
			ScopeTier:    model.TierModule,
			ScopeDir:     scopeDir,
			TriggerGlobs: elixirTriggers,
			SkipTests:    false,
			Detail:       sr.UncertainReason,
		})
	}
	for _, ref := range sr.Imports {
		switch ref.Kind {
		case model.ImportElixirAlias, model.ImportElixirImport, model.ImportElixirRequire, model.ImportElixirUse, model.ImportElixirRef:
			if ref.Dynamic {
				directive := directiveName(ref.Kind)
				spec := ref.Spec
				if spec == "" {
					spec = directive
				}
				b.unresolved(model.Unresolved{
					File:         f,
					Spec:         spec,
					Class:        model.UnresolvedDynamic,
					Line:         ref.Line,
					ScopeTier:    model.TierModule,
					ScopeDir:     scopeDir,
					TriggerGlobs: elixirTriggers,
					SkipTests:    true,
					Detail:       "dynamic " + directive + " expression",
				})
				continue
			}
			resolved := b.linkModule(f, ref.Spec, ref.Line, visible)
			if !resolved {
				// Pure namespace prefix aliases (`alias Demo.Core` when `Demo.Core.Math` exists) bind only a lexical
				// prefix and do not require `Demo.Core` to be a module itself.
				if ref.Kind == model.ImportElixirAlias && visPrefixes[ref.Spec] {
					continue
				}
				// A module under a standard-library namespace (Mix.Project, ExUnit.Case, String.Chars) that no visible
				// project defines is the standard library; one the repository defines (Mix.Tasks.MyApp.Seed) was linked.
				if exscan.IsStdlibModule(ref.Spec) {
					continue
				}
				root, _, _ := strings.Cut(ref.Spec, ".")
				if visRoots[root] || !anyExtDeps {
					detail := "unresolved Elixir module reference (may be macro-generated)"
					if ref.Kind == model.ImportElixirUse {
						detail = "unresolved use target (may be macro-generated)"
					}
					b.unresolved(model.Unresolved{
						File:         f,
						Spec:         ref.Spec,
						Class:        model.UnresolvedUnknown,
						Line:         ref.Line,
						ScopeTier:    model.TierModule,
						ScopeDir:     scopeDir,
						TriggerGlobs: elixirTriggers,
						SkipTests:    true,
						Detail:       detail,
					})
				}
			}

		case model.ImportElixirResource:
			if ref.Dynamic {
				spec := ref.Spec
				if spec == "" {
					spec = "resource"
				}
				b.unresolved(model.Unresolved{
					File:      f,
					Spec:      spec,
					Class:     model.UnresolvedDynamic,
					Line:      ref.Line,
					ScopeTier: model.TierModule,
					ScopeDir:  scopeDir,
					SkipTests: true,
					Detail:    "computed @external_resource, template, or Code file path",
				})
				continue
			}
			if ref.Suffix == "glob_rel" {
				pat := path.Clean(path.Join(path.Dir(f), ref.Spec))
				if outside(pat) {
					b.unresolved(model.Unresolved{
						File:      f,
						Spec:      ref.Spec,
						Class:     model.UnresolvedUnknown,
						Line:      ref.Line,
						ScopeTier: model.TierModule,
						ScopeDir:  scopeDir,
						SkipTests: true,
						Detail:    "embed_templates pattern escapes repository",
					})
					continue
				}
				if _, err := glob.Compile(pat); err != nil {
					b.unresolved(model.Unresolved{
						File:      f,
						Spec:      ref.Spec,
						Class:     model.UnresolvedDynamic,
						Line:      ref.Line,
						ScopeTier: model.TierModule,
						ScopeDir:  scopeDir,
						SkipTests: true,
						Detail:    "embed_templates pattern cannot be compiled: " + err.Error(),
					})
					continue
				}
				b.edge(f, pat, model.EdgePattern, ref.Spec, ref.Line)
				continue
			}
			var target string
			if ref.Suffix == "rel" {
				target = path.Clean(path.Join(path.Dir(f), ref.Spec))
			} else {
				target = path.Clean(joinDir(projDir, ref.Spec))
			}
			if outside(target) {
				b.unresolved(model.Unresolved{
					File:      f,
					Spec:      ref.Spec,
					Class:     model.UnresolvedUnknown,
					Line:      ref.Line,
					ScopeTier: model.TierModule,
					ScopeDir:  scopeDir,
					SkipTests: true,
					Detail:    "resource path escapes repository",
				})
				continue
			}
			kind := model.EdgeFixtureData
			if isElixirFile(target) {
				kind = model.EdgeImport
			}
			b.edge(f, target, kind, ref.Spec, ref.Line)
			if !b.t.Has(target) {
				b.unresolved(model.Unresolved{
					File:      f,
					Spec:      ref.Spec,
					Class:     model.UnresolvedUnknown,
					Line:      ref.Line,
					ScopeTier: model.TierNone,
					Detail:    "referenced resource file not found in tree",
				})
			}

		case model.ImportElixirDynamic:
			spec := ref.Spec
			if spec == "" {
				spec = "dynamic"
			}
			b.unresolved(model.Unresolved{
				File:         f,
				Spec:         spec,
				Class:        model.UnresolvedDynamic,
				Line:         ref.Line,
				ScopeTier:    model.TierModule,
				ScopeDir:     scopeDir,
				TriggerGlobs: elixirTriggers,
				SkipTests:    true,
				Detail:       "dynamic Elixir module dispatch or code evaluation",
			})
		}
	}
}

func (b *builder) linkModule(from, mod string, line int, visible []string) bool {
	found := false
	for _, vd := range visible {
		for _, target := range b.modFiles[vd][mod] {
			found = true
			b.edge(from, target, model.EdgeImport, mod, line)
		}
		for _, target := range b.protoImpls[vd][mod] {
			found = true
			b.edge(from, target, model.EdgeImport, mod+" (defimpl)", line)
		}
		for _, target := range b.forImpls[vd][mod] {
			found = true
			b.edge(from, target, model.EdgeImport, mod+" (defimpl for)", line)
		}
	}
	return found
}

// scopeDirFor chooses the smallest directory enclosing p and every project visible to p.
func (b *builder) scopeDirFor(p *project, visible []string) string {
	scope := p.dir
	if p.umbrellaRoot != "" {
		scope = p.umbrellaRoot
	}
	for _, vd := range visible {
		if !eco.Within(vd, scope) {
			return "."
		}
	}
	return scope
}

func (b *builder) edge(from, to string, kind model.EdgeKind, spec string, line int) {
	if from == to {
		return
	}
	k := edgeKey{from, to, kind}
	if b.seenEdge[k] {
		return
	}
	b.seenEdge[k] = true
	b.a.Edges = append(b.a.Edges, model.Edge{From: from, To: to, Kind: kind, Spec: spec, Line: line, Provenance: model.ProvScan})
}

func (b *builder) unresolved(u model.Unresolved) {
	k := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d", u.File, u.Spec, u.ScopeDir, u.Class, u.Line)
	if b.seenUnr[k] {
		return
	}
	b.seenUnr[k] = true
	b.a.Unresolved = append(b.a.Unresolved, u)
}

func isElixirFile(f string) bool {
	ext := path.Ext(f)
	return ext == ".ex" || ext == ".exs"
}

func isTemplateExt(f string) bool {
	switch path.Ext(f) {
	case ".eex", ".heex", ".leex", ".sface":
		return true
	}
	return false
}

func isErlangSrc(f string, p *project) bool {
	switch path.Ext(f) {
	case ".erl", ".hrl", ".xrl", ".yrl":
		return eco.Within(f, joinDir(p.dir, "src"))
	}
	return false
}

func inPrivDir(f string, p *project) bool {
	return eco.Within(f, joinDir(p.dir, "priv"))
}

func isHarmlessConfig(base string) bool {
	switch base {
	case ".formatter.exs", ".credo.exs", ".dialyzer_ignore.exs":
		return true
	}
	return false
}

func isConfigExs(f string, p *project, r *repo) bool {
	if path.Ext(f) != ".exs" {
		return false
	}
	if len(r.cfgFiles[f]) > 0 {
		return true
	}
	ownCfg := joinDir(p.dir, "config")
	if eco.Within(f, ownCfg) {
		return true
	}
	for cdir := range r.cfgDirOwner {
		if eco.Within(f, cdir) {
			return true
		}
	}
	return false
}

func inTestDir(f string, p *project) bool {
	for _, tp := range p.testPaths {
		td := joinDir(p.dir, tp)
		if eco.Within(f, td) {
			return true
		}
	}
	return false
}

func isTestSupport(f string, p *project) bool {
	for _, tp := range p.testPaths {
		sup := joinDir(p.dir, path.Join(tp, "support"))
		if eco.Within(f, sup) {
			return true
		}
	}
	for _, ep := range p.elixircPaths {
		if ep == "" || ep == "." || ep == "lib" {
			continue
		}
		ed := joinDir(p.dir, ep)
		if eco.Within(f, ed) {
			return true
		}
	}
	return false
}

func isTestUnitFile(f string, p *project) bool {
	base := path.Base(f)
	if base == "test_helper.exs" || isTestSupport(f, p) {
		return false
	}
	for _, tp := range p.testPaths {
		td := joinDir(p.dir, tp)
		if eco.Within(f, td) && matchTestPattern(p.testPattern, base) {
			return true
		}
	}
	return false
}

func camelCase(snake string) string {
	var sb strings.Builder
	upper := true
	for i := 0; i < len(snake); i++ {
		c := snake[i]
		if c == '_' || c == '-' {
			upper = true
			continue
		}
		if upper && c >= 'a' && c <= 'z' {
			sb.WriteByte(c - 'a' + 'A')
		} else {
			sb.WriteByte(c)
		}
		upper = false
	}
	return sb.String()
}

func appendUnique(in []string, s string) []string {
	if slices.Contains(in, s) {
		return in
	}
	return append(in, s)
}

// directiveName is the Elixir construct behind a module reference kind, for Unresolved specs and details.
func directiveName(k model.ImportKind) string {
	switch k {
	case model.ImportElixirAlias:
		return "alias"
	case model.ImportElixirImport:
		return "import"
	case model.ImportElixirRequire:
		return "require"
	case model.ImportElixirUse:
		return "use"
	default:
		return "module reference"
	}
}
