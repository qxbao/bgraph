package dartdyn

import (
	"bytes"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/pathx"
	dartscan "github.com/qxbao/bgraph/internal/scan/dart"
	"github.com/qxbao/bgraph/internal/tree"
)

// RepoRel converts an OS file path or file:// URI into a clean repo-relative slash path, or "" if it lies outside root.
func RepoRel(root, raw string) string {
	if raw == "" {
		return ""
	}
	p := raw
	if strings.HasPrefix(p, "file://") {
		var err error
		p, err = fileURIToPath(p)
		if err != nil {
			return ""
		}
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return ""
	}
	absRoot = pathx.Real(absRoot)
	absP, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	// The file itself may be gone (a generated file deleted since): resolve its longest existing ancestor.
	absP = pathx.Real(absP)
	rel, err := filepath.Rel(absRoot, absP)
	if err != nil {
		return ""
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return ""
	}
	return path.Clean(rel)
}

func mapCoverageSource(root string, pc *PackageConfig, src string) (rel string, inRepo bool) {
	if strings.HasPrefix(src, "dart:") {
		return "", false
	}
	if strings.HasPrefix(src, "package:") {
		abs, ok := pc.ResolvePackageURI(src)
		if !ok {
			return "", false
		}
		rel = RepoRel(root, abs)
		return rel, rel != ""
	}
	rel = RepoRel(root, src)
	return rel, rel != ""
}

