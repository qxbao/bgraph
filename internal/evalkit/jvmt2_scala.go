package evalkit

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/eco/jvm"
)

// sbt and Mill T2 (Scala builds). The oracle is the JVM one (jvmt2.go): one-token bugs seeded into non-test Scala (and Java) source at
// R, the whole suite run on the mutated tree, and every red UNIT (sbt subproject, Mill module) must be selected. Two differences:
//
//   - Verdicts are per test. The baseline (two runs at R) records failing and flaky test IDs ("<unit>#<class>.<name>"), and a unit is
//     red for a mutant only when one of its tests outside that set fails, so one flaky test does not exclude its whole module.
//   - A report that maps to no unit of bgraph's analysis is attributed to "unmapped:<where>": bgraph cannot cover it except through a
//     whole-build unit, so such a red report is a miss unless the selection is whole.
//
// sbt: `sbt -batch <args> test` (`<target>/test ...` when the repo lists targets; `<project>/test ...` when confirming), reports
// from sbt's JUnit XML listener: sbt 1 <project base>/target/test-reports/TEST-*.xml, sbt 2 target/out/<platform>/<scala>/<project>/
// test-reports/TEST-*.xml. Mill: `<launcher> <args> <targets joined with +>` (default target `__.test`; tasks are separated with
// `+`, otherwise Mill passes them to the first task as arguments), reports from the test-report.xml Mill writes in the task's
// destination directory (out/<module path>/<test module>/testForked.dest/test-report.xml).

// scalaBuild reports whether the repo is an sbt or Mill build.
func (r T2Repo) scalaBuild() bool {
	return r.Eco == "jvm" && (r.Runner == jvm.RunnerSbt || r.Runner == jvm.RunnerMill)
}

// ---- mutation candidates ----

// scalaCandidateFile reports whether a repo path is mutable non-test Scala source: under a src/ directory (sbt src/main/scala, Mill
// <module>/src), outside test, integration-test, benchmark and sample directories, and outside the sbt and Mill meta-builds.
func scalaCandidateFile(f string) bool {
	if !strings.HasSuffix(f, ".scala") {
		return false
	}
	for _, p := range []string{"project/", "mill-build/", "out/"} {
		if strings.HasPrefix(f, p) {
			return false
		}
	}
	base := path.Base(f)
	for _, s := range []string{"Test.scala", "Tests.scala", "Spec.scala", "Suite.scala"} {
		if strings.HasSuffix(base, s) {
			return false
		}
	}
	segs := strings.Split(f, "/")
	for i, s := range segs[:len(segs)-1] {
		if s != "src" || i+1 >= len(segs)-1 {
			continue
		}
		switch next := strings.ToLower(segs[i+1]); {
		case next == "it" || next == "fun" || next == "jmh" || next == "bench" || next == "e2e" || next == "multi-jvm" || next == "integration",
			strings.HasPrefix(next, "test"):
			return false
		}
	}
	return cfSourceDir(f, "src/")
}

// scalaHeads are the first tokens of the declaration and directive lines a Scala scan skips.
var scalaHeads = map[string]bool{"import": true, "package": true, "class": true, "trait": true, "object": true, "enum": true, "type": true,
	"export": true}

// scalaMacroMarkers mark files that define macros: their code runs in the compiler, so a mutant there tests the compiler run.
var scalaMacroMarkers = []string{"scala.quoted", "scala.reflect.macros", "blackbox.Context", "whitebox.Context", "c.universe"}

// scalaOpChar reports whether c can be part of a Scala operator identifier.
func scalaOpChar(c byte) bool { return strings.IndexByte("!#%&*+-/:<=>?@\\^|~", c) >= 0 }

