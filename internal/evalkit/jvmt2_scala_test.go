package evalkit

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestScalaScan(t *testing.T) {
	src := `package a.b
import scala.util.Try

/* outer /* nested == */ still comment x == y */
object Calc {
  // if (x == 1) comment
  def f(x: Int, xs: List[Int]): Boolean = {
    val s = s"x == ${xs.map(i => i + 1).mkString("==")} && y"
    val raw = """a == b || "c" """
    val c = '='
    val sym = 'sym
    val eqq = x === 3
    val cmp = x <=> 4
    for (y <- xs) yield y
    def g[A <: AnyRef](a: A) = a
    val ` + ` = 1
    if (x == 3 && xs != Nil) return true
    val y = x + 1
    val z = x - 1
    x > 4 || x < 2
  }
}
`
	ops := map[string]int{}
	for _, c := range scalaScan([]byte(src)) {
		ops[c.Op]++
		if got := src[c.Start:c.End]; strings.ContainsAny(got, "\"'`") {
			t.Errorf("candidate inside a literal: %q", got)
		}
	}
	want := map[string]int{"eq-ne": 1, "and-or": 1, "ne-eq": 1, "true-false": 1, "add-sub": 1, "sub-add": 1, "gt-le": 1, "or-and": 1, "lt-ge": 1}
	if !reflect.DeepEqual(ops, want) {
		t.Errorf("candidates = %v, want %v", ops, want)
	}
}

func TestScalaScanSkipsMacroFiles(t *testing.T) {
	src := "package m\nimport scala.quoted.*\nobject M { def f(x: Int) = x == 1 }\n"
	if c := scalaScan([]byte(src)); len(c) != 0 {
		t.Errorf("macro file got candidates: %v", c)
	}
}

func TestScalaCandidateFile(t *testing.T) {
	for f, want := range map[string]bool{
		"core/src/main/scala/chess/Board.scala":           true,
		"core/src/test/scala/chess/BoardTest.scala":       false,
		"src/main/scala/a/Foo.scala":                      true,
		"os/src/os/Path.scala":                            true, // Mill layout
		"os/test/src/os/PathTests.scala":                  false,
		"project/Build.scala":                             false,
		"mill-build/src/Deps.scala":                       false,
		"core/src/it/scala/a/Foo.scala":                   false,
		"bench/src/main/scala/a/Perft.scala":              false,
		"core/src/main/scala/a/CoreSpec.scala":            false,
		"core/src/main/java/a/Foo.java":                   false,
		"util-core/src/main/scala/com/twitter/Time.scala": true,
	} {
		if got := scalaCandidateFile(f); got != want {
			t.Errorf("%s: got %v want %v", f, got, want)
		}
	}
}

func TestGenCFamilyMutantsUsesScalaScanner(t *testing.T) {
	// Lines starting with object/class/trait are declarations and are skipped; the body line is code.
	files := []RustMutantSource{{Path: "core/src/main/scala/A.scala", Blob: "b1", Data: []byte("object A {\n  def f(x: Int) = x === 1\n}\n")}}
	if m := GenCFamilyMutants(files, false, "s", "r", 5); len(m) != 0 {
		t.Errorf("=== must not be mutated, got %v", m)
	}
	files[0].Data = []byte("object A {\n  def f(x: Int) = x == 1\n}\n")
	if m := GenCFamilyMutants(files, false, "s", "r", 5); len(m) != 1 || m[0].Repl != "!=" {
		t.Errorf("mutants = %+v", m)
	}
}

const sbtReport = `<?xml version='1.0' encoding='UTF-8'?>
<testsuite hostname="h" name="chess.BoardTest" tests="4" errors="0" failures="1" skipped="1" time="0.1" timestamp="t">
  <properties/>
  <testcase classname="chess.BoardTest" name="moves" time="0.01"/>
  <testcase classname="chess.BoardTest" name="castles" time="0.01"><failure message="boom" type="AssertionError">x</failure></testcase>
  <testcase classname="chess.BoardTest" name="ignored" time="0"><skipped/></testcase>
  <testcase classname="chess.BoardTest" name="moves" time="0.01"/>
</testsuite>`

const millReport = `<?xml version='1.0' encoding='UTF-8'?>
<testsuites tests="2" failures="0" errors="1" skipped="0" time="0.1">
  <testsuite name="os.PathTests" tests="1" failures="0" errors="0" skipped="0" time="0.1">
    <testcase classname="os.PathTests" name="join" time="0.01"/>
  </testsuite>
  <testsuite name="os.SpawnTests" tests="0" failures="0" errors="1" skipped="0" time="0.1"></testsuite>
</testsuites>`

