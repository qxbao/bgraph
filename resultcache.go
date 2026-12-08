package bgraph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/qxbao/bgraph/internal/audit"
	"github.com/qxbao/bgraph/internal/classify"
	"github.com/qxbao/bgraph/internal/contract"
	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/cpp"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/eco/dotnet"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/eco/jvm"
	"github.com/qxbao/bgraph/internal/eco/node"
	"github.com/qxbao/bgraph/internal/eco/php"
	"github.com/qxbao/bgraph/internal/eco/python"
	"github.com/qxbao/bgraph/internal/eco/ruby"
	"github.com/qxbao/bgraph/internal/eco/rust"
	"github.com/qxbao/bgraph/internal/eco/swift"
	"github.com/qxbao/bgraph/internal/eco/zig"
	"github.com/qxbao/bgraph/internal/glob"
	"github.com/qxbao/bgraph/internal/graph"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/resultcache"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// PassedUnit identifies a verified passing test unit for Index.RecordPassedResults.
type PassedUnit struct {
	Unit       string
	DurationMs int64
}

func (ix *Index) resultStore() (*resultcache.Store, error) {
	if ix.stateDir == "" {
		return nil, errors.New("result cache requires a state directory")
	}
	ix.resCacheMu.Lock()
	defer ix.resCacheMu.Unlock()
	if ix.resCache != nil {
		return ix.resCache, nil
	}
	st, err := resultcache.Open(ix.stateDir)
	if err != nil {
		return nil, err
	}
	ix.resCache = st
	return st, nil
}

func (ix *Index) closeResultStore() {
	ix.resCacheMu.Lock()
	st := ix.resCache
	ix.resCache = nil
	ix.resCacheMu.Unlock()
	if st != nil {
		_ = st.Close()
	}
}

func resultEnvHash(rulesKey string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("os=" + runtime.GOOS + "\x00arch=" + runtime.GOARCH + "\x00rules=" + rulesKey))
	return hex.EncodeToString(h.Sum(nil))
}

// configSubdirNames lists conventional config / meta-build subdirectories whose files configure sibling modules
// under their parent directory (e.g. gradle/libs.versions.toml, .mvn/maven.config, .config/dotnet-tools.json).
var configSubdirNames = map[string]bool{
	"gradle":      true,
	".mvn":        true,
	".config":     true,
	"config":      true,
	".yarn":       true,
	".cargo":      true,
	".bundle":     true,
	"project":     true,
	"buildSrc":    true,
	"build-logic": true,
}

func configScopeDir(pdir string) string {
	if pdir == "" || pdir == "." {
		return "."
	}
	segs := strings.Split(pdir, "/")
	for i, seg := range segs {
		if configSubdirNames[seg] {
			if i == 0 {
				return "."
			}
			return strings.Join(segs[:i], "/")
		}
	}
	return pdir
}

func isNodeTSOrJSConfig(p string) bool {
	base := strings.ToLower(path.Base(p))
	if !strings.HasSuffix(base, ".json") {
		return false
	}
	return strings.HasPrefix(base, "tsconfig") || strings.HasPrefix(base, "jsconfig")
}

func hasPathSeg(p, seg string) bool {
	for _, s := range strings.Split(p, "/") {
		if s == seg {
			return true
		}
	}
	return false
}

// fpContext holds tree-wide config and global-input slices computed once per tree so per-unit fingerprinting stays fast.
type fpContext struct {
	globalFiles   []string
	roleFiles     []string
	nodeTSConfigs []string
	jvmConfigs    []string
	dotnetConfigs []string
	rustConfigs   []string
	rubyConfigs   []string
}

