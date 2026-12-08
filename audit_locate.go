package bgraph

import (
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/qxbao/bgraph/internal/audit"
	"github.com/qxbao/bgraph/internal/dynamic/dotnetdyn"
	"github.com/qxbao/bgraph/internal/dynamic/jvmdyn"
	"github.com/qxbao/bgraph/internal/dynamic/phpdyn"
	"github.com/qxbao/bgraph/internal/dynamic/rustdyn"
	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/cpp"
	"github.com/qxbao/bgraph/internal/eco/dotnet"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/eco/jvm"
	"github.com/qxbao/bgraph/internal/eco/php"
	"github.com/qxbao/bgraph/internal/eco/rust"
	"github.com/qxbao/bgraph/internal/eco/swift"
	"github.com/qxbao/bgraph/internal/eco/zig"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/pathx"
	elixirscan "github.com/qxbao/bgraph/internal/scan/elixir"
	zigscan "github.com/qxbao/bgraph/internal/scan/zig"
	"github.com/qxbao/bgraph/internal/tree"
)

// unitMatch is one candidate attribution of a failed test case to a virtual-node test unit.
type unitMatch struct {
	unit  model.TestUnit
	file  string // repo-relative test file when known
	class string // top-level class name when known (JVM / .NET ClassFilter)
	// tests are the libtest names the failed test function may have (Rust: the case name, and the classname-qualified
	// name), matched against the kept and removed test functions of a narrowed Cargo target.
	tests []string
	// weak marks a heuristic attribution (bare names, substring search, results-directory scoping). resolve uses weak
	// matches only when no ecosystem produced a precise one, so a loose guess in one ecosystem cannot outvote or
	// muddy a precise attribution in another.
	weak bool
}

// weakened marks every match in ms as weak.
func weakened(ms []unitMatch) []unitMatch {
	for i := range ms {
		ms[i].weak = true
	}
	return ms
}

func (m unitMatch) key() [3]string {
	switch m.unit.Eco {
	case php.Name:
		return [3]string{m.unit.ID, m.file, ""}
	case jvm.Name, dotnet.Name, golang.Name:
		return [3]string{m.unit.ID, "", m.class}
	default:
		return [3]string{m.unit.ID, "", ""}
	}
}

// virtualAuditIndex resolves failures for virtual-node ecosystems (<php:...>, <jvm:...>, <dotnet:...>, <rust:...>,
// <swift:...>, <cpp:...>, <zig:...>), Go JUnit reports, and Elixir module-only ExUnit reports.
type virtualAuditIndex struct {
	root     string
	altRoots []string
	tree     tree.Tree

	phpUnits    []model.TestUnit
	phpByFile   map[string][]model.TestUnit
	phpFiles    []string
	phpProjects []string
	phpClasses  map[string][]string // lowercased FQCN or short class -> test files (built lazily)

	jvmUnits    []model.TestUnit
	jvmByDir    map[string][]model.TestUnit
	jvmFiles    []string
	jvmStems    map[string][]string // file stem -> JVM source files
	jvmProjects []string
	jvmTypes    map[string][]string // dotted top-level binary class -> source files (built lazily)

	dotnetUnits    []model.TestUnit
	dotnetByEdge   map[string][]model.TestUnit
	dotnetFiles    []string
	dotnetStems    map[string][]string
	dotnetProjects []string
	dotnetTypes    map[string][]string // namespace-qualified top-level type -> .cs files (built lazily)
	dotnetFileType map[string][]string // .cs file -> declared top-level types

	rustAnalysis *eco.Analysis
	rustUnits    []model.TestUnit
	rustFiles    []string
	rustProjects []string
	rustFns      map[string][]string // test fn name -> .rs files (built lazily)

	swiftUnits    []model.TestUnit
	swiftByFile   map[string][]model.TestUnit
	swiftFiles    []string
	swiftProjects []string

	cppUnits    []model.TestUnit
	cppByFile   map[string][]model.TestUnit
	cppFiles    []string
	cppProjects []string
	cppGTests   map[string][]string // "Suite.Test" -> source files (built lazily)

	goUnits      []model.TestUnit
	goByPkg      map[string][]model.TestUnit
	goFiles      []string
	goProjects   []string
	zigUnits     []model.TestUnit
	zigByRoot    map[string][]model.TestUnit
	zigByFile    map[string][]model.TestUnit
	zigRoots     []string
	zigFiles     []string
	zigProjects  []string
	zigTestDecls map[string][]string // Zig `test "..."` or `test Ident` name -> .zig files (built lazily)
	zigTestStems map[string][]string // .zig stem -> test-bearing .zig files (built lazily)

	elixirUnits    []model.TestUnit
	elixirByFile   map[string][]model.TestUnit
	elixirFiles    []string
	elixirProjects []string
	elixirMods     map[string][]string // "MyApp.FooTest" -> ExUnit test .exs files (built lazily)

	hasNonZigUnits bool
	nonZigProjects []string
	nonZigFiles    []string

	mappers  map[[2]string]*audit.Mapper // (ecosystem, results dir) -> mapper, so its file set is built once
	swiftSrc map[string]string           // .swift file -> content (read lazily, once)
	asmNames map[string][]model.TestUnit // lowercased assembly name -> .NET units (built lazily)
}