// scalaScan returns the mutation candidates of one Scala source file. Candidates come from the C-family rules (cfScanToks) on a
// Scala tokenization; an operator candidate glued to another operator character is dropped, since it is part of a longer
// Scala operator (`===`, `<=>`, `>=>`).
func scalaScan(src []byte) []rustCand {
	for _, m := range scalaMacroMarkers {
		if bytes.Contains(src, []byte(m)) {
			return nil
		}
	}
	var out []rustCand
	for _, c := range cfScanToks(src, lexScala(src), scalaHeads) {
		if c.Op != "true-false" && c.Op != "false-true" &&
			(c.Start > 0 && scalaOpChar(src[c.Start-1]) || c.End < len(src) && scalaOpChar(src[c.End])) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// lexScala returns the significant tokens of a Scala 2/3 source: comments (block comments nest) are dropped; string literals
// (plain, triple-quoted, interpolated with nested `${...}`), character literals and backquoted identifiers are single tokens.
func lexScala(src []byte) (toks []cfTok) {
	n := len(src)
	for i := 0; i < n; {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f':
			i++
		case c == '/' && i+1 < n && src[i+1] == '/':
			for i < n && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && src[i+1] == '*':
			i = scalaSkipComment(src, i)
		case c == '"':
			s := i
			i = scalaSkipString(src, i, false)
			toks = append(toks, cfTok{cfStr, s, i})
		case c == '`':
			s := i
			i++
			for i < n && src[i] != '`' && src[i] != '\n' {
				i++
			}
			if i < n && src[i] == '`' {
				i++
			}
			toks = append(toks, cfTok{cfName, s, i})
		case c == '\'':
			s := i
			switch {
			case i+1 < n && src[i+1] == '\\':
				i += 2
				for i < n && src[i] != '\'' && src[i] != '\n' {
					i++
				}
				if i < n && src[i] == '\'' {
					i++
				}
				toks = append(toks, cfTok{cfStr, s, i})
			case i+2 < n && src[i+1] != '\n' && src[i+2] == '\'':
				i += 3
				toks = append(toks, cfTok{cfStr, s, i})
			default: // symbol literal or Scala 3 quote ('{ ... }, '[T]): a lone operator token
				i++
				toks = append(toks, cfTok{cfOp, s, i})
			}
		case isIdentStart(c) || c == '@':
			s := i
			i++
			for i < n && isIdentChar(src[i]) {
				i++
			}
			if c != '@' && i < n && src[i] == '"' { // interpolated string: s"..", f"..", raw"..", custom interpolators
				i = scalaSkipString(src, i, true)
				toks = append(toks, cfTok{cfStr, s, i})
				continue
			}
			toks = append(toks, cfTok{cfName, s, i})
		case c >= '0' && c <= '9':
			s := i
			for i < n && (isIdentChar(src[i]) || src[i] == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9') {
				i++
			}
			toks = append(toks, cfTok{cfNum, s, i})
		default:
			s := i
			switch {
			case i+2 < n && cfOps3[string(src[i:i+3])]:
				i += 3
			case i+1 < n && cfOps2[string(src[i:i+2])]:
				i += 2
			default:
				i++
			}
			toks = append(toks, cfTok{cfOp, s, i})
		}
	}
	return toks
}

// scalaSkipComment returns the end of the (nesting) block comment starting at src[i].
func scalaSkipComment(src []byte, i int) int {
	n, depth := len(src), 0
	for i < n {
		switch {
		case i+1 < n && src[i] == '/' && src[i+1] == '*':
			depth++
			i += 2
		case i+1 < n && src[i] == '*' && src[i+1] == '/':
			depth--
			i += 2
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return n
}

// scalaSkipString returns the end of the string literal whose opening quote is src[i]. interp: an interpolated string, where `$$`
// is an escaped dollar and `${ ... }` holds an expression (which may contain strings and braces).
func scalaSkipString(src []byte, i int, interp bool) int {
	n := len(src)
	triple := i+2 < n && src[i+1] == '"' && src[i+2] == '"'
	if triple {
		j := i + 3
		for j < n {
			switch {
			case interp && src[j] == '$' && j+1 < n && src[j+1] == '{':
				j = scalaSkipBraces(src, j+1)
			case interp && src[j] == '$' && j+1 < n && src[j+1] == '$':
				j += 2
			case j+2 < n && src[j] == '"' && src[j+1] == '"' && src[j+2] == '"':
				j += 3
				for j < n && src[j] == '"' { // """a"""" ends at the last quote of the run
					j++
				}
				return j
			default:
				j++
			}
		}
		return n
	}
	j := i + 1
	for j < n {
		switch {
		case src[j] == '\\':
			j += 2
		case interp && src[j] == '$' && j+1 < n && src[j+1] == '{':
			j = scalaSkipBraces(src, j+1)
		case interp && src[j] == '$' && j+1 < n && src[j+1] == '$':
			j += 2
		case src[j] == '"':
			return j + 1
		case src[j] == '\n':
			return j
		default:
			j++
		}
	}
	return n
}

// scalaSkipBraces returns the index after the brace that closes the one at src[i], skipping nested strings and comments.
func scalaSkipBraces(src []byte, i int) int {
	n, depth := len(src), 0
	for i < n {
		c := src[i]
		switch {
		case c == '{':
			depth++
			i++
		case c == '}':
			depth--
			i++
			if depth == 0 {
				return i
			}
		case c == '"':
			i = scalaSkipString(src, i, i > 0 && isIdentChar(src[i-1]))
		case c == '/' && i+1 < n && src[i+1] == '*':
			i = scalaSkipComment(src, i)
		case c == '/' && i+1 < n && src[i+1] == '/':
			for i < n && src[i] != '\n' {
				i++
			}
		default:
			i++
		}
	}
	return n
}

// ---- unit index ----

// scUnitIndex adds the sbt or Mill units of one analyzed test unit to m (see jdUnitDirs): sbt units are keyed by project directory
// like Maven and Gradle; a Mill unit is keyed by its own ID and lists its test modules (`test` when the analysis has none).
func scUnitIndex(m map[string][]string, kind, id, project string, testMods []string) {
	if kind == jvm.RunnerMill {
		if len(testMods) == 0 {
			testMods = []string{"test"}
		}
		m[id] = append([]string(nil), testMods...)
		return
	}
	if project == "" {
		project = "."
	}
	m[project] = append(m[project], id)
}

// ---- reports ----

type juCase struct {
	Class   string     `xml:"classname,attr"`
	Name    string     `xml:"name,attr"`
	Failure []struct{} `xml:"failure"`
	Error   []struct{} `xml:"error"`
	Skipped []struct{} `xml:"skipped"`
}

type juSuite struct {
	Name     string   `xml:"name,attr"`
	Failures int      `xml:"failures,attr"`
	Errors   int      `xml:"errors,attr"`
	Cases    []juCase `xml:"testcase"`
}

// parseJUnitXML reads a JUnit XML report (a <testsuite> or a <testsuites> document) and returns its tests as "<class>.<name>" ->
// passed | failed (skipped tests are left out). A suite whose failure/error count exceeds its failing test cases (a suite that
// aborted before or after its tests) gets a failed "<suite>.<suite>" entry.
func parseJUnitXML(b []byte) (map[string]string, error) {
	suites, err := decodeJUnitSuites(b)
	if err != nil {
		return nil, err
	}
	return junitVerdicts(suites), nil
}

// decodeJUnitSuites reads the <testsuite> elements of a JUnit XML report (a <testsuite> or a <testsuites> document).
func decodeJUnitSuites(b []byte) ([]juSuite, error) {
	dec := xml.NewDecoder(bytes.NewReader(b))
	var suites []juSuite
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil, fmt.Errorf("no testsuite element")
		}
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "testsuite":
			var s juSuite
			if err := dec.DecodeElement(&s, &se); err != nil {
				return nil, err
			}
			suites = []juSuite{s}
		case "testsuites":
			var ss struct {
				Suites []juSuite `xml:"testsuite"`
			}
			if err := dec.DecodeElement(&ss, &se); err != nil {
				return nil, err
			}
			suites = ss.Suites
		default:
			return nil, fmt.Errorf("unexpected root element %q", se.Name.Local)
		}
		break
	}
	return suites, nil
}