func newFPContext(headGraph *graph.Graph, t tree.Tree) *fpContext {
	fpc := &fpContext{}
	if headGraph != nil {
		fpc.roleFiles = headGraph.RoleFiles(model.RoleLock, model.RoleManifest, model.RoleConfig)
	}
	if t == nil {
		return fpc
	}
	for _, p := range t.Files() {
		if _, ok := classify.Global(p); ok {
			fpc.globalFiles = append(fpc.globalFiles, p)
		}
		if hasPathSeg(p, "node_modules") {
			continue
		}
		lowerBase := strings.ToLower(path.Base(p))
		dir := pathDir(p)
		if isNodeTSOrJSConfig(p) {
			fpc.nodeTSConfigs = append(fpc.nodeTSConfigs, p)
		}
		if !hasPathSeg(p, "target") && !hasPathSeg(p, "build") && !hasPathSeg(p, ".gradle") {
			if hasPathSeg(dir, "gradle") || hasPathSeg(dir, ".mvn") || hasPathSeg(dir, "buildSrc") ||
				hasPathSeg(dir, "build-logic") || hasPathSeg(dir, "project") ||
				lowerBase == "gradlew" || lowerBase == "gradlew.bat" ||
				lowerBase == "mvnw" || lowerBase == "mvnw.cmd" ||
				lowerBase == "gradle.properties" || strings.HasSuffix(lowerBase, ".versions.toml") {
				fpc.jvmConfigs = append(fpc.jvmConfigs, p)
			}
		}
		if !hasPathSeg(p, "bin") && !hasPathSeg(p, "obj") {
			if (lowerBase == "dotnet-tools.json" && path.Base(dir) == ".config") ||
				lowerBase == "nuget.config" ||
				lowerBase == "directory.solution.props" ||
				lowerBase == "directory.solution.targets" ||
				strings.HasSuffix(lowerBase, ".runsettings") {
				fpc.dotnetConfigs = append(fpc.dotnetConfigs, p)
			}
		}
		if !hasPathSeg(p, "target") && (hasPathSeg(dir, ".cargo") || (lowerBase == "nextest.toml" && path.Base(dir) == ".config")) {
			fpc.rustConfigs = append(fpc.rustConfigs, p)
		}
		if hasPathSeg(dir, ".bundle") {
			fpc.rubyConfigs = append(fpc.rubyConfigs, p)
		}
	}
	return fpc
}

func coversAnyDir(fileDirs []string, scopeDir string) bool {
	for _, fd := range fileDirs {
		if eco.Within(fd, scopeDir) {
			return true
		}
	}
	return false
}

// ruleTargetMatchesUnit mirrors selector.ruleTargetMatches so result caching refuses any unit targeted by a bgraph.toml [[rule]].
func ruleTargetMatchesUnit(u model.TestUnit, target string) bool {
	if target == u.ID {
		return true
	}
	if strings.ContainsAny(target, "*?[{") {
		pat, err := glob.Compile(target)
		if err != nil {
			return true // fail-closed
		}
		return slices.ContainsFunc(u.Files, pat.Match)
	}
	d := path.Clean(target)
	if eco.Within(u.Project, d) {
		return true
	}
	if u.Dir != "" && eco.Within(u.Dir, d) {
		return true
	}
	for _, f := range u.Files {
		if eco.Within(f, d) {
			return true
		}
	}
	return false
}

func unitRuleConflict(rf *rules.File, u model.TestUnit) string {
	if rf == nil {
		return ""
	}
	for _, r := range rf.Rules {
		if r.AffectsNone {
			continue
		}
		if r.AffectsAll {
			return fmt.Sprintf("bgraph.toml rule #%d targets all units", r.Index+1)
		}
		for _, target := range r.Affects {
			if ruleTargetMatchesUnit(u, target) {
				return fmt.Sprintf("unit is targeted by bgraph.toml rule #%d", r.Index+1)
			}
		}
	}
	return ""
}

func hasRuleReason(reasons []string) bool {
	for _, r := range reasons {
		if strings.HasPrefix(r, "bgraph.toml rule #") {
			return true
		}
	}
	return false
}