// RecordOf turns one Outcome into a dynamic.Record (docs/dynamic-layer.md §14.3).
// It enforces the mandatory canary, maps VM JSON or Flutter LCOV coverage into Deps and LineCov, adds statically imported
// repo .dart files omitted by coverage without LineCov (fail-closed), and audits every recorded dependency for untraceable
// runtime I/O (dart:io, dart:ffi, dart:isolate, dart:mirrors, Flutter asset/golden bundles).
func RecordOf(o Outcome, u Unit, wt tree.Tree, root, env, commit string, now time.Time) dynamic.Record {
	r := dynamic.Record{
		Eco:       Eco,
		Unit:      u.ID,
		Collector: CollectorID,
		Commit:    commit,
		Deps:      map[string]string{},
		LineCov:   map[string]string{},
		Env:       env,
		Recorded:  now.UTC(),
	}
	var why []string
	switch {
	case o.TimedOut:
		why = append(why, "timed out")
	case o.Err != "":
		why = append(why, o.Err)
	}
	if len(o.Reporter.NonVMPlatforms) > 0 {
		why = append(why, "non-VM test platform "+strings.Join(o.Reporter.NonVMPlatforms, ",")+" (VM coverage unavailable)")
	}
	if o.CoverageErr != "" {
		why = append(why, o.CoverageErr)
	}
	if o.Reporter.Events == 0 {
		why = append(why, "missing JSON reporter output")
	} else if !o.Reporter.Done {
		why = append(why, "test runner did not finish cleanly")
	} else if o.Reporter.Ran == 0 {
		why = append(why, "zero tests ran")
	}

	mergedHits := map[string]map[int]int{}
	for src, hits := range o.Coverage {
		rel, inRepo := mapCoverageSource(root, u.PkgConfig, src)
		if !inRepo {
			continue
		}
		if isDartToolPath(rel) {
			continue
		}
		if !wt.Has(rel) {
			why = append(why, "executed untracked repository file "+rel)
			continue
		}
		if mergedHits[rel] == nil {
			mergedHits[rel] = map[int]int{}
		}
		for ln, cnt := range hits {
			mergedHits[rel][ln] += cnt
		}
	}

	for rel, hits := range mergedHits {
		if k := wt.Key(rel); k != "" {
			r.Deps[rel] = k
		} else {
			why = append(why, "cannot hash "+rel)
		}
		if lc := FormatLineCov(hits); lc != "|" {
			r.LineCov[rel] = lc
		}
	}

	// Mandatory canary check: the unit's own test file must have been observed executing.
	switch o.CoverageFormat {
	case "lcov":
		if !suiteMatchesUnit(o.Reporter.Suites, u) {
			why = append(why, "missing test suite canary for "+u.ID)
		}
		if len(o.Coverage) == 0 && hasLibStaticDep(u.StaticDeps) {
			why = append(why, "empty LCOV coverage report for "+u.ID)
		}
		if wt.Has(u.ID) {
			if k := wt.Key(u.ID); k != "" {
				r.Deps[u.ID] = k
			}
		}
	default: // "vm-json"
		if !hasExecutedLine(mergedHits[u.ID]) {
			why = append(why, "missing coverage canary for "+u.ID)
		}
	}

	// Fail-closed: include any statically imported repo .dart file omitted by coverage (e.g. conditional/deferred imports or
	// Flutter test helpers outside lib/) in Deps WITHOUT a LineCov entry so any edit to it keeps the unit.
	for _, sd := range u.StaticDeps {
		if !wt.Has(sd) {
			continue
		}
		if _, ok := r.Deps[sd]; !ok {
			if k := wt.Key(sd); k != "" {
				r.Deps[sd] = k
			}
		}
	}
	// Ensure the unit's own file is always hashed in Deps when present in the tree.
	if wt.Has(u.ID) {
		if _, ok := r.Deps[u.ID]; !ok {
			if k := wt.Key(u.ID); k != "" {
				r.Deps[u.ID] = k
			}
		}
	}

	// Audit every recorded Dart dependency (and transitively any external pub packages they import via package_config.json)
	// for untraceable runtime I/O (dart:io, dart:ffi, dart:isolate, dart:mirrors, Flutter assets/goldens) so Dart VM coverage
	// never hides a text file read or native/process/isolate side effect.
	depFiles := make([]string, 0, len(r.Deps))
	for f := range r.Deps {
		depFiles = append(depFiles, f)
	}
	slices.Sort(depFiles)
	extCache := map[string]string{}
	auditedRepo := map[string]bool{}
	for _, f := range depFiles {
		auditedRepo[f] = true
	}
	for i := 0; i < len(depFiles); i++ {
		f := depFiles[i]
		if !dart.DynamicSource(f) {
			continue
		}
		src, err := wt.Read(f)
		if err != nil {
			why = append(why, "cannot read dependency "+f)
			continue
		}
		reasons, extraRepo := auditDartSource(f, src, root, u.PkgConfig, extCache)
		why = append(why, reasons...)
		// package:coverage drops the lines these markers name from the report (Flutter's LCOV applies them), so an executed
		// line could look unexecuted or uninstrumented and an edit to it would be narrowed away.
		if bytes.Contains(src, []byte("coverage:ignore")) {
			why = append(why, "coverage:ignore markers hide lines from coverage: "+f)
		}
		for _, rf := range extraRepo {
			if !auditedRepo[rf] && wt.Has(rf) {
				auditedRepo[rf] = true
				depFiles = append(depFiles, rf)
			}
		}
	}

	why = dedupeStrings(why)
	if len(r.LineCov) == 0 {
		r.LineCov = nil
	}
	r.Pass = !o.TimedOut && o.Err == "" && o.Exit == 0 && o.Reporter.Done && o.Reporter.Success && !o.Reporter.LoadFailed &&
		o.Reporter.Ran > 0 && o.Reporter.Failed == 0
	r.Complete = len(why) == 0
	r.Incomplete = strings.Join(why, "; ")
	return r
}

func isDartToolPath(rel string) bool {
	return rel == ".dart_tool" || strings.HasPrefix(rel, ".dart_tool/") || strings.Contains(rel, "/.dart_tool/")
}

func hasExecutedLine(hits map[int]int) bool {
	for _, cnt := range hits {
		if cnt > 0 {
			return true
		}
	}
	return false
}

func suiteMatchesUnit(suites []SuiteInfo, u Unit) bool {
	wantRel := relToProject(u.Project, u.ID)
	for _, s := range suites {
		sp := filepath.ToSlash(strings.TrimSpace(s.Path))
		if sp == "" {
			continue
		}
		if path.Clean(sp) == path.Clean(u.ID) || (wantRel != "" && path.Clean(sp) == path.Clean(wantRel)) ||
			strings.HasSuffix(sp, "/"+u.ID) || (wantRel != "" && strings.HasSuffix(sp, "/"+wantRel)) {
			return true
		}
	}
	return false
}