func newVirtualAuditIndex(root string, altRoots []string, an *analyzed) *virtualAuditIndex {
	ix := &virtualAuditIndex{
		root:           root,
		altRoots:       altRoots,
		tree:           an.Tree,
		phpByFile:      map[string][]model.TestUnit{},
		jvmByDir:       map[string][]model.TestUnit{},
		jvmStems:       map[string][]string{},
		dotnetByEdge:   map[string][]model.TestUnit{},
		dotnetStems:    map[string][]string{},
		dotnetFileType: map[string][]string{},
		swiftByFile:    map[string][]model.TestUnit{},
		cppByFile:      map[string][]model.TestUnit{},
		goByPkg:        map[string][]model.TestUnit{},
		mappers:        map[[2]string]*audit.Mapper{},
	}

	var phpAn, dotnetAn, swiftAn, cppAn, zigAn, elixirAn *eco.Analysis
	for _, a := range an.Analyses {
		for _, p := range a.Projects {
			if p.Eco != zig.Name {
				ix.nonZigProjects = addUniqueStr(ix.nonZigProjects, normDir(p.Dir))
			}
		}
		for _, u := range a.Tests {
			if u.Eco != zig.Name {
				ix.hasNonZigUnits = true
				ix.nonZigProjects = addUniqueStr(ix.nonZigProjects, normDir(u.Project))
				for _, f := range u.Files {
					if !strings.HasPrefix(f, "<") {
						ix.nonZigFiles = addUniqueStr(ix.nonZigFiles, f)
					}
				}
			}
			switch u.Eco {
			case php.Name:
				phpAn = a
				ix.phpUnits = append(ix.phpUnits, u)
				ix.phpProjects = addUniqueStr(ix.phpProjects, u.Project)
			case jvm.Name:
				ix.jvmUnits = append(ix.jvmUnits, u)
				d := normDir(u.Project)
				ix.jvmByDir[d] = append(ix.jvmByDir[d], u)
				ix.jvmProjects = addUniqueStr(ix.jvmProjects, d)
			case dotnet.Name:
				dotnetAn = a
				ix.dotnetUnits = append(ix.dotnetUnits, u)
				ix.dotnetProjects = addUniqueStr(ix.dotnetProjects, normDir(u.Project))
			case rust.Name:
				ix.rustAnalysis = a
				ix.rustUnits = append(ix.rustUnits, u)
				ix.rustProjects = addUniqueStr(ix.rustProjects, normDir(u.Project))
			case swift.Runner:
				swiftAn = a
				ix.swiftUnits = append(ix.swiftUnits, u)
				ix.swiftProjects = addUniqueStr(ix.swiftProjects, normDir(u.Project))
			case cpp.Name:
				cppAn = a
				ix.cppUnits = append(ix.cppUnits, u)
				ix.cppProjects = addUniqueStr(ix.cppProjects, normDir(u.Project))
			case golang.Name:
				ix.goUnits = append(ix.goUnits, u)
				if u.Package != "" {
					ix.goByPkg[u.Package] = append(ix.goByPkg[u.Package], u)
				}
				ix.goProjects = addUniqueStr(ix.goProjects, normDir(u.Project))
			case zig.Name:
				zigAn = a
				ix.zigUnits = append(ix.zigUnits, u)
				ix.zigProjects = addUniqueStr(ix.zigProjects, normDir(u.Project))
			case elixir.Name:
				elixirAn = a
				ix.elixirUnits = append(ix.elixirUnits, u)
				ix.elixirProjects = addUniqueStr(ix.elixirProjects, normDir(u.Project))
			}
		}
	}

	if len(ix.phpUnits) > 0 && phpAn != nil {
		byNode := map[string]model.TestUnit{}
		for _, u := range ix.phpUnits {
			for _, n := range u.Files {
				byNode[n] = u
			}
		}
		for _, e := range phpAn.Edges {
			if u, ok := byNode[e.From]; ok && an.Tree.Has(e.To) {
				ix.phpByFile[e.To] = addUniqueUnit(ix.phpByFile[e.To], u)
			}
		}
		for _, f := range an.Tree.Files() {
			if strings.HasSuffix(strings.ToLower(f), ".php") {
				if phpAn.Roles[f] == model.RoleTest || isPHPTestPath(f) {
					ix.phpFiles = append(ix.phpFiles, f)
				}
			}
		}
	}

	if len(ix.jvmUnits) > 0 {
		for _, f := range an.Tree.Files() {
			if isJVMSource(f) {
				ix.jvmFiles = append(ix.jvmFiles, f)
				stem := strings.TrimSuffix(path.Base(f), path.Ext(f))
				ix.jvmStems[stem] = append(ix.jvmStems[stem], f)
			}
		}
	}

	if len(ix.dotnetUnits) > 0 {
		if dotnetAn != nil {
			byNode := map[string]model.TestUnit{}
			for _, u := range ix.dotnetUnits {
				for _, n := range u.Files {
					byNode[n] = u
				}
			}
			for _, e := range dotnetAn.Edges {
				if u, ok := byNode[e.From]; ok && an.Tree.Has(e.To) {
					ix.dotnetByEdge[e.To] = addUniqueUnit(ix.dotnetByEdge[e.To], u)
				}
			}
		}
		for _, f := range an.Tree.Files() {
			ext := strings.ToLower(path.Ext(f))
			if ext == ".cs" || ext == ".fs" || ext == ".vb" {
				ix.dotnetFiles = append(ix.dotnetFiles, f)
				if ext == ".cs" {
					base := strings.TrimSuffix(path.Base(f), path.Ext(f))
					ix.dotnetStems[base] = append(ix.dotnetStems[base], f)
					if i := strings.IndexByte(base, '.'); i > 0 {
						ix.dotnetStems[base[:i]] = append(ix.dotnetStems[base[:i]], f)
					}
				}
			}
		}
	}

	if len(ix.rustUnits) > 0 {
		for _, f := range an.Tree.Files() {
			if strings.HasSuffix(f, ".rs") {
				ix.rustFiles = append(ix.rustFiles, f)
			}
		}
	}

	if len(ix.swiftUnits) > 0 && swiftAn != nil {
		implicit := map[string][]string{}
		for _, e := range swiftAn.Edges {
			if e.Kind == model.EdgeImplicit {
				implicit[e.From] = append(implicit[e.From], e.To)
			}
		}
		for _, u := range ix.swiftUnits {
			_, target, _ := swift.ParseUnitID(u.ID)
			if target != "" {
				for _, node := range u.Files {
					for _, f := range implicit[node] {
						if swiftAn.Roles[f] == model.RoleTest {
							ix.swiftByFile[f] = addUniqueUnit(ix.swiftByFile[f], u)
						}
					}
				}
			}
		}
		for _, f := range an.Tree.Files() {
			if strings.HasSuffix(f, ".swift") {
				ix.swiftFiles = append(ix.swiftFiles, f)
			}
		}
	}

	if len(ix.cppUnits) > 0 && cppAn != nil {
		edges := map[string][]string{}
		for _, e := range cppAn.Edges {
			edges[e.From] = append(edges[e.From], e.To)
		}
		for _, u := range ix.cppUnits {
			for _, node := range u.Files {
				for _, dep := range edges[node] {
					if an.Tree.Has(dep) && isCPPSource(dep) {
						ix.cppByFile[dep] = addUniqueUnit(ix.cppByFile[dep], u)
					}
					if strings.HasPrefix(dep, "<cpp:") && strings.Contains(dep, "::target:") {
						for _, f := range edges[dep] {
							if an.Tree.Has(f) && isCPPSource(f) {
								ix.cppByFile[f] = addUniqueUnit(ix.cppByFile[f], u)
							}
						}
					}
				}
			}
		}
		for _, f := range an.Tree.Files() {
			if isCPPSource(f) {
				ix.cppFiles = append(ix.cppFiles, f)
			}
		}
	}

	if len(ix.goUnits) > 0 {
		for _, f := range an.Tree.Files() {
			if strings.HasSuffix(f, "_test.go") {
				ix.goFiles = append(ix.goFiles, f)
			}
		}
	}

	if len(ix.zigUnits) > 0 {
		ix.zigByRoot = map[string][]model.TestUnit{}
		ix.zigByFile = map[string][]model.TestUnit{}
		var zigEdges map[string][]string
		var zigUnitRoots map[string][]string
		if zigAn != nil {
			zigEdges = map[string][]string{}
			zigUnitRoots = map[string][]string{}
			for _, e := range zigAn.Edges {
				if strings.HasPrefix(e.From, "<zig:") && !strings.HasPrefix(e.To, "<") &&
					strings.HasSuffix(e.To, ".zig") && path.Base(e.To) != "build.zig" {
					zigUnitRoots[e.From] = addUniqueStr(zigUnitRoots[e.From], e.To)
					continue
				}
				if !strings.HasPrefix(e.From, "<") && !strings.HasPrefix(e.To, "<") &&
					strings.HasSuffix(e.From, ".zig") && strings.HasSuffix(e.To, ".zig") && path.Base(e.To) != "build.zig" {
					zigEdges[e.From] = append(zigEdges[e.From], e.To)
				}
			}
		}
		for _, u := range ix.zigUnits {
			var roots []string
			for _, node := range u.Files {
				for _, rf := range zigUnitRoots[node] {
					if an.Tree.Has(rf) {
						roots = addUniqueStr(roots, rf)
					}
				}
			}
			if len(roots) == 0 {
				dir, relTarget, ok := zig.ParseUnitID(u.ID)
				if ok && relTarget != "" {
					cleanRel := path.Clean(relTarget)
					cand := cleanRel
					if d := normDir(dir); d != "." {
						cand = path.Join(d, cleanRel)
					}
					if an.Tree.Has(cand) {
						roots = append(roots, cand)
					} else if an.Tree.Has(cleanRel) {
						roots = append(roots, cleanRel)
					}
				}
			}
			for _, rootFile := range roots {
				ix.zigByRoot[rootFile] = addUniqueUnit(ix.zigByRoot[rootFile], u)
				ix.zigRoots = addUniqueStr(ix.zigRoots, rootFile)
				seen := map[string]bool{rootFile: true}
				queue := []string{rootFile}
				for len(queue) > 0 {
					cur := queue[0]
					queue = queue[1:]
					ix.zigByFile[cur] = addUniqueUnit(ix.zigByFile[cur], u)
					for _, dep := range zigEdges[cur] {
						if !seen[dep] && an.Tree.Has(dep) {
							seen[dep] = true
							queue = append(queue, dep)
						}
					}
				}
			}
		}
		slices.Sort(ix.zigRoots)
		for _, f := range an.Tree.Files() {
			if strings.HasSuffix(f, ".zig") && path.Base(f) != "build.zig" &&
				(len(ix.zigByFile[f]) > 0 || len(nearestUnits(ix.zigUnits, f)) > 0) {
				ix.zigFiles = append(ix.zigFiles, f)
			}
		}
	}

	if len(ix.elixirUnits) > 0 {
		ix.elixirByFile = map[string][]model.TestUnit{}
		for _, u := range ix.elixirUnits {
			for _, f := range u.Files {
				if !strings.HasPrefix(f, "<") {
					ix.elixirByFile[f] = addUniqueUnit(ix.elixirByFile[f], u)
				}
			}
		}
		for _, f := range an.Tree.Files() {
			if !strings.HasSuffix(f, ".exs") || path.Base(f) == "mix.exs" {
				continue
			}
			near := nearestUnits(ix.elixirUnits, f)
			if len(near) == 0 {
				continue
			}
			hasWhole := slices.ContainsFunc(near, func(u model.TestUnit) bool { return u.Whole })
			if hasWhole || (elixirAn != nil && elixirAn.Roles[f] == model.RoleTest) || strings.HasSuffix(f, "_test.exs") || ix.elixirByFile[f] != nil {
				ix.elixirFiles = append(ix.elixirFiles, f)
			}
		}
	}

	return ix
}

// mapper returns the (cached) file mapper of one ecosystem for one results directory. audit.Mapper builds its file set
// on first use, so reusing it across failures keeps mapping linear in the number of failures.
func (ix *virtualAuditIndex) mapper(ecoName string, known, projects []string, resDir string) *audit.Mapper {
	k := [2]string{ecoName, resDir}
	if m := ix.mappers[k]; m != nil {
		return m
	}
	m := &audit.Mapper{
		Root:       ix.root,
		AltRoots:   ix.altRoots,
		ResultsDir: resDir,
		Known:      known,
		Projects:   projects,
	}
	ix.mappers[k] = m
	return m
}

// resolve maps one failure to its candidate virtual-node units across all active virtual-node ecosystems.
//
// Precedence: precise attributions (an explicit file, a qualified class or package, a registered test name) from any
// ecosystem win; a file candidate that is ambiguous within one ecosystem only makes the failure ambiguous when no
// ecosystem attributes it precisely; weak heuristic matches are used only when neither applies. Pooling every
// resolver's guesses would let a loose match in one ecosystem turn a real miss in another into "ambiguous".
func (ix *virtualAuditIndex) resolve(f audit.Failure, format, resDir string) ([]unitMatch, bool) {
	if format == audit.FormatTRX {
		ms, amb := ix.resolveDotnet(f, resDir, true)
		return dedupMatches(ms), amb
	}
	if format != "" && format != audit.FormatJUnit {
		return nil, false
	}
	var precise, weak []unitMatch
	ambiguous := false
	for _, fn := range []func(audit.Failure, string) ([]unitMatch, bool){
		ix.resolveGoJUnit,
		ix.resolvePHP,
		ix.resolveJVM,
		func(f audit.Failure, resDir string) ([]unitMatch, bool) { return ix.resolveDotnet(f, resDir, false) },
		ix.resolveRust,
		ix.resolveSwift,
		ix.resolveCPP,
		ix.resolveZig,
		ix.resolveElixir,
	} {
		ms, amb := fn(f, resDir)
		ambiguous = ambiguous || amb
		for _, m := range ms {
			if m.weak {
				weak = append(weak, m)
			} else {
				precise = append(precise, m)
			}
		}
	}
	switch {
	case len(precise) > 0:
		return dedupMatches(precise), false
	case ambiguous:
		return nil, true
	}
	return dedupMatches(weak), false
}

// ---------------------------------------------------------------------------------------------------------------------------
// PHP

var phpAuditDeclRe = regexp.MustCompile(`(?im)^[\t ]*(?:<\?php[\t ]*)?(?:namespace[\t ]+([A-Za-z_\x80-\xff][A-Za-z0-9_\x80-\xff]*(?:\\[A-Za-z_\x80-\xff][A-Za-z0-9_\x80-\xff]*)*)[\t ]*[;{]|(?:(?:abstract|final|readonly)[\t ]+)*class[\t ]+([A-Za-z_\x80-\xff][A-Za-z0-9_\x80-\xff]*))`)