// computeUnitFingerprint computes the deterministic TASTING fingerprint and Verifying Trace (VT) for u on tree t.
// Returns non-empty why whenever any fail-closed invariant refuses caching (user [[rule]] targeting u, unresolved/dynamic/
// pattern/fixture edges, missing file OIDs, or union-graph unresolved coverage).
func computeUnitFingerprint(headGraph, unionGraph *graph.Graph, t tree.Tree, fpc *fpContext, rf *rules.File, rulesKey string, u model.TestUnit, setup runnerSetup, launcher string) (fp string, trace []resultcache.TraceEntry, why string) {
	if t == nil {
		return "", nil, "no head tree"
	}
	if u.Whole {
		return "", nil, "whole-project unit"
	}
	if ruleWhy := unitRuleConflict(rf, u); ruleWhy != "" {
		return "", nil, ruleWhy
	}
	roots := u.Files
	if len(roots) == 0 && u.ID != "" {
		roots = []string{u.ID}
	}
	nodes, edges, unsafe := headGraph.ForwardClosure(roots)
	if unsafe != "" {
		return "", nil, unsafe
	}
	if unionGraph != nil {
		if len(unionGraph.BadPatterns()) > 0 {
			return "", nil, "union graph contains invalid glob patterns"
		}
		nodeSet := make(map[string]bool, len(nodes))
		for _, n := range nodes {
			nodeSet[n] = true
		}
		for _, ur := range unionGraph.Unresolved {
			if nodeSet[ur.File] {
				return "", nil, fmt.Sprintf("union graph has unresolved %s import in %s", ur.Class, ur.File)
			}
			if ur.ScopeTier == model.TierFull {
				return "", nil, fmt.Sprintf("union graph has repo-wide unresolved %s import in %s", ur.Class, ur.File)
			}
			if ur.ScopeTier != model.TierNone {
				for _, n := range nodes {
					if !strings.HasPrefix(n, "<") && eco.Within(n, ur.ScopeDir) {
						return "", nil, fmt.Sprintf("union graph unresolved %s import in %s covers closure scope %q", ur.Class, ur.File, ur.ScopeDir)
					}
				}
			}
		}
	}

	fileOIDs := make(map[string]string, len(nodes))
	fileDirs := make([]string, 0, 8)
	seenDir := map[string]bool{}
	addDir := func(d string) {
		if d == "" {
			d = "."
		}
		if !seenDir[d] {
			seenDir[d] = true
			fileDirs = append(fileDirs, d)
		}
	}
	addDir(u.Project)
	if u.Dir != "" {
		addDir(u.Dir)
	}
	for _, n := range nodes {
		if strings.HasPrefix(n, "<") {
			continue
		}
		if !t.Has(n) {
			return "", nil, "closure file missing in head tree: " + n
		}
		oid := t.Key(n)
		if oid == "" {
			return "", nil, "closure file has no OID: " + n
		}
		fileOIDs[n] = oid
		addDir(pathDir(n))
	}

	if fpc == nil {
		fpc = newFPContext(headGraph, t)
	}
	lockAndConfigOIDs := map[string]string{}
	addConfigFile := func(p string) string {
		if p == "" || strings.HasPrefix(p, "<") || !t.Has(p) {
			return ""
		}
		oid := t.Key(p)
		if oid == "" {
			return "lock/config file has no OID: " + p
		}
		lockAndConfigOIDs[p] = oid
		return ""
	}

	// 1. All repo-wide classify.Global inputs (.env, .python-version, Makefile, toolchain pins, CI files, etc.).
	for _, p := range fpc.globalFiles {
		if errWhy := addConfigFile(p); errWhy != "" {
			return "", nil, errWhy
		}
	}

	// 2. Explicit unit runner config file (e.g. config/pytest.ini, JVM LaunchConfig buildFile|wrapper, Gemfile, global.json).
	if u.Config != "" {
		if errWhy := addConfigFile(u.Config); errWhy != "" {
			return "", nil, errWhy
		}
		if u.Eco == jvm.Name {
			bf, wr := jvm.ParseLaunchConfig(u.Config)
			if errWhy := addConfigFile(bf); errWhy != "" {
				return "", nil, errWhy
			}
			if errWhy := addConfigFile(wr); errWhy != "" {
				return "", nil, errWhy
			}
		}
	}

	// 3. Graph RoleLock / RoleManifest / RoleConfig files covering the unit's directories (including ancestor config subdirs).
	for _, p := range fpc.roleFiles {
		if strings.HasPrefix(p, "<") || !t.Has(p) {
			continue
		}
		if !coversAnyDir(fileDirs, configScopeDir(pathDir(p))) {
			continue
		}
		if errWhy := addConfigFile(p); errWhy != "" {
			return "", nil, errWhy
		}
	}

	// 4. Ecosystem meta-build / cross-directory config files that may not be tagged RoleConfig or may live in sibling/config dirs.
	switch u.Eco {
	case node.Name:
		for _, p := range fpc.nodeTSConfigs {
			if errWhy := addConfigFile(p); errWhy != "" {
				return "", nil, errWhy
			}
		}
	case jvm.Name:
		for _, p := range fpc.jvmConfigs {
			if coversAnyDir(fileDirs, configScopeDir(pathDir(p))) {
				if errWhy := addConfigFile(p); errWhy != "" {
					return "", nil, errWhy
				}
			}
		}
	case dotnet.Name:
		for _, p := range fpc.dotnetConfigs {
			if errWhy := addConfigFile(p); errWhy != "" {
				return "", nil, errWhy
			}
		}
	case rust.Name:
		for _, p := range fpc.rustConfigs {
			if coversAnyDir(fileDirs, configScopeDir(pathDir(p))) {
				if errWhy := addConfigFile(p); errWhy != "" {
					return "", nil, errWhy
				}
			}
		}
	case ruby.Name:
		for _, p := range fpc.rubyConfigs {
			if coversAnyDir(fileDirs, configScopeDir(pathDir(p))) {
				if errWhy := addConfigFile(p); errWhy != "" {
					return "", nil, errWhy
				}
			}
		}
	}

	// 5. bgraph.toml itself when tracked in the tree.
	if t.Has(rules.FileName) {
		if errWhy := addConfigFile(rules.FileName); errWhy != "" {
			return "", nil, errWhy
		}
	}

	runnerStr := strings.Join([]string{u.Eco, u.Runner, u.Project, u.Package, u.Config, launcher, setup.key}, "\x1f")
	fp, trace, err := resultcache.ComputeFingerprint(resultcache.FingerprintInput{
		UnitID:            u.ID,
		Nodes:             nodes,
		Edges:             edges,
		FileOIDs:          fileOIDs,
		LockAndConfigOIDs: lockAndConfigOIDs,
		RunnerSetup:       runnerStr,
		EnvHash:           resultEnvHash(rulesKey),
	})
	if err != nil {
		return "", nil, err.Error()
	}
	return fp, trace, ""
}