// junitVerdicts turns decoded suites into "<class>.<name>" -> passed | failed (see parseJUnitXML).
func junitVerdicts(suites []juSuite) map[string]string {
	out := map[string]string{}
	for _, s := range suites {
		red := 0
		for _, c := range s.Cases {
			cls := c.Class
			if cls == "" {
				cls = s.Name
			}
			id := cls + "." + c.Name
			switch {
			case len(c.Failure)+len(c.Error) > 0:
				out[id] = "failed"
				red++
			case len(c.Skipped) > 0:
			case out[id] == "":
				out[id] = "passed"
			}
		}
		if s.Failures+s.Errors > red {
			out[s.Name+"."+s.Name] = "failed"
		}
	}
	return out
}

// junitClasses returns the test classes a JUnit XML report covers (its suite names and test case class names).
func junitClasses(b []byte) []string {
	suites, err := decodeJUnitSuites(b)
	if err != nil {
		return nil
	}
	var out []string
	for _, s := range suites {
		if s.Name != "" {
			out = append(out, s.Name)
		}
		for _, c := range s.Cases {
			if c.Class != "" {
				out = append(out, c.Class)
			}
		}
	}
	return scUniq(out)
}

// scReports parses the reports of the last run into per-test verdicts ("<unit>#<class>.<name>") and per-unit verdicts. dirs is the
// unit index (jdUnitDirs).
func (r T2Repo) scReports(root string, dirs map[string][]string) (tests, units map[string]string) {
	tests, units = map[string]string{}, map[string]string{}
	add := func(unit string, b []byte) {
		res, err := parseJUnitXML(b)
		if err != nil {
			return
		}
		for name, st := range res {
			id := unit + "#" + name
			if st == "failed" || tests[id] == "" {
				tests[id] = st
			}
			if st == "failed" || units[unit] == "" {
				units[unit] = st
			}
		}
	}
	if r.Runner == jvm.RunnerSbt {
		isReport := func(rel string) bool {
			_, _, ok := sbtReportPath(rel)
			return ok && strings.HasPrefix(path.Base(rel), "TEST-")
		}
		var classes map[string][]string // test class -> project directories declaring it, built on the first unmatched report
		walkReports(root, isReport, func(rel string, b []byte) {
			ids := sbtReportUnits(dirs, rel)
			if len(ids) == 1 && strings.HasPrefix(ids[0], "unmapped:") {
				if classes == nil {
					classes = sbtTestClassDirs(root, dirs)
				}
				if byClass := sbtUnitsByClass(dirs, classes, junitClasses(b)); len(byClass) > 0 {
					ids = byClass
				}
			}
			for _, id := range ids {
				add(id, b)
			}
		})
		return tests, units
	}
	for _, bd := range millBuildDirs(dirs) {
		base := root
		if bd != "." {
			base = filepath.Join(root, filepath.FromSlash(bd))
		}
		isReport := func(rel string) bool { return path.Base(rel) == "test-report.xml" }
		walkReports(filepath.Join(base, "out"), isReport, func(rel string, b []byte) {
			add(millReportUnit(dirs, bd, rel), b)
		})
	}
	return tests, units
}