func (ix *virtualAuditIndex) resolvePHP(f audit.Failure, resDir string) ([]unitMatch, bool) {
	if len(ix.phpUnits) == 0 {
		return nil, false
	}
	m := ix.mapper("php", ix.phpFiles, ix.phpProjects, resDir)
	file, out := m.Map(f.Candidates)
	if out == audit.Ambiguous {
		return nil, true
	}
	if out == audit.Mapped {
		return ix.phpMatchesForFiles([]string{file}), false
	}
	cls := normPHPClass(f.Classname)
	if cls == "" && strings.Contains(f.Test, "::") {
		left, _, _ := strings.Cut(f.Test, "::")
		cls = normPHPClass(left)
	}
	if cls == "" {
		return nil, false
	}
	ix.ensurePHPClasses()
	files := ix.phpClasses[cls]
	if !strings.Contains(cls, `\`) {
		// A bare class name (no namespace) can equally be a test name of another ecosystem.
		if len(files) == 0 {
			files = ix.phpClasses["short:"+cls]
		}
		return weakened(ix.phpMatchesForFiles(files)), false
	}
	return ix.phpMatchesForFiles(files), false
}

func (ix *virtualAuditIndex) phpMatchesForFiles(files []string) []unitMatch {
	var out []unitMatch
	for _, f := range files {
		units := ix.phpByFile[f]
		if len(units) == 0 {
			units = nearestUnits(ix.phpUnits, f)
		}
		for _, u := range units {
			out = append(out, unitMatch{unit: u, file: f})
		}
	}
	return out
}

func (ix *virtualAuditIndex) ensurePHPClasses() {
	if ix.phpClasses != nil {
		return
	}
	ix.phpClasses = map[string][]string{}
	for _, f := range ix.phpFiles {
		b, err := ix.tree.Read(f)
		if err != nil {
			continue
		}
		ns := ""
		for _, m := range phpAuditDeclRe.FindAllSubmatch(b, -1) {
			if len(m[2]) == 0 {
				ns = strings.ToLower(string(m[1]))
				continue
			}
			short := strings.ToLower(string(m[2]))
			fq := short
			if ns != "" {
				fq = ns + `\` + short
			}
			ix.phpClasses[fq] = addUniqueStr(ix.phpClasses[fq], f)
			ix.phpClasses["short:"+short] = addUniqueStr(ix.phpClasses["short:"+short], f)
		}
	}
}

func normPHPClass(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "::"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimPrefix(s, `\`)
	// PHPUnit writes dotted classnames in JUnit classname="Tests.Unit.FooTest" when class attr is absent.
	s = strings.ReplaceAll(s, ".", `\`)
	if s == "" || strings.ContainsAny(s, " \t/()") {
		return ""
	}
	return strings.ToLower(s)
}

func isPHPTestPath(p string) bool {
	l := strings.ToLower(p)
	if strings.HasSuffix(l, "test.php") {
		return true
	}
	for _, seg := range strings.Split(path.Dir(l), "/") {
		if seg == "test" || seg == "tests" || seg == "spec" || seg == "specs" {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------------------------------------------------------
// JVM

var jvmJUnit4CaseRe = regexp.MustCompile(`^[^()]+\(([A-Za-z_$][A-Za-z0-9_.$]*)\)$`)

func (ix *virtualAuditIndex) resolveJVM(f audit.Failure, resDir string) ([]unitMatch, bool) {
	if len(ix.jvmUnits) == 0 {
		return nil, false
	}
	m := ix.mapper("jvm", ix.jvmFiles, ix.jvmProjects, resDir)
	file, out := m.Map(f.Candidates)
	if out == audit.Ambiguous {
		return nil, true
	}
	topCls := parseJVMTopClass(f)
	if out == audit.Mapped {
		return ix.jvmMatchesForFiles([]string{file}, topCls), false
	}

	// Gradle project task failure (e.g. ":core:api:test").
	for _, cand := range []string{f.Classname, f.Suite} {
		if pp, ok := parseGradleTaskProject(cand); ok {
			var ms []unitMatch
			for _, u := range ix.jvmUnits {
				if u.Runner == jvm.RunnerGradle && u.Package == pp {
					ms = append(ms, unitMatch{unit: u})
				}
			}
			if len(ms) > 0 {
				return ms, false
			}
		}
	}

	if topCls == "" {
		return nil, false
	}
	files := ix.locateJVMClassFiles(topCls)
	ms := ix.jvmMatchesForFiles(files, topCls)
	if !strings.Contains(topCls, ".") {
		// A class in the default package is indistinguishable from a bare test name of another ecosystem.
		ms = weakened(ms)
	}
	return ms, false
}

func (ix *virtualAuditIndex) jvmMatchesForFiles(files []string, topCls string) []unitMatch {
	var out []unitMatch
	for _, f := range files {
		cls := topCls
		if cls == "" {
			if b, err := ix.tree.Read(f); err == nil {
				if ts, ok := jvmdyn.TopLevelTypes(f, b); ok && len(ts) == 1 {
					cls = ts[0]
				} else if pkg, ok := jvmdyn.PackageName(f, b); ok {
					stem := strings.TrimSuffix(path.Base(f), path.Ext(f))
					if pkg != "" {
						cls = pkg + "." + stem
					} else {
						cls = stem
					}
				}
			}
		}
		for _, u := range ix.nearestJVMUnits(f) {
			out = append(out, unitMatch{unit: u, file: f, class: cls})
		}
	}
	return out
}

func (ix *virtualAuditIndex) nearestJVMUnits(file string) []model.TestUnit {
	for d := path.Dir(file); ; d = path.Dir(d) {
		if us := ix.jvmByDir[d]; len(us) > 0 {
			return us
		}
		if d == "." || d == "/" || d == "" {
			return nil
		}
	}
}

func (ix *virtualAuditIndex) locateJVMClassFiles(topCls string) []string {
	pkg, cls := splitDotLast(topCls)
	pkgPath := strings.ReplaceAll(pkg, ".", "/")
	var stemHits []string
	for _, p := range ix.jvmStems[cls] {
		d := path.Dir(p)
		if pkgPath == "" || d == pkgPath || strings.HasSuffix(d, "/"+pkgPath) {
			stemHits = append(stemHits, p)
		}
	}
	if testHits := preferJVMTestPaths(stemHits); len(testHits) > 0 {
		return testHits
	}
	ix.ensureJVMTypes()
	typeHits := ix.jvmTypes[topCls]
	if testHits := preferJVMTestPaths(typeHits); len(testHits) > 0 {
		return testHits
	}
	if len(typeHits) > 0 {
		return typeHits
	}
	return stemHits
}

func (ix *virtualAuditIndex) ensureJVMTypes() {
	if ix.jvmTypes != nil {
		return
	}
	ix.jvmTypes = map[string][]string{}
	for _, f := range ix.jvmFiles {
		b, err := ix.tree.Read(f)
		if err != nil {
			continue
		}
		if ts, ok := jvmdyn.TopLevelTypes(f, b); ok {
			for _, t := range ts {
				ix.jvmTypes[t] = addUniqueStr(ix.jvmTypes[t], f)
			}
		}
	}
}

func parseJVMTopClass(f audit.Failure) string {
	for _, raw := range append([]string{f.Classname, f.Suite}, f.Candidates...) {
		s := strings.TrimSpace(raw)
		if s == "" || strings.ContainsAny(s, " \t/\\:") || isJVMSource(s) {
			continue
		}
		s = jvmdyn.TopLevel(s)
		if strings.Contains(s, ".") && isDottedIdent(s) {
			return s
		}
	}
	for _, raw := range []string{f.Classname, f.Suite} {
		s := jvmdyn.TopLevel(strings.TrimSpace(raw))
		if s != "" && !strings.ContainsAny(s, " \t/\\:") && isDottedIdent(s) {
			return s
		}
	}
	if m := jvmJUnit4CaseRe.FindStringSubmatch(strings.TrimSpace(f.Case)); m != nil {
		return jvmdyn.TopLevel(m[1])
	}
	if m := jvmJUnit4CaseRe.FindStringSubmatch(strings.TrimSpace(f.Test)); m != nil {
		return jvmdyn.TopLevel(m[1])
	}
	return ""
}

func parseGradleTaskProject(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, ":") || strings.ContainsAny(s, " \t/\\") {
		return "", false
	}
	i := strings.LastIndexByte(s, ':')
	task := s[i+1:]
	if task == "" {
		return "", false
	}
	if i == 0 {
		if strings.HasSuffix(strings.ToLower(task), "test") {
			return ":", true
		}
		return "", false
	}
	return s[:i], true
}

func preferJVMTestPaths(files []string) []string {
	var tests []string
	for _, p := range files {
		if jvm.TestRoot(p) || isTestDirPath(p) {
			tests = append(tests, p)
		}
	}
	return tests
}

func isJVMSource(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".java", ".kt", ".groovy", ".scala":
		return true
	}
	return false
}

// ---------------------------------------------------------------------------------------------------------------------------
// .NET

var dotnetFallbackDeclRe = regexp.MustCompile(`(?m)^[ \t]*namespace[ \t]+([\w.]+)|\b(?:class|struct|record)[ \t]+([A-Za-z_]\w*)`)

func (ix *virtualAuditIndex) resolveDotnet(f audit.Failure, resDir string, isTRX bool) ([]unitMatch, bool) {
	if len(ix.dotnetUnits) == 0 {
		return nil, false
	}
	topCls := dotnetdyn.TopLevelClass(cleanAssemblyQual(f.Classname))
	if topCls == "" {
		for _, c := range f.Candidates {
			s := dotnetdyn.TopLevelClass(cleanAssemblyQual(c))
			if strings.Contains(s, ".") && !strings.ContainsAny(s, " \t/\\:") && strings.ToLower(path.Ext(s)) != ".cs" {
				topCls = s
				break
			}
		}
	}
	if !isTRX {
		m := ix.mapper("dotnet", ix.dotnetFiles, ix.dotnetProjects, resDir)
		file, out := m.Map(f.Candidates)
		if out == audit.Ambiguous {
			return nil, true
		}
		if out == audit.Mapped {
			return ix.dotnetMatchesForFiles([]string{file}, topCls), false
		}
	}

	if topCls != "" && !strings.ContainsAny(topCls, " \t/\\:") {
		files, resolvedCls := ix.locateDotnetClassFiles(topCls)
		if len(files) > 0 {
			ms := ix.dotnetMatchesForFiles(files, resolvedCls)
			if len(ms) > 1 && f.Storage != "" {
				if narrowed := ix.filterDotnetByStorage(ms, f.Storage); len(narrowed) > 0 {
					ms = narrowed
				}
			}
			if !strings.Contains(resolvedCls, ".") {
				// A type without namespace is indistinguishable from a bare test name of another ecosystem.
				ms = weakened(ms)
			}
			return ms, false
		}
	}

	if f.Storage != "" {
		return ix.dotnetMatchesFromStorage(f.Storage, topCls), false
	}
	return nil, false
}

func (ix *virtualAuditIndex) dotnetMatchesForFiles(files []string, topCls string) []unitMatch {
	var out []unitMatch
	for _, f := range files {
		cls := topCls
		if cls == "" {
			if ts := ix.dotnetDeclaredTypes(f); len(ts) == 1 {
				cls = ts[0]
			}
		}
		units := ix.dotnetOwners(f)
		for _, u := range units {
			out = append(out, unitMatch{unit: u, file: f, class: cls})
		}
	}
	return out
}

func (ix *virtualAuditIndex) dotnetOwners(file string) []model.TestUnit {
	if us := nearestUnits(ix.dotnetUnits, file); len(us) > 0 {
		return us
	}
	return ix.dotnetByEdge[file]
}

func (ix *virtualAuditIndex) locateDotnetClassFiles(topCls string) ([]string, string) {
	// Try exact topCls first, then progressively outer prefixes in case nested types were joined with '.'.
	segs := strings.Split(topCls, ".")
	for k := len(segs); k >= 1; k-- {
		cand := dotnetdyn.TopLevelClass(strings.Join(segs[:k], "."))
		_, stem := splitDotLast(cand)
		var hits []string
		for _, p := range ix.dotnetStems[stem] {
			if slices.Contains(ix.dotnetDeclaredTypes(p), cand) {
				hits = append(hits, p)
			}
		}
		if len(hits) > 0 {
			return hits, cand
		}
	}
	ix.ensureDotnetTypes()
	for k := len(segs); k >= 1; k-- {
		cand := dotnetdyn.TopLevelClass(strings.Join(segs[:k], "."))
		if hits := ix.dotnetTypes[cand]; len(hits) > 0 {
			return hits, cand
		}
	}
	return nil, topCls
}

func (ix *virtualAuditIndex) dotnetDeclaredTypes(file string) []string {
	if ts, ok := ix.dotnetFileType[file]; ok {
		return ts
	}
	b, err := ix.tree.Read(file)
	if err != nil {
		ix.dotnetFileType[file] = nil
		return nil
	}
	if ts, ok := dotnetdyn.TopLevelTypes(file, b); ok {
		ix.dotnetFileType[file] = ts
		return ts
	}
	// Fallback when conditional compilation (#if) makes TopLevelTypes conservative.
	var ts []string
	ns := ""
	for _, m := range dotnetFallbackDeclRe.FindAllSubmatch(b, -1) {
		if len(m[1]) > 0 {
			ns = string(m[1])
			continue
		}
		name := string(m[2])
		if ns != "" {
			name = ns + "." + name
		}
		ts = addUniqueStr(ts, name)
	}
	ix.dotnetFileType[file] = ts
	return ts
}

func (ix *virtualAuditIndex) ensureDotnetTypes() {
	if ix.dotnetTypes != nil {
		return
	}
	ix.dotnetTypes = map[string][]string{}
	for _, f := range ix.dotnetFiles {
		if strings.ToLower(path.Ext(f)) != ".cs" {
			continue
		}
		for _, t := range ix.dotnetDeclaredTypes(f) {
			ix.dotnetTypes[t] = addUniqueStr(ix.dotnetTypes[t], f)
		}
	}
}

func (ix *virtualAuditIndex) filterDotnetByStorage(ms []unitMatch, storage string) []unitMatch {
	byStorage := ix.dotnetMatchesFromStorage(storage, "")
	if len(byStorage) == 0 {
		return nil
	}
	allowed := map[string]bool{}
	for _, s := range byStorage {
		allowed[s.unit.ID] = true
	}
	var kept []unitMatch
	for _, m := range ms {
		if allowed[m.unit.ID] {
			kept = append(kept, m)
		}
	}
	return kept
}

func (ix *virtualAuditIndex) dotnetMatchesFromStorage(storage, topCls string) []unitMatch {
	relInRepo, inRepo := ix.repoRelPath(storage)
	norm := path.Clean(strings.ReplaceAll(strings.TrimSpace(storage), "\\", "/"))
	// Prefer exact assembly-stem match (<Stem>.dll -> <Stem>.csproj/.fsproj/.vbproj) so an output folder like
	// artifacts/bin/Sub.Tests/Sub.Tests.dll is not claimed by an unrelated root project at ".".
	base := path.Base(norm)
	ext := strings.ToLower(path.Ext(base))
	if ext == ".dll" || ext == ".exe" {
		stem := base[:len(base)-len(ext)]
		byStem := slices.Clone(ix.dotnetAssemblyUnits(stem))
		if len(byStem) > 1 && inRepo {
			if narrowed := nearestUnits(byStem, relInRepo); len(narrowed) > 0 {
				byStem = narrowed
			}
		}
		if len(byStem) > 0 {
			out := make([]unitMatch, len(byStem))
			for i, u := range byStem {
				out[i] = unitMatch{unit: u, class: topCls}
			}
			return out
		}
	}
	// No project builds an assembly of that name. Attribute by location only when the assembly sits in a project's own
	// bin/ or obj/ folder: with a shared output root (artifacts/bin/..., UseArtifactsOutput, a custom OutDir) the nearest
	// project is an unrelated one, and guessing it would hide a miss or report one against the wrong unit.
	if owner, ok := dotnetOutputOwner(relInRepo); inRepo && ok {
		var out []unitMatch
		for _, u := range ix.dotnetUnits {
			if normDir(u.Project) == owner {
				out = append(out, unitMatch{unit: u, class: topCls})
			}
		}
		return out
	}
	return nil
}

// dotnetOutputOwner returns the directory that contains the first bin/ or obj/ segment of a repo-relative output path
// (tests/A.Tests/bin/Debug/net8.0/A.dll -> tests/A.Tests). ok is false when the path has no such segment.
func dotnetOutputOwner(rel string) (string, bool) {
	segs := strings.Split(rel, "/")
	for i, s := range segs[:max(len(segs)-1, 0)] {
		if l := strings.ToLower(s); l == "bin" || l == "obj" {
			if i == 0 {
				return ".", true
			}
			return path.Join(segs[:i]...), true
		}
	}
	return "", false
}

var dotnetAssemblyNameRe = regexp.MustCompile(`(?is)<AssemblyName>\s*([^<]*?)\s*</AssemblyName>`)

// dotnetAssemblyUnits returns the .NET units whose project builds the assembly name (case-insensitive): the project
// file stem, or a literal <AssemblyName> in the project file.
func (ix *virtualAuditIndex) dotnetAssemblyUnits(name string) []model.TestUnit {
	if ix.asmNames == nil {
		ix.asmNames = map[string][]model.TestUnit{}
		for _, u := range ix.dotnetUnits {
			pbase := path.Base(u.Package)
			names := []string{strings.TrimSuffix(pbase, path.Ext(pbase))}
			if b, err := ix.tree.Read(u.Package); err == nil {
				for _, m := range dotnetAssemblyNameRe.FindAllSubmatch(b, -1) {
					if n := string(m[1]); n != "" && !strings.Contains(n, "$(") {
						names = append(names, n)
					}
				}
			}
			for _, n := range names {
				k := strings.ToLower(n)
				ix.asmNames[k] = addUniqueUnit(ix.asmNames[k], u)
			}
		}
	}
	return ix.asmNames[strings.ToLower(name)]
}

func cleanAssemblyQual(s string) string {
	cls, _, _ := strings.Cut(s, ",")
	return strings.TrimSpace(cls)
}

// ---------------------------------------------------------------------------------------------------------------------------
// Rust

var (
	rustAuditDocRe  = regexp.MustCompile(`^\s*(\S+\.rs)\s+-\s+.*\(line\s+\d+\)`)
	rustAuditFnRe   = regexp.MustCompile(`(?m)#\s*!?\[\s*[A-Za-z0-9_:]*[Tt][Ee][Ss][Tt][A-Za-z0-9_:()=", \t]*\]\s*(?:(?:#\[[^\]]*\]|pub|async|unsafe|extern\s+"[^"]*")\s*)*fn\s+(?:r#)?([A-Za-z_][A-Za-z0-9_]*)`)
	rustAuditCaseRe = regexp.MustCompile(`^case_\d+$`)
)

func (ix *virtualAuditIndex) resolveRust(f audit.Failure, resDir string) ([]unitMatch, bool) {
	ms, amb := ix.resolveRustUnits(f, resDir)
	if names := rustTestNames(f); len(names) > 0 {
		for i := range ms {
			ms[i].tests = names
		}
	}
	return ms, amb
}

// rustTestNames are the libtest names a failure may stand for: the case (nextest and libtest's integration tests report
// the full path) and, when the classname is a module path (libtest's JUnit splits a unit test's path into classname and
// name), the qualified name.
func rustTestNames(f audit.Failure) []string {
	var out []string
	for _, s := range []string{f.Case, f.Test} {
		if s = strings.TrimSpace(s); s != "" && !strings.ContainsAny(s, " \t") {
			out = addUniqueStr(out, s)
		}
	}
	if cls, c := strings.TrimSpace(f.Classname), strings.TrimSpace(f.Case); cls != "" && c != "" && !strings.ContainsAny(cls, " \t/") {
		switch cls {
		case "crate", "integration", "unknown":
		default:
			out = addUniqueStr(out, cls+"::"+c)
		}
	}
	return out
}

func (ix *virtualAuditIndex) resolveRustUnits(f audit.Failure, resDir string) ([]unitMatch, bool) {
	if len(ix.rustUnits) == 0 || ix.rustAnalysis == nil {
		return nil, false
	}

	// 1. Direct file candidate (e.g. cargo2junit or custom JUnit with file="...").
	m := ix.mapper("rust", ix.rustFiles, ix.rustProjects, resDir)
	file, out := m.Map(f.Candidates)
	if out == audit.Ambiguous {
		return nil, true
	}
	if out == audit.Mapped {
		if rustAuditDocRe.MatchString(f.Case) || rustAuditDocRe.MatchString(f.Test) {
			return ix.rustDocMatches([]string{file}), false
		}
		return ix.rustOwnerMatches([]string{file}), false
	}

	// 2. Doc-test name: "src/lib.rs - ... (line N)".
	for _, s := range []string{f.Case, f.Test} {
		if dm := rustAuditDocRe.FindStringSubmatch(s); dm != nil {
			var files []string
			for _, rf := range ix.rustFiles {
				if rf == dm[1] || strings.HasSuffix(rf, "/"+dm[1]) {
					files = append(files, rf)
				}
			}
			if ms := ix.rustDocMatches(files); len(ms) > 0 {
				return ms, false
			}
		}
	}

	// 3. cargo nextest binary-ID in classname (or qualified testsuite name "<crate>::<target>").
	nextestCands := nonEmptyUnique(f.Classname)
	if strings.Contains(f.Suite, "::") {
		nextestCands = nonEmptyUnique(append(nextestCands, f.Suite)...)
	}
	for _, cand := range nextestCands {
		if ms := ix.matchNextestBinaryID(cand); len(ms) > 0 {
			return ms, false
		}
	}

	// 4. Function name lookup across .rs files (cargo2junit / libtest XML where classname is module path).
	if leaf := rustLeafFn(firstNonEmptyStr(f.Case, f.Test)); leaf != "" {
		ix.ensureRustFns()
		files := ix.rustFns[leaf]
		ms := ix.rustOwnerMatches(files)
		if len(ms) > 1 {
			qual := strings.ToLower(strings.ReplaceAll(f.Classname+"::"+f.Suite+"::"+f.Test, "-", "_"))
			var narrowed []unitMatch
			for _, m := range ms {
				crate := strings.ToLower(strings.ReplaceAll(m.unit.Package, "-", "_"))
				if crate != "" && strings.Contains(qual, crate) {
					narrowed = append(narrowed, m)
				}
			}
			if len(narrowed) > 0 {
				ms = narrowed
			}
		}
		if len(ms) > 0 {
			// A bare function name can also be a test name of another ecosystem.
			return weakened(ms), false
		}
	}

	// 5. Bare <testsuite name="<crate>"> fallback: never assume ::lib alone when the crate also has bin/test targets.
	if suite := strings.TrimSpace(f.Suite); suite != "" && !strings.Contains(suite, "::") {
		if ms := ix.rustCrateExecUnits(suite); len(ms) > 0 {
			return weakened(ms), false
		}
	}
	return nil, false
}

func (ix *virtualAuditIndex) rustCrateExecUnits(pkg string) []unitMatch {
	var execUnits, allUnits []unitMatch
	for _, u := range ix.rustUnits {
		if u.Package == "" || u.Package != pkg {
			continue
		}
		allUnits = append(allUnits, unitMatch{unit: u})
		if _, kind, _, ok := rust.ParseUnitID(u.ID); ok && (kind == rust.KindLib || kind == rust.KindBin || kind == rust.KindTest) {
			execUnits = append(execUnits, unitMatch{unit: u})
		}
	}
	if len(execUnits) > 0 {
		return execUnits
	}
	return allUnits
}

func (ix *virtualAuditIndex) matchNextestBinaryID(id string) []unitMatch {
	id = strings.TrimSpace(id)
	if id == "" || strings.ContainsAny(id, " \t") {
		return nil
	}
	pkg, rest, hasSep := strings.Cut(id, "::")
	var pkgUnits []model.TestUnit
	for _, u := range ix.rustUnits {
		if u.Package != "" && u.Package == pkg {
			pkgUnits = append(pkgUnits, u)
		}
	}
	if len(pkgUnits) == 0 {
		return nil
	}
	if !hasSep {
		// In cargo nextest, binary-id "<pkg>" without "::" is the lib target when one exists, else the default bin target.
		var libs, bins []unitMatch
		for _, u := range pkgUnits {
			_, kind, name, ok := rust.ParseUnitID(u.ID)
			if !ok {
				continue
			}
			if kind == rust.KindLib {
				libs = append(libs, unitMatch{unit: u})
			} else if kind == rust.KindBin && (name == pkg || len(pkgUnits) == 1) {
				bins = append(bins, unitMatch{unit: u})
			}
		}
		if len(libs) > 0 {
			return libs
		}
		return bins
	}

	wantKind, wantName := "", rest
	if k, n, ok := strings.Cut(rest, "/"); ok {
		switch k {
		case "bin":
			wantKind, wantName = rust.KindBin, n
		case "example":
			wantKind, wantName = rust.KindExample, n
		case "bench":
			wantKind, wantName = rust.KindBench, n
		}
	}
	var ms []unitMatch
	for _, u := range pkgUnits {
		_, kind, name, ok := rust.ParseUnitID(u.ID)
		if !ok {
			continue
		}
		switch {
		case wantKind != "" && kind == wantKind && name == wantName:
			ms = append(ms, unitMatch{unit: u})
		case wantKind == "" && wantName == "lib" && kind == rust.KindLib:
			ms = append(ms, unitMatch{unit: u})
		case wantKind == "" && wantName == "doc" && kind == rust.KindDoc:
			ms = append(ms, unitMatch{unit: u})
		case wantKind == "" && (kind == rust.KindTest || kind == rust.KindBin) && name == wantName:
			ms = append(ms, unitMatch{unit: u})
		}
	}
	return ms
}

func (ix *virtualAuditIndex) rustDocMatches(files []string) []unitMatch {
	byID := map[string]model.TestUnit{}
	for _, u := range ix.rustUnits {
		byID[u.ID] = u
	}
	var out []unitMatch
	for _, f := range files {
		for _, u := range nearestUnits(ix.rustUnits, f) {
			docID := rust.UnitID(u.Project, rust.KindDoc, "")
			if du, ok := byID[docID]; ok {
				out = append(out, unitMatch{unit: du, file: f})
			}
		}
	}
	return out
}

func (ix *virtualAuditIndex) rustOwnerMatches(files []string) []unitMatch {
	byID := map[string]model.TestUnit{}
	for _, u := range ix.rustUnits {
		byID[u.ID] = u
	}
	var out []unitMatch
	for _, f := range files {
		for _, id := range rust.DirectOwners(ix.rustAnalysis, f) {
			if u, ok := byID[id]; ok {
				out = append(out, unitMatch{unit: u, file: f})
			}
		}
	}
	return out
}

func (ix *virtualAuditIndex) ensureRustFns() {
	if ix.rustFns != nil {
		return
	}
	ix.rustFns = map[string][]string{}
	for _, f := range ix.rustFiles {
		b, err := ix.tree.Read(f)
		if err != nil {
			continue
		}
		for _, m := range rustAuditFnRe.FindAllSubmatch(b, -1) {
			fn := string(m[1])
			ix.rustFns[fn] = addUniqueStr(ix.rustFns[fn], f)
		}
	}
}

func rustLeafFn(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, " > "); i >= 0 {
		s = strings.TrimSpace(s[i+3:])
	}
	if strings.ContainsAny(s, " \t/\\()") {
		return ""
	}
	segs := strings.Split(s, "::")
	last := segs[len(segs)-1]
	if len(segs) > 1 && rustAuditCaseRe.MatchString(last) {
		last = segs[len(segs)-2]
	}
	return strings.TrimPrefix(last, "r#")
}