func TestParseJUnitXML(t *testing.T) {
	got, err := parseJUnitXML([]byte(sbtReport))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"chess.BoardTest.moves": "passed", "chess.BoardTest.castles": "failed"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sbt report = %v", got)
	}
	got, err = parseJUnitXML([]byte(millReport))
	if err != nil {
		t.Fatal(err)
	}
	want = map[string]string{"os.PathTests.join": "passed", "os.SpawnTests.os.SpawnTests": "failed"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mill report = %v", got)
	}
	if _, err := parseJUnitXML([]byte("<project/>")); err == nil {
		t.Error("a non-report XML must be rejected")
	}
}

func writeFile(t *testing.T, root, rel, data string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSbtReports(t *testing.T) {
	root := t.TempDir()
	dirs := map[string][]string{"core": {"sbt::scalachess"}, "testKit": {"sbt::testKit"}}
	writeFile(t, root, "core/target/test-reports/TEST-chess.BoardTest.xml", sbtReport)                       // sbt 1 layout
	writeFile(t, root, "target/out/jvm/scala-3.10.1/testkit/test-reports/TEST-chess.KitTest.xml", sbtReport) // sbt 2 layout
	writeFile(t, root, "target/out/jvm/scala-3.10.1/bench/test-reports/TEST-chess.BenchTest.xml", sbtReport) // no unit
	writeFile(t, root, "other/target/test-reports/TEST-x.Y.xml", sbtReport)                                  // no unit
	writeFile(t, root, "core/target/test-reports/notes.xml", "<project/>")                                   // not a report
	writeFile(t, root, "core/src/test/resources/target/test-reports/TEST-fixture.xml", "<garbage")           // unparsable
	r := T2Repo{Eco: "jvm", Runner: "sbt"}
	tests, units := r.scReports(root, dirs)
	wantUnits := map[string]string{"sbt::scalachess": "failed", "sbt::testKit": "failed", "unmapped:.:bench": "failed", "unmapped:other": "failed"}
	if !reflect.DeepEqual(units, wantUnits) {
		t.Errorf("units = %v", units)
	}
	if tests["sbt::scalachess#chess.BoardTest.moves"] != "passed" || tests["sbt::testKit#chess.BoardTest.castles"] != "failed" {
		t.Errorf("tests = %v", tests)
	}
	removeSbtReports(root)
	if _, units := r.scReports(root, dirs); len(units) != 0 {
		t.Errorf("reports left after removeSbtReports: %v", units)
	}
}

func TestMillReports(t *testing.T) {
	root := t.TempDir()
	dirs := map[string][]string{"mill::core": {"test"}, "mill::app:api": {"test", "it"}}
	writeFile(t, root, "out/core/test/testForked.dest/test-report.xml", millReport)
	writeFile(t, root, "out/app/api/it/testForked.dest/test-report.xml", sbtReport)
	writeFile(t, root, "out/os/jvm/3.3.8/test/testForked.dest/test-report.xml", millReport) // cross module: no unit
	r := T2Repo{Eco: "jvm", Runner: "mill"}
	_, units := r.scReports(root, dirs)
	want := map[string]string{"mill::core": "failed", "mill::app:api": "failed", "unmapped:mill:.:os/jvm/3.3.8/test": "failed"}
	if !reflect.DeepEqual(units, want) {
		t.Errorf("units = %v", units)
	}
	dirs["mill::"] = []string{"test"} // a whole-build unit takes what no module unit owns
	if _, units := r.scReports(root, dirs); units["mill::"] != "failed" || units["mill::core"] != "failed" {
		t.Errorf("with a whole unit: %v", units)
	}
	removeMillReports(root, dirs)
	if _, units := r.scReports(root, dirs); len(units) != 0 {
		t.Errorf("reports left after removeMillReports: %v", units)
	}
}

func TestScBaselineAndRed(t *testing.T) {
	a := JDRun{Units: map[string]string{"u1": "failed", "u2": "passed", "u3": "passed"},
		Tests: map[string]string{"u1#A.broken": "failed", "u1#A.ok": "passed", "u2#B.flip": "passed", "u3#C.ok": "passed"}}
	b := JDRun{Units: map[string]string{"u1": "failed", "u2": "failed"},
		Tests: map[string]string{"u1#A.broken": "failed", "u1#A.ok": "passed", "u2#B.flip": "failed"}}
	failing, flaky := scBaselineSets(a, b)
	if !reflect.DeepEqual(failing, []string{"u1#A.broken"}) || !reflect.DeepEqual(flaky, []string{"u2#B.flip", "u3", "u3#C.ok"}) {
		t.Fatalf("failing=%v flaky=%v", failing, flaky)
	}
	excl := T2Baseline{Failing: failing, Flaky: flaky}.excluded()
	r := T2Repo{Eco: "jvm", Runner: "sbt"}
	// A mutant run: u1 fails only through its pre-broken test plus a new one; u2 only through its flaky test; u3 is excluded.
	run := JDRun{Tests: map[string]string{"u1#A.broken": "failed", "u1#A.ok": "failed", "u2#B.flip": "failed", "u3#C.new": "failed", "u4#D.x": "passed"}}
	red, redExcl := r.jdRed(run, excl)
	if !reflect.DeepEqual(red, []string{"u1"}) || !reflect.DeepEqual(redExcl, []string{"u2", "u3"}) {
		t.Errorf("red=%v excluded=%v", red, redExcl)
	}
	// Maven/Gradle keep unit verdicts.
	m := T2Repo{Eco: "jvm", Runner: "maven"}
	red, redExcl = m.jdRed(JDRun{Units: map[string]string{"maven:a": "failed", "maven:b": "failed", "maven:c": "passed"}}, map[string]bool{"maven:b": true})
	if !reflect.DeepEqual(red, []string{"maven:a"}) || !reflect.DeepEqual(redExcl, []string{"maven:b"}) {
		t.Errorf("maven red=%v excluded=%v", red, redExcl)
	}
}

func TestScCommand(t *testing.T) {
	root := t.TempDir()
	sbt := T2Repo{Eco: "jvm", Runner: "sbt", Args: []string{"-Dfoo=1"}}
	t.Setenv("BGRAPH_EVAL_SBT", "")
	if exe, args := sbt.scCommand(root, nil, nil); exe != "sbt" || !reflect.DeepEqual(args, []string{"-batch", "-Dfoo=1", "test"}) {
		t.Errorf("sbt whole: %s %v", exe, args)
	}
	if _, args := sbt.scCommand(root, nil, []string{"sbt::core", "sbt::testKit", "sbt::core"}); !reflect.DeepEqual(args, []string{"-batch", "-Dfoo=1", "core/test", "testKit/test"}) {
		t.Errorf("sbt only: %v", args)
	}
	if _, args := sbt.scCommand(root, nil, []string{"sbt::core", "unmapped:other"}); !reflect.DeepEqual(args, []string{"-batch", "-Dfoo=1", "test"}) {
		t.Errorf("sbt only with an unmapped unit must run the whole suite: %v", args)
	}
	sbt2 := t.TempDir()
	os.MkdirAll(filepath.Join(sbt2, "project"), 0o755)
	os.WriteFile(filepath.Join(sbt2, "project", "build.properties"), []byte("# x\nsbt.version = 2.1.2\n"), 0o644)
	if _, args := sbt.scCommand(sbt2, nil, nil); !reflect.DeepEqual(args, []string{"-batch", "-Dfoo=1", "testFull"}) {
		t.Errorf("sbt 2 whole (test is incremental there): %v", args)
	}
	if _, args := sbt.scCommand(sbt2, nil, []string{"sbt::testKit"}); !reflect.DeepEqual(args, []string{"-batch", "-Dfoo=1", "testKit/testFull"}) {
		t.Errorf("sbt 2 only: %v", args)
	}

	t.Setenv("BGRAPH_EVAL_MILL", "")
	mill := T2Repo{Eco: "jvm", Runner: "mill", Args: []string{"-i", "-k"}}
	if exe, args := mill.scCommand(root, nil, nil); exe != "mill" || !reflect.DeepEqual(args, []string{"-i", "-k", "__.test"}) {
		t.Errorf("mill whole: %s %v", exe, args)
	}
	writeFile(t, root, "mill", "#!/bin/sh\n")
	dirs := map[string][]string{"mill::app:api": {"test", "it"}, "mill::core": {"test"}, "mill::": {"test"}}
	exe, args := mill.scCommand(root, dirs, []string{"mill::app:api", "mill::core"})
	if exe != filepath.Join(root, "mill") || !reflect.DeepEqual(args, []string{"-i", "-k", "app.api.test", "+", "app.api.it", "+", "core.test"}) {
		t.Errorf("mill only: %s %v", exe, args)
	}
	mill.Targets = []string{"os.jvm[3.3.8].test", "os.watch.jvm[3.3.8].test"}
	if _, args := mill.scCommand(root, dirs, []string{"mill::"}); !reflect.DeepEqual(args, []string{"-i", "-k", "os.jvm[3.3.8].test", "+", "os.watch.jvm[3.3.8].test"}) {
		t.Errorf("mill whole unit: %v", args)
	}
}

func TestSbtReportPath(t *testing.T) {
	for rel, want := range map[string][3]string{
		"core/target/test-reports/TEST-a.xml":                         {"core", "", "true"},
		"target/test-reports/TEST-a.xml":                              {".", "", "true"},
		"target/out/jvm/scala-3.10.1/testKit/test-reports/TEST-a.xml": {".", "testKit", "true"},
		"core/test-reports/TEST-a.xml":                                {"", "", "false"},
		"core/target/scala-2.13/test-reports/TEST-a.xml":              {"", "", "false"},
	} {
		b, p, ok := sbtReportPath(rel)
		if got := [3]string{b, p, map[bool]string{true: "true", false: "false"}[ok]}; got != want {
			t.Errorf("%s: got %v want %v", rel, got, want)
		}
	}
}

func TestScCommandSbtTargets(t *testing.T) {
	t.Setenv("BGRAPH_EVAL_SBT", "")
	r := T2Repo{Eco: "jvm", Runner: "sbt", Targets: []string{"util-core", "util-app"}}
	if _, args := r.scCommand(t.TempDir(), nil, nil); !reflect.DeepEqual(args, []string{"-batch", "util-core/test", "util-app/test"}) {
		t.Errorf("sbt targets: %v", args)
	}
	if _, args := r.scCommand(t.TempDir(), nil, []string{"sbt::"}); !reflect.DeepEqual(args, []string{"-batch", "util-core/test", "util-app/test"}) {
		t.Errorf("sbt whole unit with targets: %v", args)
	}
}

// The Scala T2 manifest must load and describe pinned sbt or Mill repos the JVM oracle dispatches.
func TestScalaT2Manifest(t *testing.T) {
	m, err := LoadT2Manifest(filepath.Join("..", "..", "evalkit", "manifest", "t2-scala.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Repos) == 0 {
		t.Fatal("no repos")
	}
	dirs := map[string]bool{}
	for _, r := range m.Repos {
		if !r.scalaBuild() || len(r.R) != 40 || r.Seed == "" || r.Mutants <= 0 || r.Tries < r.Mutants || r.Jdk == "" || dirs[r.Dir] {
			t.Errorf("bad repo entry: %+v", r)
		}
		dirs[r.Dir] = true
	}
}

// sbt 2 names the report directory after the project's name setting, not its ID (scalachess: project testKit in test-kit/ with
// name "scalachess-test-kit"): such a report is attributed by the project directory declaring its test classes.
func TestSbtReportsByTestClassSource(t *testing.T) {
	root := t.TempDir()
	dirs := map[string][]string{".": {"sbt::root"}, "core": {"sbt::scalachess"}, "test-kit": {"sbt::testKit"}}
	writeFile(t, root, "test-kit/src/test/scala/chess/ClockTest.scala", "package chess\n\nimport munit.FunSuite\n\nclass ClockTest extends FunSuite:\n  test(\"x\")(())\n")
	writeFile(t, root, "test-kit/src/test/scala/format/PgnTest.scala", "package chess\npackage format\n\nfinal class PgnTest extends munit.FunSuite\nobject PgnFixtures\n")
	writeFile(t, root, "core/src/main/scala/Clock.scala", "package chess\nclass Clock\n")
	clock := `<testsuite name="chess.ClockTest" tests="2" failures="1" errors="0">
<testcase classname="chess.ClockTest" name="ticks"><failure message="x"/></testcase>
<testcase classname="chess.ClockTest" name="starts"/>
</testsuite>`
	pgn := `<testsuite name="chess.format.PgnTest" tests="1" failures="0" errors="0"><testcase classname="chess.format.PgnTest" name="parses"/></testsuite>`
	orphan := `<testsuite name="chess.Elsewhere" tests="1" failures="0" errors="0"><testcase classname="chess.Elsewhere" name="x"/></testsuite>`
	writeFile(t, root, "target/out/jvm/scala-3.8.1/scalachess-test-kit/test-reports/TEST-chess.ClockTest.xml", clock)
	writeFile(t, root, "target/out/jvm/scala-3.8.1/scalachess-test-kit/test-reports/TEST-chess.format.PgnTest.xml", pgn)
	writeFile(t, root, "target/out/jvm/scala-3.8.1/other-name/test-reports/TEST-chess.Elsewhere.xml", orphan)
	r := T2Repo{Eco: "jvm", Runner: "sbt"}
	tests, units := r.scReports(root, dirs)
	want := map[string]string{"sbt::testKit": "failed", "unmapped:.:other-name": "passed"}
	if !reflect.DeepEqual(units, want) {
		t.Errorf("units = %v, want %v", units, want)
	}
	if tests["sbt::testKit#chess.ClockTest.ticks"] != "failed" || tests["sbt::testKit#chess.format.PgnTest.parses"] != "passed" {
		t.Errorf("tests = %v", tests)
	}
}

func TestSbtUnitsByClassObjectsAndNested(t *testing.T) {
	dirs := map[string][]string{"a": {"sbt::a"}, "b": {"sbt::b"}}
	classes := map[string][]string{"x.Spec": {"a"}, "x.Other": {"b"}}
	if got := sbtUnitsByClass(dirs, classes, []string{"x.Spec$", "x.Spec$Inner", "x.Missing"}); !reflect.DeepEqual(got, []string{"sbt::a"}) {
		t.Errorf("got %v", got)
	}
}