// millBuildDirs returns the build directories of the Mill units in dirs ("." for a root build, which is also the default).
func millBuildDirs(dirs map[string][]string) []string {
	seen := map[string]bool{}
	var out []string
	for id := range dirs {
		if _, d, _, ok := jvm.ParseUnitID(id); ok && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		out = []string{"."}
	}
	sort.Strings(out)
	return out
}

// millReportUnit maps a test-report.xml (rel: relative to the build's out/ directory, e.g. "core/test/testForked.dest/test-report.xml")
// to its unit: the module unit owning that test module, else the whole-build unit, else "unmapped:mill:<build dir>:<task path>".
func millReportUnit(dirs map[string][]string, bd, rel string) string {
	segs := strings.Split(rel, "/")
	k := -1
	for i, s := range segs {
		if strings.HasSuffix(s, ".dest") {
			k = i
			break
		}
	}
	if k >= 2 {
		mod, testObj := segs[:k-1], segs[k-1]
		if id := jvm.UnitID(jvm.RunnerMill, bd, ":"+strings.Join(mod, ":")); len(dirs[id]) > 0 {
			for _, o := range dirs[id] {
				if o == testObj {
					return id
				}
			}
		}
	}
	if whole := jvm.UnitID(jvm.RunnerMill, bd, ":"); dirs[whole] != nil {
		return whole
	}
	task := rel
	if k > 0 {
		task = strings.Join(segs[:k], "/")
	}
	return "unmapped:mill:" + bd + ":" + task
}