func hasLibStaticDep(deps []string) bool {
	for _, d := range deps {
		if strings.HasPrefix(d, "lib/") || strings.Contains(d, "/lib/") {
			return true
		}
	}
	return false
}

// untraceablePackages are external pub packages whose APIs perform runtime filesystem, process, native, or golden I/O
// unobserved by Dart VM coverage.
var untraceableIOPackages = []string{
	"file/",
	"io/",
	"process/",
	"test_process/",
	"cli_util/",
	"universal_io/",
	"cross_file/",
	"flutter_goldens/",
}

// sourceReadingPackages are external pub packages that read Dart sources, generated outputs or golden images from disk
// (static analysis, code-generation test harnesses, golden-file toolkits): what they read is not executed, so VM coverage
// does not see it.
var sourceReadingPackages = []string{
	"analyzer/",
	"analyzer_plugin/",
	"analyzer_testing/",
	"build/",
	"build_runner/",
	"build_runner_core/",
	"build_test/",
	"source_gen/",
	"source_gen_test/",
	"golden_toolkit/",
	"alchemist/",
}

// flutterAssetIdents are identifiers indicating Flutter asset bundle or golden file I/O unobserved by VM coverage.
var flutterAssetIdents = map[string]bool{
	"rootBundle":           true,
	"AssetBundle":          true,
	"PlatformAssetBundle":  true,
	"NetworkAssetBundle":   true,
	"DefaultAssetBundle":   true,
	"matchesGoldenFile":    true,
	"goldenFileComparator": true,
	"LocalFileComparator":  true,
}

// safeExternalDartImports are the minimal conventional Dart/Flutter test harness entry points whose own runner
// internals use dart:io/dart:isolate, while their known unobserved repo-I/O APIs (spawnHybrid*, matchesGoldenFile,
// rootBundle, LocalFileComparator) are caught directly in repository code by dartscan.Scan and flutterAssetIdents.
var safeExternalDartImports = map[string]bool{
	"test/test.dart":                 true,
	"test/expect.dart":               true,
	"test/scaffolding.dart":          true,
	"flutter_test/flutter_test.dart": true,
	"matcher/matcher.dart":           true,
	"checks/checks.dart":             true,
}

// maxExternalAuditFiles bounds transitive BFS over an external pub package before failing closed.
const maxExternalAuditFiles = 512