// ---------------------------------------------------------------------------------------------------------------------------
// Swift

func (ix *virtualAuditIndex) resolveSwift(f audit.Failure, resDir string) ([]unitMatch, bool) {
	if len(ix.swiftUnits) == 0 {
		return nil, false
	}
	m := ix.mapper("swift", ix.swiftFiles, ix.swiftProjects, resDir)
	file, out := m.Map(f.Candidates)
	if out == audit.Ambiguous {
		return nil, true
	}
	if out == audit.Mapped {
		return ix.swiftMatchesForFile(file), false
	}

	// `swift test --xunit-output` writes classname="<TestTarget>.<Suite>" (or "<TestTarget>").
	for _, raw := range nonEmptyUnique(append([]string{f.Classname, f.Suite}, f.Candidates...)...) {
		mod, suite, _ := strings.Cut(strings.TrimSpace(raw), ".")
		if mod == "" || strings.ContainsAny(mod, " \t/\\:") {
			continue
		}
		var hits []model.TestUnit
		for _, u := range ix.swiftUnits {
			if u.Package == mod {
				hits = append(hits, u)
			}
		}
		if len(hits) == 1 {
			return []unitMatch{{unit: hits[0]}}, false
		}
		if len(hits) > 1 && suite != "" {
			var narrowed []unitMatch
			for _, u := range hits {
				if ix.swiftTargetDeclares(u, suite) {
					narrowed = append(narrowed, unitMatch{unit: u})
				}
			}
			if len(narrowed) > 0 {
				return narrowed, false
			}
		}
		if len(hits) > 1 {
			ms := make([]unitMatch, len(hits))
			for i, u := range hits {
				ms[i] = unitMatch{unit: u}
			}
			return ms, false
		}
	}

	// Opaque Swift package fallback (swift:<dir>::all, where Package == "").
	var opaque []model.TestUnit
	for _, u := range ix.swiftUnits {
		if u.Whole && u.Package == "" {
			opaque = append(opaque, u)
		}
	}
	if len(opaque) > 0 {
		fnName := strings.TrimSuffix(strings.TrimSpace(f.Case), "()")
		_, suite, _ := strings.Cut(strings.TrimSpace(f.Classname), ".")
		var ms []unitMatch
		if fnName != "" {
			for _, sf := range ix.swiftFiles {
				src := ix.swiftSource(sf)
				if strings.Contains(src, fnName) && (suite == "" || strings.Contains(src, suite)) {
					for _, u := range nearestUnits(opaque, sf) {
						ms = append(ms, unitMatch{unit: u, file: sf})
					}
				}
			}
		}
		if len(ms) > 0 {
			// A substring search over sources: a heuristic, never allowed to override a precise attribution.
			return weakened(ms), false
		}
	}
	return nil, false
}