// walkReports calls fn with the slash path (relative to dir) and content of every XML file below dir that want accepts, skipping VCS
// and IDE directories.
func walkReports(dir string, want func(rel string) bool, fn func(rel string, b []byte)) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", ".bsp", ".metals", ".bloop", ".idea":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".xml") {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || !want(filepath.ToSlash(rel)) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		fn(filepath.ToSlash(rel), b)
		return nil
	})
}

// removeMillReports deletes the test-report.xml files below the out/ directories of the Mill builds.
func removeMillReports(root string, dirs map[string][]string) {
	for _, bd := range millBuildDirs(dirs) {
		filepath.WalkDir(filepath.Join(root, filepath.FromSlash(bd), "out"), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && d.Name() == "test-report.xml" {
				os.Remove(p)
			}
			return nil
		})
	}
}

// ---- running ----

var scCompileErrRe = regexp.MustCompile(`(?i)compil\w* failed|Compilation failure|\[E\d{3}\]`)

// scCommand returns the launcher and arguments of a whole-suite run (only == nil) or of a run of the given units.
func (r T2Repo) scCommand(root string, dirs map[string][]string, only []string) (string, []string) {
	if r.Runner == jvm.RunnerSbt {
		args := append([]string{"-batch"}, r.Args...)
		task := sbtTestTask(root)
		whole := []string{task} // the root project's test, which runs every aggregated project's tests
		if len(r.Targets) > 0 {
			whole = nil
			for _, p := range r.Targets {
				whole = append(whole, p+"/"+task)
			}
		}
		if only == nil {
			return sbtExe(), append(args, whole...)
		}
		var tasks []string
		for _, u := range only {
			_, _, pp, ok := jvm.ParseUnitID(u)
			proj := strings.TrimPrefix(pp, ":")
			if !ok || proj == "" {
				return sbtExe(), append(args, whole...) // whole-build or unmapped unit: the whole suite
			}
			tasks = append(tasks, proj+"/"+task)
		}
		return sbtExe(), append(args, scUniq(tasks)...)
	}
	suite := r.Targets
	if len(suite) == 0 {
		suite = []string{"__.test"}
	}
	tasks := suite
	if only != nil {
		tasks = nil
		for _, u := range only {
			_, _, pp, ok := jvm.ParseUnitID(u)
			mod := strings.ReplaceAll(strings.TrimPrefix(pp, ":"), ":", ".")
			if !ok || mod == "" || len(dirs[u]) == 0 {
				tasks = suite
				break
			}
			for _, o := range dirs[u] {
				tasks = append(tasks, mod+"."+o)
			}
		}
	}
	args := append([]string(nil), r.Args...)
	for i, t := range scUniq(tasks) {
		if i > 0 {
			args = append(args, "+")
		}
		args = append(args, t)
	}
	return millExe(root), args
}

// sbtTestTask is the task that runs every test of a project: sbt 2 made test incremental (it skips test classes that passed
// before and whose dependencies Zinc sees unchanged, which would hide red tests from the oracle) and added testFull.
func sbtTestTask(root string) string {
	b, err := os.ReadFile(filepath.Join(root, "project", "build.properties"))
	if err != nil {
		return "test"
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == "sbt.version" && strings.HasPrefix(strings.TrimSpace(v), "2.") {
			return "testFull"
		}
	}
	return "test"
}