// auditDartSource returns incomplete reasons for any construct in Dart file f that Dart VM coverage cannot observe
// (dart:io filesystem/process I/O, dart:ffi native calls, dart:isolate / spawnUri, dart:mirrors, Flutter asset/golden I/O,
// or an external pub package outside safeExternalDartImports that cannot be transitively verified pure via pc).
// extraRepo lists any repo-local Dart files reached through package: imports so the caller audits them too.
func auditDartSource(file string, src []byte, root string, pc *PackageConfig, extCache map[string]string) (reasons []string, extraRepo []string) {
	res := dartscan.Scan(src)
	if res.Uncertain {
		reasons = append(reasons, "uncertain scan of "+file+" ("+res.UncertainReason+")")
	}
	for _, im := range res.Imports {
		switch im.Kind {
		case model.ImportDartProcess:
			reasons = append(reasons, "uses dart:io or process I/O (unobserved by Dart VM coverage): "+file)
		case model.ImportDartLoad:
			reasons = append(reasons, "spawns isolate or loads dynamic URI (unobserved by Dart VM coverage): "+file)
		case model.ImportDartImport, model.ImportDartExport, model.ImportDartPart:
			u, err := url.PathUnescape(im.Spec)
			if err != nil || u != im.Spec || strings.ContainsRune(u, '\x00') {
				reasons = append(reasons, "escaped import URI (unobserved by Dart VM coverage): "+file)
				continue
			}
			low := strings.ToLower(u)
			switch {
			case low == "dart:io" || low == "dart:cli":
				reasons = append(reasons, "uses dart:io or process I/O (unobserved by Dart VM coverage): "+file)
			case low == "dart:ffi" || low == "dart:nativewrappers":
				reasons = append(reasons, "uses dart:ffi (native code is unobserved by Dart VM coverage): "+file)
			case low == "dart:isolate":
				reasons = append(reasons, "spawns isolate or loads dynamic URI (unobserved by Dart VM coverage): "+file)
			case low == "dart:mirrors":
				reasons = append(reasons, "uses dart:mirrors (reflection is unobserved by Dart VM coverage): "+file)
			case strings.HasPrefix(low, "package:"):
				lowRest := strings.TrimPrefix(low, "package:")
				pkgName, _, _ := strings.Cut(lowRest, "/")
				if pkgName == "" {
					pkgName = lowRest
				}
				if strings.HasPrefix(lowRest, "ffi/") {
					reasons = append(reasons, "uses dart:ffi (native code is unobserved by Dart VM coverage): "+file)
					continue
				}
				denied := false
				for _, pfx := range untraceableIOPackages {
					if strings.HasPrefix(lowRest, pfx) {
						reasons = append(reasons, "uses dart:io or process I/O (unobserved by Dart VM coverage): "+file)
						denied = true
						break
					}
				}
				if denied {
					continue
				}
				for _, pfx := range sourceReadingPackages {
					if strings.HasPrefix(lowRest, pfx) {
						reasons = append(reasons, "reads sources or goldens through package:"+strings.TrimSuffix(pfx, "/")+" (unobserved by Dart VM coverage): "+file)
						denied = true
						break
					}
				}
				if denied {
					continue
				}
				if pc.FrameworkPackage(pkgName) {
					continue
				}
				if abs, ok := pc.ResolvePackageURI(u); ok {
					if rel := RepoRel(root, abs); rel != "" {
						extraRepo = append(extraRepo, rel)
						continue
					}
					if safeExternalDartImports[lowRest] {
						continue
					}
					if why := auditExternalPackage(abs, pkgName, pc, extCache); why != "" {
						reasons = append(reasons, formatExternalAuditReason(why, pkgName, file))
					}
					continue
				}
				if safeExternalDartImports[lowRest] {
					continue
				}
				reasons = append(reasons, "unverified external package "+pkgName+" (not resolved by package_config.json; cannot audit for unobserved I/O): "+file)
			}
		}
	}
	lx := dartscan.Lex(src)
	if lx.Problem != "" && !res.Uncertain {
		reasons = append(reasons, "uncertain scan of "+file+" ("+lx.Problem+")")
	}
	for _, seg := range lx.Segments {
		for _, tok := range seg {
			if tok.Kind == dartscan.Word && flutterAssetIdents[tok.Text] {
				reasons = append(reasons, "reads Flutter assets or goldens (unobserved by Dart VM coverage): "+file)
				goto doneTokens
			}
		}
	}
doneTokens:
	return dedupeStrings(reasons), extraRepo
}

func formatExternalAuditReason(why, pkgName, file string) string {
	if strings.HasPrefix(why, "unverified external package ") {
		return why + ": " + file
	}
	return why + ": " + file + " (via package:" + pkgName + ")"
}

// auditExternalPackage transitively audits an external pub package entry file on disk via pc.
// It returns "" only when every transitively reachable Dart file is readable, lexes cleanly, and performs no
// unobserved I/O (dart:io, dart:ffi, dart:isolate, dart:mirrors, Process/Isolate calls, or Flutter asset/golden I/O).
// Results are memoized in cache by cleaned entry path.
func auditExternalPackage(entryAbs, pkgName string, pc *PackageConfig, cache map[string]string) string {
	entryAbs = filepath.Clean(entryAbs)
	if cache != nil {
		if res, ok := cache[entryAbs]; ok {
			return res
		}
	}
	res := walkExternalPackage(entryAbs, pkgName, pc)
	if cache != nil {
		cache[entryAbs] = res
	}
	return res
}