// RecordPassedResults computes TASTING fingerprints and Verifying Traces (VT) at rev ("" = working tree) for each
// passed unit and persists verified entries in the state directory's SQLite result cache. Units that fail any
// fail-closed gate (user [[rule]] targets, unresolved/dynamic/pattern/fixture edges, whole-project units) are silently skipped.
func (ix *Index) RecordPassedResults(ctx context.Context, rev string, units []PassedUnit) (int, error) {
	if len(units) == 0 {
		return 0, nil
	}
	st, err := ix.resultStore()
	if err != nil {
		return 0, err
	}
	an, err := ix.analyzeRev(ctx, rev)
	if err != nil {
		return 0, err
	}
	return ix.recordUnitsOnAnalyzed(st, an, units, true, false)
}

func (ix *Index) recordUnitsOnAnalyzed(st *resultcache.Store, an *analyzed, units []PassedUnit, passed, flaky bool) (int, error) {
	headAnalyses := append(slices.Clone(an.Analyses), eco.LinkAnalysis(an.Tree))
	if ca := contract.BuildAnalysis(an.Tree, an.Rules); ca != nil {
		headAnalyses = append(headAnalyses, ca)
	}
	headGraph := graph.Build(headAnalyses...)
	fpc := newFPContext(headGraph, an.Tree)
	var allUnits []model.TestUnit
	for _, a := range an.Analyses {
		allUnits = append(allUnits, a.Tests...)
	}
	byID := map[string]model.TestUnit{}
	for _, u := range selector.DedupUnits(allUnits) {
		byID[u.ID] = u
	}
	now := time.Now().UTC()
	recorded := 0
	for _, pu := range units {
		u, ok := byID[pu.Unit]
		if !ok || u.Whole {
			continue
		}
		setup := ix.runnerSetupOf(an.Rules, u.Runner, u.Project)
		launcher := ix.runnerLauncherOf(an.Rules, an.Tree, u.Runner, u.Project)
		fp, trace, why := computeUnitFingerprint(headGraph, nil, an.Tree, fpc, an.Rules, an.RulesKey, u, setup, launcher)
		if why != "" {
			continue
		}
		if err := st.Put(resultcache.Entry{
			UnitID:      u.ID,
			Fingerprint: fp,
			Passed:      passed,
			Flaky:       flaky,
			DurationMs:  pu.DurationMs,
			RecordedAt:  now,
			Trace:       trace,
		}); err != nil {
			return recorded, err
		}
		recorded++
	}
	return recorded, nil
}

// goDeclaredTests parses every *_test.go file in dir and returns all top-level runnable Go tests
// (TestXxx(*testing.T) excluding TestMain, FuzzXxx(*testing.F), and ExampleXxx() with an Output comment).
// Returns ok=false on any missing test file or parse error (fail-closed).
func goDeclaredTests(t tree.Tree, dir string) ([]string, bool) {
	if t == nil {
		return nil, false
	}
	nd := normDir(dir)
	var testFiles []string
	for _, f := range t.Files() {
		if strings.HasSuffix(f, "_test.go") && normDir(pathDir(f)) == nd {
			testFiles = append(testFiles, f)
		}
	}
	if len(testFiles) == 0 {
		return nil, false
	}
	fset := token.NewFileSet()
	var tests []string
	for _, f := range testFiles {
		src, err := t.Read(f)
		if err != nil {
			return nil, false
		}
		file, err := parser.ParseFile(fset, f, src, parser.ParseComments)
		if err != nil {
			return nil, false
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name == nil || fn.Type == nil {
				continue
			}
			name := fn.Name.Name
			if name == "TestMain" {
				continue
			}
			switch {
			case isGoTestName(name, "Test") && isGoSingleTestingParam(fn.Type, "T"):
				tests = append(tests, name)
			case isGoTestName(name, "Fuzz") && isGoSingleTestingParam(fn.Type, "F"):
				tests = append(tests, name)
			case isGoTestName(name, "Example") && hasZeroParamsAndResults(fn.Type) && goFuncHasOutputComment(file, fn):
				tests = append(tests, name)
			}
		}
	}
	slices.Sort(tests)
	return slices.Compact(tests), true
}

func isGoTestName(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) == len(prefix) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[len(prefix):])
	return !unicode.IsLower(r)
}