// sbtExe is the sbt launcher: $BGRAPH_EVAL_SBT, else sbt on PATH.
func sbtExe() string {
	if s := os.Getenv("BGRAPH_EVAL_SBT"); s != "" {
		return s
	}
	return "sbt"
}

// millExe is the Mill launcher: the repository's ./mill script when it has one, else $BGRAPH_EVAL_MILL, else mill on PATH.
func millExe(root string) string {
	if st, err := os.Stat(filepath.Join(root, "mill")); err == nil && !st.IsDir() {
		return filepath.Join(root, "mill")
	}
	if s := os.Getenv("BGRAPH_EVAL_MILL"); s != "" {
		return s
	}
	return "mill"
}

// scRunSuite is jdRunSuite for sbt and Mill builds.
func (r T2Repo) scRunSuite(ctx context.Context, root string, dirs map[string][]string, timeout time.Duration, only []string) (JDRun, time.Duration, bool, error) {
	t0 := time.Now()
	if r.Runner == jvm.RunnerSbt {
		removeSbtReports(root)
	} else {
		removeMillReports(root, dirs)
	}
	exe, args := r.scCommand(root, dirs, only)
	out, tl, to, err := runProc(ctx, root, r.jdEnv(), timeout, exe, args...)
	d := time.Since(t0)
	if ctx.Err() != nil {
		return JDRun{}, d, false, ctx.Err()
	}
	if to {
		return JDRun{}, d, true, nil
	}
	tests, units := r.scReports(root, dirs)
	run := JDRun{Units: units, Tests: tests}
	failing := false
	for _, st := range tests {
		failing = failing || st == "failed"
	}
	both := out + "\n" + tl
	switch {
	case err != nil && scCompileErrRe.MatchString(both):
		run.NoCompile, run.Detail = true, firstN(strings.TrimSpace(tail(both, 600)), 300)
	case len(units) == 0:
		return run, d, false, fmt.Errorf("%s produced no test report (exit %v): %s", r.Runner, err, firstN(strings.TrimSpace(tail(both, 600)), 300))
	case err != nil && !failing:
		return run, d, false, fmt.Errorf("%s failed without a failing test: %v: %s", r.Runner, err, firstN(strings.TrimSpace(tail(both, 600)), 300))
	}
	return run, d, false, nil
}

// scBaseline is jdBaseline for sbt and Mill builds: two whole-suite runs at R; a test failing in both is pre-broken, a test whose
// result differs or that is missing from one run is flaky, as is a unit reported in only one run. Failing and Flaky hold test IDs
// (and flaky unit IDs); Known the units.
func (r T2Repo) scBaseline(ctx context.Context, cfg *T2Config, root string, dirs map[string][]string, bp string) (T2Baseline, map[string]bool, error) {
	bl := T2Baseline{Repo: r.Name, R: r.R}
	var runs []JDRun
	for i := 0; i < 2; i++ {
		run, d, to, err := r.scRunSuite(ctx, root, dirs, 30*time.Minute, nil)
		if err != nil {
			return bl, nil, err
		}
		if to || run.NoCompile || len(run.Units) == 0 {
			return bl, nil, fmt.Errorf("%s: baseline run %d failed (timeout=%v, nocompile=%v): %s", r.Name, i+1, to, run.NoCompile, run.Detail)
		}
		cfg.logf("%s: baseline %d/2 %d units, %d tests, %s", r.Name, i+1, len(run.Units), len(run.Tests), d.Round(time.Second))
		runs = append(runs, run)
		bl.RunMs = append(bl.RunMs, d.Milliseconds())
	}
	bl.Failing, bl.Flaky = scBaselineSets(runs[0], runs[1])
	all := map[string]bool{}
	for _, run := range runs {
		for u := range run.Units {
			all[u] = true
		}
	}
	tests := map[string]bool{}
	for _, run := range runs {
		for t := range run.Tests {
			tests[t] = true
		}
	}
	for u := range all {
		bl.Known = append(bl.Known, u)
	}
	sort.Strings(bl.Known)
	bl.Files, bl.Tests = len(all), len(tests)
	b, _ := json.MarshalIndent(bl, "", " ")
	os.WriteFile(bp, b, 0o644)
	return bl, all, nil
}