func walkExternalPackage(entryAbs, pkgName string, pc *PackageConfig) string {
	visited := map[string]bool{entryAbs: true}
	queue := []string{entryAbs}
	for len(queue) > 0 {
		curAbs := queue[0]
		queue = queue[1:]
		if pc.BenignExternalFile(curAbs) {
			continue
		}
		src, err := os.ReadFile(curAbs)
		if err != nil {
			return "unverified external package " + pkgName + " (cannot read " + filepath.Base(curAbs) + ")"
		}
		scan := dartscan.Scan(src)
		if scan.Uncertain {
			return "unverified external package " + pkgName + " (uncertain scan of " + filepath.Base(curAbs) + ")"
		}
		lx := dartscan.Lex(src)
		if lx.Problem != "" {
			return "unverified external package " + pkgName + " (uncertain lex of " + filepath.Base(curAbs) + ")"
		}
		for _, seg := range lx.Segments {
			for _, tok := range seg {
				if tok.Kind == dartscan.Word && flutterAssetIdents[tok.Text] {
					return "reads Flutter assets or goldens (unobserved by Dart VM coverage)"
				}
			}
		}
		for _, im := range scan.Imports {
			switch im.Kind {
			case model.ImportDartProcess:
				return "uses dart:io or process I/O (unobserved by Dart VM coverage)"
			case model.ImportDartLoad:
				return "spawns isolate or loads dynamic URI (unobserved by Dart VM coverage)"
			case model.ImportDartImport, model.ImportDartExport, model.ImportDartPart:
				u, err := url.PathUnescape(im.Spec)
				if err != nil || u != im.Spec || strings.ContainsRune(u, '\x00') || strings.ContainsAny(u, "?#") {
					return "unverified external package " + pkgName + " (escaped or parameterized URI " + im.Spec + ")"
				}
				low := strings.ToLower(u)
				switch {
				case low == "dart:io" || low == "dart:cli":
					return "uses dart:io or process I/O (unobserved by Dart VM coverage)"
				case low == "dart:ffi" || low == "dart:nativewrappers":
					return "uses dart:ffi (native code is unobserved by Dart VM coverage)"
				case low == "dart:isolate":
					return "spawns isolate or loads dynamic URI (unobserved by Dart VM coverage)"
				case low == "dart:mirrors":
					return "uses dart:mirrors (reflection is unobserved by Dart VM coverage)"
				case strings.HasPrefix(low, "dart:"):
					continue
				case strings.HasPrefix(low, "package:"):
					lowRest := strings.TrimPrefix(low, "package:")
					if strings.HasPrefix(lowRest, "ffi/") {
						return "uses dart:ffi (native code is unobserved by Dart VM coverage)"
					}
					for _, pfx := range untraceableIOPackages {
						if strings.HasPrefix(lowRest, pfx) {
							return "uses dart:io or process I/O (unobserved by Dart VM coverage)"
						}
					}
					for _, pfx := range sourceReadingPackages {
						if strings.HasPrefix(lowRest, pfx) {
							return "reads sources or goldens through package:" + strings.TrimSuffix(pfx, "/") + " (unobserved by Dart VM coverage)"
						}
					}
					if safeExternalDartImports[lowRest] {
						continue
					}
					if next, _, _ := strings.Cut(lowRest, "/"); pc.FrameworkPackage(next) {
						continue
					}
					nextAbs, ok := pc.ResolvePackageURI(u)
					if !ok {
						return "unverified external package " + pkgName + " (unresolved " + u + ")"
					}
					nextAbs = filepath.Clean(nextAbs)
					if !visited[nextAbs] {
						if len(visited) >= maxExternalAuditFiles {
							return "unverified external package " + pkgName + " (exceeds transitive audit limit)"
						}
						visited[nextAbs] = true
						queue = append(queue, nextAbs)
					}
				default:
					if hasURIScheme(u) {
						return "unverified external package " + pkgName + " (unsupported URI scheme " + u + ")"
					}
					nextAbs := filepath.Clean(filepath.Join(filepath.Dir(curAbs), filepath.FromSlash(u)))
					if !visited[nextAbs] {
						if len(visited) >= maxExternalAuditFiles {
							return "unverified external package " + pkgName + " (exceeds transitive audit limit)"
						}
						visited[nextAbs] = true
						queue = append(queue, nextAbs)
					}
				}
			}
		}
	}
	return ""
}

func hasURIScheme(s string) bool {
	i := strings.IndexByte(s, ':')
	if i <= 0 {
		return false
	}
	slash := strings.IndexByte(s, '/')
	return slash < 0 || i < slash
}

func dedupeStrings(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