// swiftSource returns the content of a .swift file, reading each file at most once per audit.
func (ix *virtualAuditIndex) swiftSource(f string) string {
	if ix.swiftSrc == nil {
		ix.swiftSrc = map[string]string{}
	}
	src, ok := ix.swiftSrc[f]
	if !ok {
		if b, err := ix.tree.Read(f); err == nil {
			src = string(b)
		}
		ix.swiftSrc[f] = src
	}
	return src
}

func (ix *virtualAuditIndex) swiftMatchesForFile(file string) []unitMatch {
	units := ix.swiftByFile[file]
	if len(units) == 0 {
		for _, u := range nearestUnits(ix.swiftUnits, file) {
			if u.Whole {
				units = append(units, u)
			}
		}
	}
	var out []unitMatch
	for _, u := range units {
		out = append(out, unitMatch{unit: u, file: file})
	}
	return out
}

func (ix *virtualAuditIndex) swiftTargetDeclares(u model.TestUnit, suite string) bool {
	for f, us := range ix.swiftByFile {
		for _, cand := range us {
			if cand.ID != u.ID {
				continue
			}
			if strings.Contains(ix.swiftSource(f), suite) {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------------------------------------------------------
// C / C++

var cppAuditGTestRe = regexp.MustCompile(`\b(?:TYPED_TEST(?:_P)?|TEST(?:_F|_P)?)\s*\(\s*([A-Za-z_]\w*)\s*,\s*([A-Za-z_]\w*)\s*\)`)

func (ix *virtualAuditIndex) resolveCPP(f audit.Failure, resDir string) ([]unitMatch, bool) {
	if len(ix.cppUnits) == 0 {
		return nil, false
	}

	shaped := cppRunnerShaped(f)

	// 1. Registered CTest / Meson test name (`ctest --output-junit` puts test name in name/classname;
	//    `meson test` testlog.junit.xml puts registered test name in testcase name and project[:suite] in classname).
	//    Outside a CTest/Meson-shaped report, a registered name equal to some test name is only a weak hint.
	for _, name := range nonEmptyUnique(append([]string{f.Case, f.Classname, f.Test}, f.Candidates...)...) {
		var hits []model.TestUnit
		for _, u := range ix.cppUnits {
			if u.Package != "" && u.Package == name {
				hits = append(hits, u)
			}
		}
		if len(hits) > 1 && resDir != "" {
			if scoped := ix.scopeCPPByResultsDir(hits, resDir); len(scoped) > 0 {
				hits = scoped
			}
		}
		if len(hits) > 0 {
			ms := make([]unitMatch, len(hits))
			for i, u := range hits {
				ms[i] = unitMatch{unit: u, weak: !shaped || (name != strings.TrimSpace(f.Case) && name != strings.TrimSpace(f.Classname))}
			}
			return ms, false
		}
	}

	// 2. Source file path in JUnit (e.g. GoogleTest / Catch2 `--gtest_output=xml` or Catch2 `-r junit`).
	m := ix.mapper("cpp", ix.cppFiles, ix.cppProjects, resDir)
	file, out := m.Map(f.Candidates)
	if out == audit.Ambiguous {
		return nil, true
	}
	if out == audit.Mapped {
		return ix.cppMatchesForFiles([]string{file}), false
	}

	// 3. GoogleTest Suite.Test lookup when file attribute is absent.
	if f.Classname != "" && f.Case != "" {
		suite := f.Classname
		if i := strings.LastIndexByte(suite, '/'); i >= 0 {
			suite = suite[i+1:] // strip parameterized prefix Instantiation/Suite
		}
		caseName, _, _ := strings.Cut(f.Case, "/")
		ix.ensureCPPGTests()
		if files := ix.cppGTests[suite+"."+caseName]; len(files) > 0 {
			return ix.cppMatchesForFiles(files), false
		}
	}

	// 4. Opaque whole-project CMake/Meson unit (`cpp:<sys>:<dir>::all`) when results file lies under its directory.
	//    Only for CTest/Meson-shaped failures: a pytest or Surefire report written into the build tree is not a C/C++
	//    failure. Weak, so it never overrides another ecosystem's attribution.
	if resDir != "" && shaped {
		var whole []model.TestUnit
		for _, u := range ix.cppUnits {
			if u.Whole {
				whole = append(whole, u)
			}
		}
		if scoped := ix.scopeCPPByResultsDir(whole, resDir); len(scoped) > 0 {
			ms := make([]unitMatch, len(scoped))
			for i, u := range scoped {
				ms[i] = unitMatch{unit: u, weak: true}
			}
			return ms, false
		}
	}
	return nil, false
}

// cppRunnerShaped reports whether a JUnit failure has the shape CTest or Meson write: `ctest --output-junit` sets
// classname to the registered test name; `meson test` sets classname to the "project[:suite]" testsuite name. Dotted
// class paths (Surefire, pytest, PHPUnit) do not qualify.
func cppRunnerShaped(f audit.Failure) bool {
	cls := strings.TrimSpace(f.Classname)
	if cls == "" {
		return false
	}
	if cls == strings.TrimSpace(f.Case) {
		return true
	}
	return cls == strings.TrimSpace(f.Suite) && !strings.Contains(cls, ".")
}

func (ix *virtualAuditIndex) cppMatchesForFiles(files []string) []unitMatch {
	var out []unitMatch
	for _, f := range files {
		units := ix.cppByFile[f]
		for _, u := range nearestUnits(ix.cppUnits, f) {
			if u.Whole {
				units = addUniqueUnit(units, u)
			}
		}
		for _, u := range units {
			out = append(out, unitMatch{unit: u, file: f})
		}
	}
	return out
}

func (ix *virtualAuditIndex) scopeCPPByResultsDir(units []model.TestUnit, resDir string) []model.TestUnit {
	rel, ok := ix.repoRelPath(resDir)
	if !ok {
		return nil
	}
	return nearestUnits(units, rel)
}

// repoRelPath makes the absolute path p (either slash style) relative to the repository root. A path that reaches the
// repository through another spelling of its root (a symlinked directory, a Windows 8.3 short name) is retried in its
// real form when it is a native path of this machine.
func (ix *virtualAuditIndex) repoRelPath(p string) (string, bool) {
	if rel, ok := ix.repoRelPathAs(p); ok {
		return rel, true
	}
	if native := filepath.FromSlash(strings.TrimSpace(p)); filepath.IsAbs(native) {
		if real := pathx.Real(native); real != filepath.Clean(native) {
			return ix.repoRelPathAs(real)
		}
	}
	return "", false
}

func (ix *virtualAuditIndex) repoRelPathAs(p string) (string, bool) {
	norm := path.Clean(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
	if norm == "" || norm == "." {
		return "", false
	}
	for _, root := range append([]string{ix.root}, ix.altRoots...) {
		r := strings.TrimSuffix(path.Clean(strings.ReplaceAll(root, "\\", "/")), "/")
		if r == "" {
			continue
		}
		a, b := norm, r
		if runtime.GOOS == "windows" || audit.HasDrive(r) || audit.HasDrive(norm) {
			a, b = strings.ToLower(norm), strings.ToLower(r)
		}
		if a == b {
			return ".", true
		}
		if strings.HasPrefix(a, b+"/") {
			return path.Clean(norm[len(r)+1:]), true
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------------------------------------------------------
// Go JUnit (gotestsum / go-junit-report)

const goPkgLevelClass = "(package)"

func (ix *virtualAuditIndex) resolveGoJUnit(f audit.Failure, resDir string) ([]unitMatch, bool) {
	if len(ix.goUnits) == 0 {
		return nil, false
	}
	topFn := ""
	trimmedCase := strings.TrimSpace(f.Case)
	switch trimmedCase {
	case "":
	case "(package failed)", "TestMain":
		topFn = goPkgLevelClass
	default:
		topFn, _, _ = strings.Cut(trimmedCase, "/")
	}
	m := ix.mapper("go", ix.goFiles, ix.goProjects, resDir)
	file, out := m.Map(f.Candidates)
	if out == audit.Ambiguous {
		return nil, true
	}
	for _, pkg := range nonEmptyUnique(f.Classname, f.Suite) {
		if us := ix.goByPkg[pkg]; len(us) > 0 {
			cls := topFn
			if cls == "" && trimmedCase == "" && out != audit.Mapped {
				cls = goPkgLevelClass
			}
			ms := make([]unitMatch, len(us))
			for i, u := range us {
				ms[i] = unitMatch{unit: u, file: file, class: cls}
			}
			return ms, false
		}
	}
	if out == audit.Mapped {
		dir := path.Dir(file)
		var ms []unitMatch
		for _, u := range ix.goUnits {
			if normDir(u.Dir) == normDir(dir) {
				ms = append(ms, unitMatch{unit: u, file: file, class: topFn})
			}
		}
		return ms, false
	}
	return nil, false
}

func (ix *virtualAuditIndex) ensureCPPGTests() {
	if ix.cppGTests != nil {
		return
	}
	ix.cppGTests = map[string][]string{}
	for _, f := range ix.cppFiles {
		b, err := ix.tree.Read(f)
		if err != nil {
			continue
		}
		for _, m := range cppAuditGTestRe.FindAllSubmatch(b, -1) {
			key := string(m[1]) + "." + string(m[2])
			ix.cppGTests[key] = addUniqueStr(ix.cppGTests[key], f)
		}
	}
}

func isCPPSource(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".c", ".cc", ".cpp", ".cxx", ".c++", ".h", ".hh", ".hpp", ".hxx":
		return true
	}
	return false
}

// ---------------------------------------------------------------------------------------------------------------------------
// Zig

func (ix *virtualAuditIndex) resolveZig(f audit.Failure, resDir string) ([]unitMatch, bool) {
	if len(ix.zigUnits) == 0 {
		return nil, false
	}

	// 1. Exact Zig unit ID (`zig:<dir>::test:<rel>` or `zig:<dir>::all`).
	for _, cand := range nonEmptyUnique(append([]string{f.Classname, f.Suite, f.Case}, f.Candidates...)...) {
		for _, u := range ix.zigUnits {
			if u.ID == cand {
				return []unitMatch{{unit: u}}, false
			}
		}
	}

	// 2. Source / test root `.zig` path in JUnit (including `src/math.zig:12:5` or `src/math.zig:test.adds`).
	cands := zigFileCandidates(f)
	if len(ix.zigRoots) > 0 {
		file, out := ix.mapper("zig:roots", ix.zigRoots, ix.zigProjects, resDir).Map(cands)
		if out == audit.Ambiguous {
			return nil, true
		}
		if out == audit.Mapped {
			return ix.zigMatchesForFiles([]string{file}), false
		}
	}
	if len(ix.zigFiles) > 0 {
		file, out := ix.mapper("zig:files", ix.zigFiles, ix.zigProjects, resDir).Map(cands)
		if out == audit.Ambiguous {
			return nil, true
		}
		if out == audit.Mapped {
			return ix.zigMatchesForFiles([]string{file}), false
		}
	}

	// 3. Zig `std.testing` declaration names (`test "..."` / `test Ident`) and module stem (`<stem>.test.<name>`).
	ix.ensureZigTests()
	for _, q := range zigDeclQueries(f) {
		files := ix.zigTestDecls[q.decl]
		if len(files) > 1 && q.stem != "" {
			if narrowed := filterZigByStem(files, q.stem); len(narrowed) > 0 {
				files = narrowed
			}
		}
		if len(files) > 1 && resDir != "" {
			if narrowed := ix.scopeFilesByProjects(files, ix.zigProjects, resDir); len(narrowed) > 0 {
				files = narrowed
			}
		}
		if len(files) > 0 {
			return ix.zigMatchesForFiles(files), false
		}
	}
	for _, stem := range zigStemHints(f) {
		files := ix.zigTestStems[stem]
		if len(files) > 1 && resDir != "" {
			if narrowed := ix.scopeFilesByProjects(files, ix.zigProjects, resDir); len(narrowed) > 0 {
				files = narrowed
			}
		}
		if len(files) > 0 {
			return ix.zigMatchesForFiles(files), false
		}
	}

	// 4. Dedicated `zig build <step>` step names (`u.Package`, excluding generic `"test"`).
	for _, raw := range nonEmptyUnique(append([]string{f.Suite, f.Classname, f.Case}, f.Candidates...)...) {
		step := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "zig build "))
		if step == "" || step == "test" {
			continue
		}
		var hits []model.TestUnit
		for _, u := range ix.zigUnits {
			if u.Runner == zig.RunnerZigBuild && u.Package == step {
				hits = append(hits, u)
			}
		}
		if len(hits) > 1 && resDir != "" {
			if scoped := ix.scopeCPPByResultsDir(hits, resDir); len(scoped) > 0 {
				hits = scoped
			}
		}
		if len(hits) > 0 {
			ms := make([]unitMatch, len(hits))
			for i, u := range hits {
				ms[i] = unitMatch{unit: u}
			}
			return ms, false
		}
	}

	// 5. Opaque `zig:<dir>::all` whole-project unit fallback (scoped to an exclusively-Zig results directory, or sole ecosystem in repo).
	var whole []model.TestUnit
	for _, u := range ix.zigUnits {
		if u.Whole {
			whole = append(whole, u)
		}
	}
	if len(whole) > 0 {
		if resDir != "" {
			if scoped := ix.scopeZigWholeByResultsDir(whole, resDir); len(scoped) > 0 {
				ms := make([]unitMatch, len(scoped))
				for i, u := range scoped {
					ms[i] = unitMatch{unit: u}
				}
				return ms, false
			}
		}
		if len(whole) == 1 && len(ix.zigUnits) == 1 && ix.onlyZigActive() {
			return []unitMatch{{unit: whole[0]}}, false
		}
	}
	return nil, false
}

func (ix *virtualAuditIndex) scopeZigWholeByResultsDir(whole []model.TestUnit, resDir string) []model.TestUnit {
	scoped := ix.scopeCPPByResultsDir(whole, resDir)
	if len(scoped) == 0 || ix.onlyZigActive() {
		return scoped
	}
	d := normDir(scoped[0].Project)
	if d == "." {
		return nil
	}
	for _, np := range ix.nonZigProjects {
		if eco.Within(np, d) {
			return nil
		}
	}
	for _, nf := range ix.nonZigFiles {
		if eco.Within(nf, d) {
			return nil
		}
	}
	return scoped
}

func (ix *virtualAuditIndex) zigMatchesForFiles(files []string) []unitMatch {
	var out []unitMatch
	for _, f := range files {
		units := ix.zigByRoot[f]
		if len(units) == 0 {
			units = ix.zigByFile[f]
		}
		for _, u := range nearestUnits(ix.zigUnits, f) {
			if u.Whole {
				units = addUniqueUnit(units, u)
			}
		}
		for _, u := range units {
			out = append(out, unitMatch{unit: u, file: f})
		}
	}
	return out
}

func (ix *virtualAuditIndex) ensureZigTests() {
	if ix.zigTestDecls != nil {
		return
	}
	ix.zigTestDecls = map[string][]string{}
	ix.zigTestStems = map[string][]string{}
	rootSet := map[string]bool{}
	for _, r := range ix.zigRoots {
		rootSet[r] = true
	}
	for _, f := range ix.zigFiles {
		b, err := ix.tree.Read(f)
		if err != nil {
			continue
		}
		sr := zigscan.Scan(b)
		if sr.Zig == nil {
			continue
		}
		for _, name := range sr.Zig.TestNames {
			ix.zigTestDecls[name] = addUniqueStr(ix.zigTestDecls[name], f)
		}
		if sr.Zig.HasTests || rootSet[f] {
			stem := strings.TrimSuffix(path.Base(f), ".zig")
			ix.zigTestStems[stem] = addUniqueStr(ix.zigTestStems[stem], f)
		}
	}
}

func (ix *virtualAuditIndex) onlyZigActive() bool {
	return len(ix.zigUnits) > 0 && !ix.hasNonZigUnits && len(ix.nonZigProjects) == 0
}

func zigFileCandidates(f audit.Failure) []string {
	var out []string
	for _, raw := range nonEmptyUnique(append(slices.Clone(f.Candidates), f.Classname, f.Suite, f.Case)...) {
		out = addUniqueStr(out, raw)
		if i := strings.Index(raw, ".zig:"); i >= 0 {
			out = addUniqueStr(out, raw[:i+len(".zig")])
		}
	}
	return out
}

type zigDeclQuery struct {
	stem string
	decl string
}

func zigDeclQueries(f audit.Failure) []zigDeclQuery {
	clsStem := zigStemFromClass(f.Classname)
	if clsStem == "" {
		clsStem = zigStemFromClass(f.Suite)
	}
	var out []zigDeclQuery
	add := func(stem, decl string) {
		decl = strings.TrimSpace(decl)
		if decl == "" {
			return
		}
		for _, q := range out {
			if q.stem == stem && q.decl == decl {
				return
			}
		}
		out = append(out, zigDeclQuery{stem: stem, decl: decl})
	}
	for _, raw := range []string{f.Case, f.Test, f.Classname} {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if i := strings.Index(s, ".test."); i >= 0 {
			add(zigLastSegment(s[:i]), s[i+len(".test."):])
		}
		if d, ok := strings.CutPrefix(s, "test."); ok {
			add(clsStem, d)
		}
		if d, ok := strings.CutPrefix(s, "test "); ok {
			add(clsStem, strings.Trim(d, `"`))
		}
	}
	if f.Case != "" {
		add(clsStem, f.Case)
	}
	return out
}

func zigStemHints(f audit.Failure) []string {
	var out []string
	for _, raw := range []string{f.Classname, f.Suite} {
		if st := zigStemFromClass(raw); st != "" {
			out = addUniqueStr(out, st)
		}
	}
	if hasZigStemMarker(f.Case) {
		if st := zigStemFromClass(f.Case); st != "" {
			out = addUniqueStr(out, st)
		}
	}
	return out
}

func hasZigStemMarker(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.Contains(s, ".test.") || strings.Contains(s, ".test_") ||
		strings.HasSuffix(s, ".test") || strings.HasSuffix(s, ".zig")
}

func zigStemFromClass(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t") {
		return ""
	}
	if i := strings.Index(s, ".test."); i > 0 {
		s = s[:i]
	} else if d, ok := strings.CutSuffix(s, ".test"); ok {
		s = d
	} else if i := strings.Index(s, ".test_"); i > 0 {
		s = s[:i]
	}
	s = strings.TrimSuffix(s, ".zig")
	seg := zigLastSegment(s)
	if seg == "" || seg == "test" || seg == "zig" {
		return ""
	}
	for _, r := range seg {
		if !(r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return ""
		}
	}
	return seg
}

func zigLastSegment(s string) string {
	s = strings.ReplaceAll(s, "\\", "/")
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		s = s[i+1:]
	}
	return s
}

func filterZigByStem(files []string, stem string) []string {
	var out []string
	for _, f := range files {
		if strings.TrimSuffix(path.Base(f), ".zig") == stem {
			out = append(out, f)
		}
	}
	return out
}

// ---------------------------------------------------------------------------------------------------------------------------
// Elixir (Mix / ExUnit)

func (ix *virtualAuditIndex) resolveElixir(f audit.Failure, resDir string) ([]unitMatch, bool) {
	if len(ix.elixirUnits) == 0 {
		return nil, false
	}

	// 1. ExUnit `.exs` file path (covers opaque `<elixir-all-tests:dir>` Mix projects whose files are not in `known`).
	if len(ix.elixirFiles) > 0 {
		file, out := ix.mapper("elixir", ix.elixirFiles, ix.elixirProjects, resDir).Map(f.Candidates)
		if out == audit.Ambiguous {
			return nil, true
		}
		if out == audit.Mapped {
			return ix.elixirMatchesForFiles([]string{file}), false
		}
	}

	// 2. ExUnit JUnit `classname="Elixir.MyApp.FooTest"` (or `MyApp.FooTest`) without `file=` attribute.
	for _, raw := range nonEmptyUnique(append([]string{f.Classname, f.Suite}, f.Candidates...)...) {
		mod := normElixirModule(raw)
		if mod == "" {
			continue
		}
		ix.ensureElixirModules()
		files := ix.elixirMods[mod]
		if len(files) > 1 && resDir != "" {
			if narrowed := ix.scopeFilesByProjects(files, ix.elixirProjects, resDir); len(narrowed) > 0 {
				files = narrowed
			}
		}
		if len(files) > 0 {
			return ix.elixirMatchesForFiles(files), false
		}
	}
	return nil, false
}

func (ix *virtualAuditIndex) elixirMatchesForFiles(files []string) []unitMatch {
	var out []unitMatch
	for _, f := range files {
		units := ix.elixirByFile[f]
		for _, u := range nearestUnits(ix.elixirUnits, f) {
			if u.Whole {
				units = addUniqueUnit(units, u)
			}
		}
		for _, u := range units {
			out = append(out, unitMatch{unit: u, file: f})
		}
	}
	return out
}

func (ix *virtualAuditIndex) ensureElixirModules() {
	if ix.elixirMods != nil {
		return
	}
	ix.elixirMods = map[string][]string{}
	for _, f := range ix.elixirFiles {
		b, err := ix.tree.Read(f)
		if err != nil {
			continue
		}
		sr := elixirscan.Scan(b)
		if sr.Elixir == nil {
			continue
		}
		for _, mod := range sr.Elixir.Modules {
			ix.elixirMods[mod] = addUniqueStr(ix.elixirMods[mod], f)
		}
	}
}

func normElixirModule(raw string) string {
	s := strings.TrimSpace(raw)
	if i := strings.Index(s, " > "); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	s = strings.TrimPrefix(s, "Elixir.")
	if s == "" {
		return ""
	}
	for _, seg := range strings.Split(s, ".") {
		if seg == "" || seg[0] < 'A' || seg[0] > 'Z' {
			return ""
		}
		for i := 1; i < len(seg); i++ {
			c := seg[i]
			if !(c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
				return ""
			}
		}
	}
	return s
}

func (ix *virtualAuditIndex) scopeFilesByProjects(files, projects []string, resDir string) []string {
	rel, ok := ix.repoRelPath(resDir)
	if !ok {
		return nil
	}
	bestDir := ""
	bestLen := -1
	for _, p := range projects {
		d := normDir(p)
		if !eco.Within(rel, d) {
			continue
		}
		l := len(d)
		if d == "." {
			l = 0
		}
		if l > bestLen {
			bestLen, bestDir = l, d
		}
	}
	if bestLen < 0 {
		return nil
	}
	var out []string
	for _, f := range files {
		// Keep files whose nearest project is bestDir.
		nearestDir, nearestLen := "", -1
		for _, p := range projects {
			d := normDir(p)
			if !eco.Within(f, d) {
				continue
			}
			l := len(d)
			if d == "." {
				l = 0
			}
			if l > nearestLen {
				nearestLen, nearestDir = l, d
			}
		}
		if nearestDir == bestDir {
			out = append(out, f)
		}
	}
	return out
}

// ---------------------------------------------------------------------------------------------------------------------------
// Coverage evaluation & helpers

type matchVerdict int

const (
	verdictCovered matchVerdict = iota
	verdictMissed
	verdictUncertain
)

// evaluateMatch checks whether a single virtual-unit match is covered by sel, missed (including removed by ClassFilter),
// or uncertain (narrowed by ClassFilter without enough class/file info on the failure to prove either way).
func (ix *virtualAuditIndex) evaluateMatch(m unitMatch, sel Selection, unitEco map[string]string, baseMissReason string) (matchVerdict, string) {
	idx := slices.IndexFunc(sel.Tests, func(t SelectedTest) bool { return t.Unit == m.unit.ID })
	if idx < 0 {
		// Check whether a selected Whole unit of the SAME ecosystem covers m.unit.Project.
		for _, t := range sel.Tests {
			if t.Whole && unitEco[t.Unit] == m.unit.Eco && eco.Within(normDir(m.unit.Project), normDir(t.Project)) {
				return verdictCovered, ""
			}
		}
		reason := baseMissReason
		for _, n := range sel.Narrowed {
			if n.Unit == m.unit.ID {
				reason = "selected but removed by the dynamic layer: " + n.Reason
				break
			}
		}
		return verdictMissed, reason
	}

	st := sel.Tests[idx]
	if !st.ClassFilter {
		return verdictCovered, ""
	}

	switch m.unit.Eco {
	case php.Name:
		if len(st.Classes) == 0 {
			return verdictMissed, narrowedSubReason(sel.Narrowed, phpdyn.SubID(st.Unit, m.file),
				"selected PHP unit, but all its test files were removed by the dynamic layer")
		}
		if m.file == "" {
			return verdictUncertain, ""
		}
		if slices.Contains(st.Classes, m.file) {
			return verdictCovered, ""
		}
		return verdictMissed, narrowedSubReason(sel.Narrowed, phpdyn.SubID(st.Unit, m.file),
			"selected PHP unit, but test file "+m.file+" was removed by the dynamic layer")

	case jvm.Name:
		if len(st.Classes) == 0 {
			return verdictMissed, narrowedSubReason(sel.Narrowed, st.Unit+"#"+m.class,
				"selected JVM unit, but all its test classes were removed by the dynamic layer")
		}
		classes := []string{}
		if m.class != "" {
			classes = []string{jvmdyn.TopLevel(m.class)}
		} else if m.file != "" {
			if b, err := ix.tree.Read(m.file); err == nil {
				if ts, ok := jvmdyn.TopLevelTypes(m.file, b); ok {
					classes = ts
				}
			}
		}
		if len(classes) == 0 {
			return verdictUncertain, ""
		}
		kept, missed := 0, ""
		for _, c := range classes {
			if slices.Contains(st.Classes, c) {
				kept++
			} else if missed == "" {
				missed = c
			}
		}
		if kept == len(classes) {
			return verdictCovered, ""
		}
		if kept == 0 {
			return verdictMissed, narrowedSubReason(sel.Narrowed, st.Unit+"#"+missed,
				"selected JVM unit, but test class "+missed+" was removed by the dynamic layer")
		}
		return verdictUncertain, ""

	case dotnet.Name:
		if len(st.Classes) == 0 {
			return verdictMissed, narrowedSubReason(sel.Narrowed, st.Unit+"#"+m.class,
				"selected .NET project, but all its test classes were removed by the dynamic layer")
		}
		classes := []string{}
		if m.class != "" {
			classes = []string{dotnetdyn.TopLevelClass(m.class)}
		} else if m.file != "" {
			classes = ix.dotnetDeclaredTypes(m.file)
		}
		if len(classes) == 0 {
			return verdictUncertain, ""
		}
		kept, missed := 0, ""
		for _, c := range classes {
			if slices.Contains(st.Classes, c) {
				kept++
			} else if missed == "" {
				missed = c
			}
		}
		if kept == len(classes) {
			return verdictCovered, ""
		}
		if kept == 0 {
			return verdictMissed, narrowedSubReason(sel.Narrowed, st.Unit+"#"+missed,
				"selected .NET project, but test class "+missed+" was removed by the dynamic layer")
		}
		return verdictUncertain, ""

	case golang.Name:
		if m.class == goPkgLevelClass {
			// A package-level failure (build, vet, TestMain, init) is not a removed function: the narrowed package still builds and runs TestMain.
			return verdictCovered, ""
		}
		if len(st.Classes) == 0 {
			return verdictMissed, narrowedSubReason(sel.Narrowed, st.Unit+"#"+m.class,
				"selected package, but all its test functions were removed by the dynamic layer")
		}
		if m.class == "" {
			return verdictUncertain, ""
		}
		if slices.Contains(st.Classes, m.class) {
			return verdictCovered, ""
		}
		return verdictMissed, narrowedSubReason(sel.Narrowed, st.Unit+"#"+m.class,
			"selected package, but its test function "+m.class+" was removed by the dynamic layer")

	case rust.Name:
		// The Rust layer runs only the kept test functions of a narrowed Cargo target (`-- --exact <name>...`); every removed
		// one is in Narrowed as <unit>#<name>. A name in neither is not judged.
		for _, n := range m.tests {
			if slices.Contains(st.Classes, n) {
				return verdictCovered, ""
			}
		}
		for _, n := range m.tests {
			sub := rustdyn.SubID(st.Unit, n)
			if slices.ContainsFunc(sel.Narrowed, func(nt NarrowedTest) bool { return nt.Unit == sub }) {
				return verdictMissed, narrowedSubReason(sel.Narrowed, sub,
					"selected Cargo target, but its test function "+n+" was removed by the dynamic layer")
			}
		}
		return verdictUncertain, ""
	}

	return verdictCovered, ""
}

func narrowedSubReason(narrowed []NarrowedTest, subID, prefix string) string {
	for _, n := range narrowed {
		if n.Unit == subID {
			return prefix + ": " + n.Reason
		}
	}
	return prefix
}

func dedupMatches(in []unitMatch) []unitMatch {
	seen := map[[3]string]bool{}
	var out []unitMatch
	for _, m := range in {
		k := m.key()
		if !seen[k] {
			seen[k] = true
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].unit.ID != out[j].unit.ID {
			return out[i].unit.ID < out[j].unit.ID
		}
		if out[i].file != out[j].file {
			return out[i].file < out[j].file
		}
		return out[i].class < out[j].class
	})
	return out
}

func nearestUnits(units []model.TestUnit, file string) []model.TestUnit {
	bestLen := -1
	var out []model.TestUnit
	for _, u := range units {
		d := normDir(u.Project)
		if !eco.Within(file, d) {
			continue
		}
		l := len(d)
		if d == "." {
			l = 0
		}
		if l > bestLen {
			bestLen = l
			out = []model.TestUnit{u}
		} else if l == bestLen {
			out = addUniqueUnit(out, u)
		}
	}
	return out
}

func normDir(d string) string {
	d = strings.Trim(strings.ReplaceAll(d, "\\", "/"), "/")
	if d == "" {
		return "."
	}
	return path.Clean(d)
}

func splitDotLast(s string) (prefix, last string) {
	i := strings.LastIndexByte(s, '.')
	if i < 0 {
		return "", s
	}
	return s[:i], s[i+1:]
}

func isDottedIdent(s string) bool {
	if s == "" {
		return false
	}
	for _, seg := range strings.Split(s, ".") {
		if seg == "" {
			return false
		}
		for i, r := range seg {
			ok := r == '_' || r == '$' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')
			if !ok {
				return false
			}
		}
	}
	return true
}

func isTestDirPath(p string) bool {
	segs := strings.Split(p, "/")
	for _, s := range segs[:len(segs)-1] {
		l := strings.ToLower(s)
		if l == "test" || l == "tests" || l == "it" || strings.HasPrefix(l, "test") || strings.HasSuffix(l, "test") || strings.HasSuffix(l, "tests") {
			return true
		}
	}
	return false
}

func addUniqueStr(ss []string, v string) []string {
	if slices.Contains(ss, v) {
		return ss
	}
	return append(ss, v)
}

func addUniqueUnit(us []model.TestUnit, u model.TestUnit) []model.TestUnit {
	for _, x := range us {
		if x.ID == u.ID {
			return us
		}
	}
	return append(us, u)
}

func nonEmptyUnique(ss ...string) []string {
	var out []string
	for _, s := range ss {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func firstNonEmptyStr(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