// scBaselineSets compares two baseline runs: failing = tests failed in both; flaky = tests whose verdict differs or that only one
// run reported, plus units only one run reported.
func scBaselineSets(a, b JDRun) (failing, flaky []string) {
	ids := map[string]bool{}
	for t := range a.Tests {
		ids[t] = true
	}
	for t := range b.Tests {
		ids[t] = true
	}
	for t := range ids {
		x, y := a.Tests[t], b.Tests[t]
		switch {
		case x == "failed" && y == "failed":
			failing = append(failing, t)
		case x != y:
			flaky = append(flaky, t)
		}
	}
	for u := range a.Units {
		if b.Units[u] == "" {
			flaky = append(flaky, u)
		}
	}
	for u := range b.Units {
		if a.Units[u] == "" {
			flaky = append(flaky, u)
		}
	}
	sort.Strings(failing)
	sort.Strings(flaky)
	return failing, flaky
}

// jdRed returns the red units of a run and the units red only through excluded (pre-broken or flaky) tests or units. Maven, Gradle
// and .NET runs have unit verdicts only; sbt and Mill runs are judged per test.
func (r T2Repo) jdRed(run JDRun, excl map[string]bool) (red, redExcluded []string) {
	if !r.scalaBuild() {
		for u, st := range run.Units {
			if st != "failed" {
				continue
			}
			if excl[u] {
				redExcluded = append(redExcluded, u)
			} else {
				red = append(red, u)
			}
		}
		sort.Strings(red)
		sort.Strings(redExcluded)
		return red, redExcluded
	}
	isRed, isExcl := map[string]bool{}, map[string]bool{}
	for id, st := range run.Tests {
		if st != "failed" {
			continue
		}
		u, _, _ := strings.Cut(id, "#")
		if excl[u] || excl[id] {
			isExcl[u] = true
		} else {
			isRed[u] = true
		}
	}
	for u := range isRed {
		red = append(red, u)
	}
	for u := range isExcl {
		if !isRed[u] {
			redExcluded = append(redExcluded, u)
		}
	}
	sort.Strings(red)
	sort.Strings(redExcluded)
	return red, redExcluded
}