func isGoSingleTestingParam(ft *ast.FuncType, kind string) bool {
	if ft.Results != nil && len(ft.Results.List) > 0 {
		return false
	}
	if ft.Params == nil || len(ft.Params.List) != 1 || len(ft.Params.List[0].Names) > 1 {
		return false
	}
	star, ok := ft.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := star.X.(type) {
	case *ast.SelectorExpr:
		return x.Sel != nil && x.Sel.Name == kind
	case *ast.Ident:
		return x.Name == kind
	}
	return false
}

func hasZeroParamsAndResults(ft *ast.FuncType) bool {
	return (ft.Params == nil || len(ft.Params.List) == 0) && (ft.Results == nil || len(ft.Results.List) == 0)
}

func goFuncHasOutputComment(file *ast.File, fn *ast.FuncDecl) bool {
	if fn.Body == nil {
		return false
	}
	for _, cg := range file.Comments {
		if cg.Pos() >= fn.Body.Pos() && cg.End() <= fn.Body.End() {
			for _, line := range strings.Split(cg.Text(), "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "Output:") || strings.HasPrefix(trimmed, "Unordered output:") {
					return true
				}
			}
		}
	}
	return false
}

// unitOwnedTestFiles returns all test files owned by a virtual/multi-file unit (jvm, dotnet, php, rust, cpp, swift, zig).
// Returns ok=false whenever owned test files cannot be enumerated cleanly (fail-closed).
func unitOwnedTestFiles(an *analyzed, unitAnalysis map[string]*eco.Analysis, u model.TestUnit) ([]string, bool) {
	ea := unitAnalysis[u.ID]
	if ea == nil || len(u.Files) == 0 {
		return nil, false
	}
	node := u.Files[0]
	var out []string
	switch u.Eco {
	case jvm.Name:
		for _, e := range ea.Edges {
			if e.From == node && e.Kind == model.EdgeImplicit && e.Spec == "module file" &&
				an.Tree.Has(e.To) && ea.Roles[e.To] == model.RoleTest {
				out = append(out, e.To)
			}
		}
	case dotnet.Name:
		for _, e := range ea.Edges {
			if e.From == node && an.Tree.Has(e.To) {
				switch strings.ToLower(path.Ext(e.To)) {
				case ".cs", ".fs", ".vb":
					out = append(out, e.To)
				}
			}
		}
	case php.Name:
		for _, e := range ea.Edges {
			if e.From == node && an.Tree.Has(e.To) && ea.Roles[e.To] == model.RoleTest {
				out = append(out, e.To)
			}
		}
	case swift.Runner:
		for _, e := range ea.Edges {
			if e.From == node && e.Kind == model.EdgeImplicit && an.Tree.Has(e.To) && ea.Roles[e.To] == model.RoleTest {
				out = append(out, e.To)
			}
		}
	case cpp.Name:
		targets := map[string]bool{node: true}
		for _, e := range ea.Edges {
			if e.From == node && strings.HasPrefix(e.To, "<cpp:") && strings.Contains(e.To, "::target:") {
				targets[e.To] = true
			}
		}
		for _, e := range ea.Edges {
			if targets[e.From] && an.Tree.Has(e.To) && ea.Roles[e.To] == model.RoleTest {
				out = append(out, e.To)
			}
		}
	case rust.Name:
		for _, f := range an.Tree.Files() {
			if !strings.HasSuffix(f, ".rs") {
				continue
			}
			if !slices.Contains(rust.DirectOwners(ea, f), u.ID) {
				continue
			}
			if ea.Roles[f] == model.RoleTest {
				out = append(out, f)
				continue
			}
			if b, err := an.Tree.Read(f); err == nil && rustAuditFnRe.Match(b) {
				out = append(out, f)
			}
		}
	case zig.Name:
		for _, e := range ea.Edges {
			if e.From == node && an.Tree.Has(e.To) && ea.Roles[e.To] == model.RoleTest {
				out = append(out, e.To)
			}
		}
	default:
		return nil, false
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out, len(out) > 0
}

// RecordAuditResults ingests parsed test-runner results into the TASTING verifying-trace cache.
// Fail-closed rules:
//   - Any mapped flaky-retried unit is permanently poisoned (flaky=true, passed=false) and excluded from pass caching.
//   - Any mapped failing unit is recorded as passed=false (poisoning any prior pass on that exact fingerprint as flaky).
//   - Any mapped unit with skipped/pending/not-executed cases or active ClassFilter on ch is excluded from pass caching.
//   - If ANY failure, flaky case, or skipped case in results is unmapped, zero passing units are recorded (fail-closed).
//   - Multi-file / virtual units (Go packages, JVM, .NET, PHP, Rust, C/C++, Swift, Zig) are only cached when EVERY
//     declared test (Go) or owned test file (virtual ecosystems) has a mapped clean passing case in results.
func (ix *Index) RecordAuditResults(ctx context.Context, ch Change, results []AuditResult) (int, error) {
	if len(results) == 0 {
		return 0, nil
	}
	st, err := ix.resultStore()
	if err != nil {
		return 0, err
	}
	rev := ""
	if !ch.Worktree && ch.Head != "" {
		rev = ch.Head
	}
	an, err := ix.analyzeRev(ctx, rev)
	if err != nil {
		return 0, err
	}

	excludedUnits := map[string]bool{}
	if ch.Base != "" {
		selCh := ch
		selCh.ReusePassed = false
		sel, serr := ix.Select(ctx, selCh)
		if serr != nil {
			return 0, serr
		}
		for _, t := range sel.Tests {
			if t.ClassFilter {
				excludedUnits[t.Unit] = true
			}
		}
	}

	var known, fileProjects []string
	fileUnits := map[string][]string{}
	byPkg := map[string][]model.TestUnit{}
	byID := map[string]model.TestUnit{}
	unitAnalysis := map[string]*eco.Analysis{}
	for _, a := range an.Analyses {
		for _, u := range a.Tests {
			byID[u.ID] = u
			unitAnalysis[u.ID] = a
			switch u.Eco {
			case node.Name, python.Name, ruby.Name, dart.Name, elixir.Name:
				if !slices.Contains(fileProjects, u.Project) {
					fileProjects = append(fileProjects, u.Project)
				}
			}
			for _, f := range u.Files {
				if !strings.HasPrefix(f, "<") {
					known = append(known, f)
					fileUnits[f] = addUniqueStr(fileUnits[f], u.ID)
					if !slices.Contains(fileProjects, u.Project) {
						fileProjects = append(fileProjects, u.Project)
					}
				}
			}
			if u.Eco == golang.Name && u.Package != "" {
				byPkg[u.Package] = append(byPkg[u.Package], u)
			}
		}
	}
	slices.Sort(known)
	known = slices.Compact(known)

	var altRoots []string
	if r, err := filepath.EvalSymlinks(ix.repo.Root); err == nil && r != ix.repo.Root {
		altRoots = append(altRoots, r)
	}
	vix := newVirtualAuditIndex(ix.repo.Root, altRoots, an)

	resolveCase := func(r AuditResult, m *audit.Mapper, resDir string, f audit.Failure) (unitID, file, cls string, extraUnits []string, ok bool) {
		if f.Package != "" {
			if us := byPkg[f.Package]; len(us) == 1 {
				c := ""
				if f.Case != "" {
					c, _, _ = strings.Cut(f.Case, "/")
				}
				return us[0].ID, "", c, nil, true
			}
			return "", "", "", nil, false
		}
		if r.Format != audit.FormatTRX && len(known) > 0 {
			mappedFile, out := m.Map(f.Candidates)
			if out == audit.Mapped {
				if us := fileUnits[mappedFile]; len(us) == 1 {
					return us[0], mappedFile, "", nil, true
				}
				return "", "", "", fileUnits[mappedFile], false
			}
			if out == audit.Ambiguous {
				return "", "", "", nil, false
			}
		}
		matches, amb := vix.resolve(f, r.Format, resDir)
		if amb || len(matches) == 0 {
			return "", "", "", nil, false
		}
		uid := matches[0].unit.ID
		candFile := matches[0].file
		candClass := matches[0].class
		var allUIDs []string
		for _, cand := range matches {
			allUIDs = addUniqueStr(allUIDs, cand.unit.ID)
		}
		if len(allUIDs) > 1 {
			return "", "", "", allUIDs, false
		}
		for _, cand := range matches[1:] {
			if cand.file != candFile {
				candFile = ""
			}
			if cand.class != candClass {
				candClass = ""
			}
		}
		return uid, candFile, candClass, nil, true
	}

	failedUnits := map[string]bool{}
	flakyUnits := map[string]bool{}
	skippedUnits := map[string]bool{}
	passedUnits := map[string]bool{}
	passedDur := map[string]int64{}
	goPkgDur := map[string]int64{}
	goPkgPassed := map[string]bool{}
	passedGoTests := map[string]map[string]bool{}
	passedFiles := map[string]map[string]bool{}
	unmappedBlocking := false

	for _, r := range results {
		resDir := ""
		if r.Source != "" {
			if abs, err := filepath.Abs(filepath.Dir(r.Source)); err == nil {
				resDir = abs
			}
		}
		m := &audit.Mapper{Root: ix.repo.Root, AltRoots: altRoots, ResultsDir: resDir, Known: known, Projects: fileProjects}
		for _, f := range r.Failures {
			uid, _, _, extra, ok := resolveCase(r, m, resDir, f)
			if !ok {
				unmappedBlocking = true
				for _, eu := range extra {
					failedUnits[eu] = true
				}
				continue
			}
			failedUnits[uid] = true
		}
		for _, f := range r.Flaky {
			uid, _, _, extra, ok := resolveCase(r, m, resDir, f)
			if !ok {
				unmappedBlocking = true
				for _, eu := range extra {
					flakyUnits[eu] = true
				}
				continue
			}
			flakyUnits[uid] = true
		}
		for _, f := range r.Skipped {
			uid, _, _, _, ok := resolveCase(r, m, resDir, f)
			if !ok {
				unmappedBlocking = true
				continue
			}
			skippedUnits[uid] = true
		}
		for _, p := range r.Passed {
			f := audit.Failure{
				Test:       p.Test,
				Candidates: p.Candidates,
				Classname:  p.Classname,
				Suite:      p.Suite,
				Case:       p.Case,
				Storage:    p.Storage,
				Package:    p.Package,
			}
			uid, mappedFile, mappedClass, _, ok := resolveCase(r, m, resDir, f)
			if !ok {
				continue
			}
			passedUnits[uid] = true
			if mappedFile != "" {
				if passedFiles[uid] == nil {
					passedFiles[uid] = map[string]bool{}
				}
				passedFiles[uid][mappedFile] = true
			}
			u := byID[uid]
			if u.Eco == golang.Name {
				if r.Format == audit.FormatGoJSON {
					if p.Case == "" && p.Test == "(package passed)" {
						goPkgPassed[uid] = true
						goPkgDur[uid] = p.DurationMs
					} else {
						passedDur[uid] += p.DurationMs
						if mappedClass != "" {
							if passedGoTests[uid] == nil {
								passedGoTests[uid] = map[string]bool{}
							}
							passedGoTests[uid][mappedClass] = true
						}
					}
				} else {
					goPkgPassed[uid] = true
					passedDur[uid] += p.DurationMs
					if mappedClass != "" && mappedClass != goPkgLevelClass {
						if passedGoTests[uid] == nil {
							passedGoTests[uid] = map[string]bool{}
						}
						passedGoTests[uid][mappedClass] = true
					}
				}
				continue
			}
			passedDur[uid] += p.DurationMs
		}
	}

	// Poison any flaky-retried units first (permanently marks flaky=1, passed=0 even if never seen before).
	if len(flakyUnits) > 0 {
		flakyList := make([]PassedUnit, 0, len(flakyUnits))
		for uid := range flakyUnits {
			flakyList = append(flakyList, PassedUnit{Unit: uid})
		}
		slices.SortFunc(flakyList, func(a, b PassedUnit) int { return strings.Compare(a.Unit, b.Unit) })
		if _, err := ix.recordUnitsOnAnalyzed(st, an, flakyList, false, true); err != nil {
			return 0, err
		}
	}

	// Poison any failed unit's fingerprint (marks flaky if it previously passed on this exact fingerprint).
	if len(failedUnits) > 0 {
		failList := make([]PassedUnit, 0, len(failedUnits))
		for uid := range failedUnits {
			if flakyUnits[uid] {
				continue
			}
			failList = append(failList, PassedUnit{Unit: uid})
		}
		if len(failList) > 0 {
			slices.SortFunc(failList, func(a, b PassedUnit) int { return strings.Compare(a.Unit, b.Unit) })
			if _, err := ix.recordUnitsOnAnalyzed(st, an, failList, false, false); err != nil {
				return 0, err
			}
		}
	}
	if unmappedBlocking {
		return 0, nil
	}

	passList := make([]PassedUnit, 0, len(passedUnits))
	for uid := range passedUnits {
		if failedUnits[uid] || flakyUnits[uid] || skippedUnits[uid] || excludedUnits[uid] {
			continue
		}
		u, ok := byID[uid]
		if !ok || u.Whole {
			continue
		}
		if u.Eco == golang.Name {
			if !goPkgPassed[uid] {
				continue
			}
			declared, ok := goDeclaredTests(an.Tree, u.Dir)
			if !ok {
				continue
			}
			if len(declared) == 0 {
				if len(passedGoTests[uid]) == 0 {
					continue
				}
			} else {
				allRan := true
				for _, fn := range declared {
					if !passedGoTests[uid][fn] {
						allRan = false
						break
					}
				}
				if !allRan {
					continue
				}
			}
			dur := goPkgDur[uid]
			if dur == 0 {
				dur = passedDur[uid]
			}
			passList = append(passList, PassedUnit{Unit: uid, DurationMs: dur})
			continue
		}
		if len(u.Files) == 1 && !strings.HasPrefix(u.Files[0], "<") && an.Tree.Has(u.Files[0]) {
			if !passedFiles[uid][u.Files[0]] {
				continue
			}
			passList = append(passList, PassedUnit{Unit: uid, DurationMs: passedDur[uid]})
			continue
		}
		reqFiles, ok := unitOwnedTestFiles(an, unitAnalysis, u)
		if !ok || len(reqFiles) == 0 {
			continue
		}
		allCovered := true
		for _, rf := range reqFiles {
			if !passedFiles[uid][rf] {
				allCovered = false
				break
			}
		}
		if !allCovered {
			continue
		}
		passList = append(passList, PassedUnit{Unit: uid, DurationMs: passedDur[uid]})
	}
	slices.SortFunc(passList, func(a, b PassedUnit) int { return strings.Compare(a.Unit, b.Unit) })
	return ix.recordUnitsOnAnalyzed(st, an, passList, true, false)
}

// applyResultCache elides precise selected units whose TASTING fingerprint and Verifying Trace (VT) hit a verified
// passing run in the state directory's SQLite store. Strictly opt-in (ch.ReusePassed) and strictly fail-closed.
func (ix *Index) applyResultCache(ch Change, in selector.Input, res selector.Result, rulesKey string, sel Selection) Selection {
	if !ch.ReusePassed || len(sel.Tests) == 0 {
		return sel
	}
	if sel.Scope == model.TierFull {
		return sel
	}
	for _, w := range sel.Widening {
		if w.Tier == model.TierFull || w.Reason == model.ReasonGlobalInput {
			return sel
		}
	}
	for _, c := range res.Changes {
		if c.Rule {
			return sel
		}
	}
	if ix.stateDir == "" || res.Graph == nil || len(res.HeadAnalyses) == 0 || in.HeadTree == nil {
		return sel
	}
	st, err := ix.resultStore()
	if err != nil {
		return sel
	}
	headAnalyses := res.HeadAnalyses
	if res.ContractSkipped {
		// The selector skips the contract pass when no contract spec changed; units coupled to a contract (EdgeContract,
		// never verifiable) must still be refused, so build the head contract analysis here.
		if ca := contract.BuildAnalysis(in.HeadTree, in.Rules); ca != nil {
			headAnalyses = append(slices.Clone(headAnalyses), ca)
		}
	}
	headGraph := graph.Build(headAnalyses...)
	fpc := newFPContext(headGraph, in.HeadTree)
	always := dynamic.AlwaysRun(sel)
	ht := in.HeadTree
	oidAt := func(p string) string {
		if !ht.Has(p) {
			return ""
		}
		return ht.Key(p)
	}

	out := sel
	out.Tests = make([]model.SelectedTest, 0, len(sel.Tests))
	out.CachedPassed = slices.Clone(sel.CachedPassed)
	out.Notes = slices.Clone(sel.Notes)

	elided := 0
	for _, t := range sel.Tests {
		if t.Widened || t.Whole || t.ClassFilter || t.Flaky || dynamic.AlwaysRunUnit(always, t.Unit) || hasRuleReason(t.Reasons) {
			out.Tests = append(out.Tests, t)
			continue
		}
		u := model.TestUnit{
			Eco:     res.UnitEco[t.Unit],
			ID:      t.Unit,
			Project: t.Project,
			Files:   t.Files,
			Runner:  t.Runner,
			Package: t.Package,
			Config:  t.Config,
			Dir:     t.Dir,
		}
		setup := ix.runnerSetupOf(in.Rules, t.Runner, t.Project)
		launcher := t.Launcher
		if launcher == "" {
			launcher = ix.runnerLauncherOf(in.Rules, ht, t.Runner, t.Project)
		}
		fp, _, why := computeUnitFingerprint(headGraph, res.Graph, ht, fpc, in.Rules, rulesKey, u, setup, launcher)
		if why != "" {
			out.Tests = append(out.Tests, t)
			continue
		}
		entry, hit, _ := st.Lookup(t.Unit, fp, oidAt)
		if !hit {
			out.Tests = append(out.Tests, t)
			continue
		}
		out.CachedPassed = append(out.CachedPassed, model.CachedTest{
			Unit:        t.Unit,
			Fingerprint: fp,
			Recorded:    entry.RecordedAt,
			DurationMs:  entry.DurationMs,
			Reason:      fmt.Sprintf("verified passing verifying-trace cache hit (%d closure files)", len(entry.Trace)),
		})
		elided++
	}
	if elided == 0 {
		return sel
	}
	if len(out.Tests) == 0 && out.Scope != model.TierFull {
		out.Scope = model.TierNone
	}
	if out.IndexStats != nil {
		stats := make(map[string]int, len(out.IndexStats)+1)
		for k, v := range out.IndexStats {
			stats[k] = v
		}
		stats["cached_passed"] = len(out.CachedPassed)
		out.IndexStats = stats
	}
	out.Notes = append(out.Notes, fmt.Sprintf("result cache elided %d precise test unit(s) with verified passing traces", elided))
	return out
}