// scUniq drops repeated strings, keeping the first occurrence of each.
func scUniq(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// sbtReportPath splits the path of an sbt test report: base is the directory holding target/ ("." at the root) and project the
// project ID of sbt 2's shared layout (target/out/<platform>/<scala version>/<project>/test-reports/), "" for sbt 1's per-project
// layout (<project base>/target/test-reports/). ok is false for any other path.
func sbtReportPath(rel string) (base, project string, ok bool) {
	s := "/" + rel
	i := strings.Index(s, "/test-reports/")
	if i < 0 {
		return "", "", false
	}
	pre := s[:i]
	j := strings.LastIndex(pre, "/target")
	if j < 0 {
		return "", "", false
	}
	base, after := strings.TrimPrefix(pre[:j], "/"), pre[j+len("/target"):]
	if base == "" {
		base = "."
	}
	switch {
	case after == "":
		return base, "", true
	case strings.HasPrefix(after, "/out/"):
		return base, path.Base(after), true
	}
	return "", "", false
}

// sbtReportUnits maps an sbt test report to its units: by project ID for sbt 2's layout (the unit sbt:<base>:<project>, matched
// ignoring case), else by project directory; an unmatched report is attributed to "unmapped:<where>".
func sbtReportUnits(dirs map[string][]string, rel string) []string {
	base, project, ok := sbtReportPath(rel)
	if !ok {
		return nil
	}
	if project != "" {
		want := strings.ToLower(jvm.UnitID(jvm.RunnerSbt, base, ":"+project))
		for _, ids := range dirs {
			for _, id := range ids {
				if strings.ToLower(id) == want {
					return []string{id}
				}
			}
		}
		return []string{"unmapped:" + base + ":" + project}
	}
	if ids := dirs[base]; len(ids) > 0 {
		return ids
	}
	return []string{"unmapped:" + base}
}

// sbt 2 names its report directory after the project's name/moduleName setting (scalachess: project `testKit`, name
// "scalachess-test-kit"), which the build may compute, so a report the project ID does not match is attributed by its test classes
// instead: sbtTestClassDirs indexes the classes, objects and traits declared in the test sources (any file below a `src/test/`
// directory) of every indexed project directory, each file belonging to the deepest project directory containing it.
var scTestDeclRE = regexp.MustCompile(`(?m)^\s*(?:(?:final|sealed|abstract|private|protected|case|public)\s+)*(?:class|object|trait|interface|enum)\s+([A-Za-z_][A-Za-z0-9_]*)`)
var scPackageRE = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z0-9_.]+)`)

func sbtTestClassDirs(root string, dirs map[string][]string) map[string][]string {
	var projDirs []string
	for d := range dirs {
		projDirs = append(projDirs, d)
	}
	// Deepest first, so a file is owned by the innermost project directory.
	sort.Slice(projDirs, func(i, j int) bool { return len(projDirs[i]) > len(projDirs[j]) })
	owner := func(rel string) string {
		for _, d := range projDirs {
			if d == "." || rel == d || strings.HasPrefix(rel, d+"/") {
				return d
			}
		}
		return ""
	}
	out := map[string][]string{}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "target", "out", "node_modules", ".bsp", ".metals", ".bloop", ".idea":
				return filepath.SkipDir
			}
			return nil
		}
		ext := path.Ext(d.Name())
		if ext != ".scala" && ext != ".java" {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if !strings.Contains("/"+rel, "/src/test/") {
			return nil
		}
		dir := owner(rel)
		if dir == "" {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		pkg := ""
		for _, m := range scPackageRE.FindAllSubmatch(src, -1) { // Scala chained package clauses: a.b + c.d -> a.b.c.d
			if string(m[1]) == "object" { // `package object x`
				continue
			}
			if pkg != "" {
				pkg += "."
			}
			pkg += string(m[1])
		}
		for _, m := range scTestDeclRE.FindAllSubmatch(src, -1) {
			name := string(m[1])
			if pkg != "" {
				name = pkg + "." + name
			}
			if !slices.Contains(out[name], dir) {
				out[name] = append(out[name], dir)
			}
		}
		return nil
	})
	return out
}

// sbtUnitsByClass returns the units of the project directories declaring the given test classes (a Scala object's class name ends
// with `$`; nested classes are matched by their outermost class).
func sbtUnitsByClass(dirs map[string][]string, classes map[string][]string, names []string) []string {
	var ids []string
	for _, n := range names {
		n = strings.TrimSuffix(n, "$")
		if i := strings.IndexByte(n, '$'); i >= 0 {
			n = n[:i]
		}
		for _, d := range classes[n] {
			ids = append(ids, dirs[d]...)
		}
	}
	return scUniq(ids)
}

// removeSbtReports deletes the test-reports directories below the sbt target directories (both layouts).
func removeSbtReports(root string) {
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		switch d.Name() {
		case ".git", "node_modules", ".bsp", ".metals", ".bloop", ".idea":
			return filepath.SkipDir
		case "test-reports":
			if rel, err := filepath.Rel(root, p); err == nil && strings.Contains("/"+filepath.ToSlash(rel), "/target/") {
				os.RemoveAll(p)
				return filepath.SkipDir
			}
		}
		return nil
	})
}
