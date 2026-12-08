package audit

import (
	"strings"
	"testing"
)

func parseFile(t *testing.T, name, format string) Result {
	t.Helper()
	r, err := Parse("testdata/"+name, format)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestVitestJUnit(t *testing.T) {
	r := parseFile(t, "vitest-junit.xml", "auto")
	if r.Format != FormatJUnit || r.Total != 3 || len(r.Failures) != 1 {
		t.Fatalf("got %+v", r)
	}
	f := r.Failures[0]
	if f.Test != "src/a.test.ts > subtracts" || f.Message != "expected 1 to be 2" || f.Candidates[0] != "src/a.test.ts" {
		t.Errorf("failure: %+v", f)
	}
}

func TestJestJUnitWithoutFile(t *testing.T) {
	r := parseFile(t, "jest-junit-nofile.xml", "")
	if len(r.Failures) != 1 {
		t.Fatalf("got %+v", r)
	}
	f := r.Failures[0]
	if f.Message != "Error: expect(received).toBe(expected)" {
		t.Errorf("message: %q", f.Message)
	}
	// No file attribute: only the classname / suite name remain, which are describe names.
	if len(f.Candidates) != 2 || f.Candidates[0] != "math subtracts" || f.Candidates[1] != "math" {
		t.Errorf("candidates: %v", f.Candidates)
	}
}

func TestJestJUnitWithFileAndError(t *testing.T) {
	r := parseFile(t, "jest-junit-file.xml", "junit")
	if len(r.Failures) != 1 || r.Failures[0].Candidates[0] != "src/a.test.ts" || r.Failures[0].Message != "boom" {
		t.Fatalf("got %+v", r)
	}
}

func TestJestJSON(t *testing.T) {
	r := parseFile(t, "jest.json", "auto")
	if r.Format != FormatJestJSON || len(r.Failures) != 2 {
		t.Fatalf("got %+v", r)
	}
	if r.Failures[0].Test != "math subtracts" || r.Failures[0].Message != "Error: expected 1 to be 2" {
		t.Errorf("f0: %+v", r.Failures[0])
	}
	if r.Failures[1].Test != "(test suite failed to run)" || r.Failures[1].Candidates[0] != `D:\Projects\app\src\broken.test.ts` {
		t.Errorf("f1: %+v", r.Failures[1])
	}
}

// Real Jest output: test.each with array rows leaves a non-string "title" (found auditing dayjs).
func TestJestJSONEachTitle(t *testing.T) {
	r := parseFile(t, "jest-each-title.json", "auto")
	if r.Format != FormatJestJSON || r.Total != 4 || len(r.Failures) != 2 {
		t.Fatalf("got %+v", r)
	}
	if r.Failures[0].Test != "IsLeapYear" || r.Failures[0].Candidates[0] != `D:\repo\test\plugin\isLeapYear.test.js` {
		t.Errorf("f0: %+v", r.Failures[0])
	}
	if r.Failures[1].Test != "parse array local 2010,1,14,15,25,50,125" || r.Failures[1].Message != "Error: boom" {
		t.Errorf("f1: %+v", r.Failures[1])
	}
}

// Real Vitest JSON from a multi-project repo (zod): the same file is listed once per project, and a suite can fail
// to run while its tests are all skipped.
func TestVitestJSONMultiProject(t *testing.T) {
	r := parseFile(t, "vitest-multiproject.json", "auto")
	if r.Format != FormatJestJSON || len(r.Failures) != 3 {
		t.Fatalf("got %+v", r)
	}
	if r.Failures[0].Test != "(test suite failed to run)" || r.Failures[0].Candidates[0] != "/repo/packages/treeshake/bundle-size.test.ts" {
		t.Errorf("f0: %+v", r.Failures[0])
	}
	for _, f := range r.Failures[1:] {
		if f.Candidates[0] != "/repo/packages/zod/src/v4/core/tests/polyfill-collision.test.ts" {
			t.Errorf("candidate: %+v", f)
		}
	}
}

func TestPlaywrightJSON(t *testing.T) {
	r := parseFile(t, "playwright.json", "auto")
	if r.Format != FormatPlaywright || r.Total != 4 || len(r.Failures) != 2 {
		t.Fatalf("got %+v", r)
	}
	f := r.Failures[0]
	if f.Test != "login > rejects bad password" || f.Candidates[0] != "/work/app/e2e/login.spec.ts" || f.Candidates[1] != "login.spec.ts" {
		t.Errorf("f0: %+v", f)
	}
	if r.Failures[1].Message != "Timeout 30000ms exceeded" {
		t.Errorf("f1: %+v", r.Failures[1])
	}
}

func TestDetectErrors(t *testing.T) {
	for _, in := range []string{"", "plain text", `{"a":1}`, `{bad`} {
		if _, err := ParseBytes([]byte(in), "auto"); err == nil {
			t.Errorf("%q: expected error", in)
		}
	}
	if _, err := ParseBytes([]byte("<a/>"), "tap"); err == nil {
		t.Error("unknown format must fail")
	}
	if _, err := ParseBytes([]byte("<testsuites><testsuite>"), "junit"); err == nil {
		t.Error("truncated xml must fail")
	}
}

func TestMapper(t *testing.T) {
	m := &Mapper{
		Root:       `D:\Projects\app`,
		ResultsDir: `D:\Projects\app\reports`,
		Known:      []string{"src/a.test.ts", "src/b.test.ts", "pkg/web/src/a.test.ts", "pkg/web/c.test.ts", "e2e/login.spec.ts"},
		Projects:   []string{".", "pkg/web"},
	}
	cases := []struct {
		name  string
		cands []string
		want  string
		out   Outcome
	}{
		{"repo-relative", []string{"src/a.test.ts"}, "src/a.test.ts", Mapped},
		{"dot slash and backslash", []string{`.\src\b.test.ts`}, "src/b.test.ts", Mapped},
		{"absolute windows, other case", []string{`d:\projects\APP\src\b.test.ts`}, "src/b.test.ts", Mapped},
		{"absolute with forward slashes", []string{`D:/Projects/app/e2e/login.spec.ts`}, "e2e/login.spec.ts", Mapped},
		{"relative to project", []string{"c.test.ts"}, "pkg/web/c.test.ts", Mapped},
		{"unique suffix", []string{"login.spec.ts"}, "e2e/login.spec.ts", Mapped},
		{"ambiguous suffix", []string{"a.test.ts"}, "", Ambiguous},
		{"describe name", []string{"math subtracts", "math"}, "", NotFound},
		{"outside repo", []string{`E:\other\src\a.test.ts`}, "", NotFound},
		{"first usable candidate wins", []string{"nothing.ts", "src/b.test.ts"}, "src/b.test.ts", Mapped},
	}
	for _, c := range cases {
		got, out := m.Map(c.cands)
		if got != c.want || out != c.out {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.name, got, out, c.want, c.out)
		}
	}
	// A results file next to its tests resolves bare names.
	m2 := &Mapper{Root: "/r", ResultsDir: "/r/src", Known: []string{"src/a.test.ts", "lib/a.test.ts"}}
	if got, out := m2.Map([]string{"a.test.ts"}); got != "src/a.test.ts" || out != Mapped {
		t.Errorf("results-dir relative: got (%q, %v)", got, out)
	}
}

// Real `go test -json` output (Go 1.25): a build failure, a failed test, a failed subtest under a failed parent, a
// passing and a skipped test.
func TestGoJSON(t *testing.T) {
	r := parseFile(t, "go-test.jsonl", "auto")
	if r.Format != FormatGoJSON || r.Total != 7 || len(r.Failures) != 3 {
		t.Fatalf("got %+v", r)
	}
	want := []Failure{
		{Test: "(package failed)", Package: "example.com/fx/broken"},
		{Test: "TestFail", Message: "fail_test.go:6: expected 1, got 2", Package: "example.com/fx/fail"},
		{Test: "TestParent/bad", Message: "fail_test.go:9: sub broke", Package: "example.com/fx/fail"},
	}
	for i, w := range want {
		f := r.Failures[i]
		if f.Test != w.Test || f.Message != w.Message || f.Package != w.Package || len(f.Candidates) != 0 {
			t.Errorf("f%d: got %+v, want %+v", i, f, w)
		}
	}
}

func TestGoJSONEdgeCases(t *testing.T) {
	// Non-JSON lines (stderr merged into stdout) are skipped; a package fail without a failed test is reported once.
	in := "# example.com/x\nx.go:1: syntax error\n" +
		`{"Action":"start","Package":"example.com/x"}` + "\n" +
		`{"Action":"fail","Package":"example.com/x"}` + "\n"
	r, err := ParseBytes([]byte(in), FormatGoJSON)
	if err != nil || len(r.Failures) != 1 || r.Failures[0].Package != "example.com/x" {
		t.Fatalf("got %+v, %v", r, err)
	}
	// Auto-detection needs the first line to be an event.
	if _, err := ParseBytes([]byte(in), "auto"); err == nil {
		t.Error("auto on leading non-JSON must fail")
	}
	if f, err := Detect([]byte(`{"Action":"start","Package":"p"}` + "\n")); err != nil || f != FormatGoJSON {
		t.Errorf("detect: %q, %v", f, err)
	}
	// A single-line Jest report is not go-json.
	if f, _ := Detect([]byte(`{"testResults":[]}`)); f != FormatJestJSON {
		t.Errorf("jest detected as %q", f)
	}
	if _, err := ParseBytes([]byte("no events\n"), FormatGoJSON); err == nil {
		t.Error("no event must fail")
	}
	// All passing: no failure.
	r, err = ParseBytes([]byte(`{"Action":"pass","Package":"p","Test":"TestA"}`+"\n"+`{"Action":"pass","Package":"p"}`), FormatGoJSON)
	if err != nil || r.Total != 1 || len(r.Failures) != 0 {
		t.Errorf("passing: %+v, %v", r, err)
	}
}

func TestTRX(t *testing.T) {
	r := parseFile(t, "vstest.trx", "auto")
	if r.Format != FormatTRX || r.Total != 6 || len(r.Failures) != 3 {
		t.Fatalf("got format=%s total=%d failures=%+v", r.Format, r.Total, r.Failures)
	}
	f0 := r.Failures[0]
	if f0.Classname != "App.Auth.Tests.TokenTests+Nested" || f0.Case != "RejectsExpiredToken" ||
		f0.Test != "App.Auth.Tests.TokenTests+Nested.RejectsExpiredToken" || f0.Message != "Assert.False() Failure" ||
		f0.Storage != `C:\repo\tests\App.Auth.Tests\bin\Debug\net8.0\App.Auth.Tests.dll` {
		t.Errorf("f0: %+v", f0)
	}
	f1 := r.Failures[1]
	if f1.Classname != "App.Auth.Tests.SerializerTests`1" || f1.Case != "HandlesGeneric (row 2)" ||
		f1.Message != "Expected 42, got 0" || f1.Storage != `C:\repo\artifacts\bin\App.Auth.Tests\debug\App.Auth.Tests.dll` {
		t.Errorf("f1: %+v", f1)
	}
	f2 := r.Failures[2]
	if f2.Classname != "App.Legacy.Tests.OldSuite" || f2.Case != "LegacyCheck" || f2.Message != "Test exceeded 5000ms" {
		t.Errorf("f2: %+v", f2)
	}

	// Aborted host without a failed UnitTestResult is still reported as a failure, never silently clean.
	aborted := `<?xml version="1.0"?><TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">` +
		`<TestDefinitions><UnitTest id="1" storage="/repo/tests/A.Tests/bin/A.Tests.dll"><TestMethod className="A.Tests.T" name="X"/></UnitTest></TestDefinitions>` +
		`<Results><UnitTestResult testId="1" outcome="Passed"/></Results>` +
		`<ResultSummary outcome="Aborted"><Counters aborted="1"/><RunInfos><RunInfo outcome="Error"><Text>The active test run was aborted. Reason: Test host process crashed</Text></RunInfo></RunInfos></ResultSummary>` +
		`</TestRun>`
	ra, err := ParseBytes([]byte(aborted), "auto")
	if err != nil || ra.Format != FormatTRX || len(ra.Failures) != 1 || ra.Failures[0].Test != "(test run aborted)" ||
		ra.Failures[0].Storage != "/repo/tests/A.Tests/bin/A.Tests.dll" {
		t.Fatalf("aborted: %+v, %v", ra, err)
	}

	// A completed passing run with a benign Warning RunInfo mentioning "crashed" or "aborted" must NOT fabricate a failure.
	benignWarn := `<?xml version="1.0"?><TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">` +
		`<TestDefinitions><UnitTest id="1"><TestMethod className="A.Tests.T" name="X"/></UnitTest></TestDefinitions>` +
		`<Results><UnitTestResult testId="1" outcome="Passed"/></Results>` +
		`<ResultSummary outcome="Completed"><Counters total="1" executed="1" passed="1" error="0" aborted="0"/>` +
		`<RunInfos><RunInfo outcome="Warning"><Text>Collector note: no test host crashed or aborted</Text></RunInfo></RunInfos></ResultSummary>` +
		`</TestRun>`
	rb, err := ParseBytes([]byte(benignWarn), "auto")
	if err != nil || rb.Format != FormatTRX || rb.Total != 1 || len(rb.Failures) != 0 {
		t.Fatalf("benign warning should have 0 failures: %+v, %v", rb, err)
	}

	// Non-test XML (e.g. Cobertura coverage) must be rejected rather than parsed as 0 failures.
	for _, mode := range []string{"auto", "junit", "trx"} {
		if _, err := ParseBytes([]byte(`<?xml version="1.0"?><coverage line-rate="0.5"/>`), mode); err == nil {
			t.Errorf("mode %s accepted <coverage/> XML", mode)
		}
	}
}

func TestJUnitPHPClassAndSuiteFailure(t *testing.T) {
	xml := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="Tests\Feature\UserTest" file="/repo/tests/Feature/UserTest.php">
    <testcase name="testLogin" class="Tests\Feature\UserTest" classname="Tests.Feature.UserTest" file="/repo/tests/Feature/UserTest.php">
      <failure message="401 unauthorized"/>
    </testcase>
  </testsuite>
  <testsuite name="com.example.BrokenBeforeAllTest">
    <error message="static init boom"/>
  </testsuite>
</testsuites>`
	r, err := ParseBytes([]byte(xml), "auto")
	if err != nil || len(r.Failures) != 2 {
		t.Fatalf("got %+v, %v", r, err)
	}
	if r.Failures[0].Classname != `Tests\Feature\UserTest` || r.Failures[0].Case != "testLogin" {
		t.Errorf("php case: %+v", r.Failures[0])
	}
	if r.Failures[1].Classname != "com.example.BrokenBeforeAllTest" || r.Failures[1].Message != "static init boom" {
		t.Errorf("suite error: %+v", r.Failures[1])
	}
}

func TestFlakyAndSkippedExtractionAcrossAllFormats(t *testing.T) {
	// 1. JUnit: flakyFailure, rerunFailure, skipped, and clean pass.
	junitXML := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="suite" file="tests/test_a.py">
  <testcase name="test_pass" classname="tests.test_a" file="tests/test_a.py" time="0.02"/>
  <testcase name="test_flaky" classname="tests.test_a" file="tests/test_a.py" time="0.03">
    <flakyFailure message="intermittent timeout"/>
  </testcase>
  <testcase name="test_rerun" classname="tests.test_a" file="tests/test_a.py" time="0.01">
    <rerunFailure message="retried"/>
  </testcase>
  <testcase name="test_skip" classname="tests.test_a" file="tests/test_a.py" time="0.00">
    <skipped message="needs gpu"/>
  </testcase>
</testsuite>`
	rj, err := ParseBytes([]byte(junitXML), FormatJUnit)
	if err != nil {
		t.Fatalf("junit: %v", err)
	}
	if len(rj.Passed) != 1 || len(rj.Flaky) != 2 || len(rj.Skipped) != 1 || len(rj.Failures) != 0 {
		t.Fatalf("junit got passed=%d flaky=%d skipped=%d failures=%d", len(rj.Passed), len(rj.Flaky), len(rj.Skipped), len(rj.Failures))
	}

	// 2. Jest/Vitest JSON: file with pending assertion is skipped (not in Passed); clean file is in Passed.
	jestJSON := `{"testResults":[
		{"name":"src/a.test.js","status":"passed","assertionResults":[
			{"fullName":"a ok","status":"passed","duration":5},
			{"fullName":"a pending","status":"pending","duration":0}
		]},
		{"name":"src/b.test.js","status":"passed","assertionResults":[
			{"fullName":"b ok","status":"passed","duration":7}
		]}
	]}`
	rjest, err := ParseBytes([]byte(jestJSON), FormatJestJSON)
	if err != nil {
		t.Fatalf("jest: %v", err)
	}
	if len(rjest.Passed) != 1 || rjest.Passed[0].Test != "src/b.test.js" || len(rjest.Skipped) != 1 {
		t.Fatalf("jest got passed=%+v skipped=%+v", rjest.Passed, rjest.Skipped)
	}

	// 3. Playwright JSON: expected, flaky, skipped.
	pwJSON := `{"config":{"rootDir":"/repo/e2e"},"suites":[{"title":"a.spec.ts","file":"a.spec.ts","specs":[
		{"title":"ok","ok":true,"file":"a.spec.ts","tests":[{"status":"expected","results":[{"status":"passed","duration":10}]}]},
		{"title":"flaky","ok":true,"file":"a.spec.ts","tests":[{"status":"flaky","results":[{"status":"failed"},{"status":"passed"}]}]},
		{"title":"skip","ok":true,"file":"a.spec.ts","tests":[{"status":"skipped","results":[{"status":"skipped"}]}]}
	]}]}`
	rpw, err := ParseBytes([]byte(pwJSON), FormatPlaywright)
	if err != nil {
		t.Fatalf("playwright: %v", err)
	}
	if len(rpw.Passed) != 1 || len(rpw.Flaky) != 1 || len(rpw.Skipped) != 1 {
		t.Fatalf("playwright got passed=%d flaky=%d skipped=%d", len(rpw.Passed), len(rpw.Flaky), len(rpw.Skipped))
	}

	// 4. TRX: Passed + NotExecuted.
	trxXML := `<?xml version="1.0"?><TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">
		<TestDefinitions>
			<UnitTest id="1" storage="/repo/tests/A.Tests/bin/A.Tests.dll"><TestMethod className="A.Tests.T" name="Ok"/></UnitTest>
			<UnitTest id="2" storage="/repo/tests/A.Tests/bin/A.Tests.dll"><TestMethod className="A.Tests.T" name="Skip"/></UnitTest>
		</TestDefinitions>
		<Results>
			<UnitTestResult testId="1" testName="Ok" outcome="Passed"/>
			<UnitTestResult testId="2" testName="Skip" outcome="NotExecuted"/>
		</Results>
		<ResultSummary outcome="Completed"><Counters total="2" executed="1" passed="1" notExecuted="1"/></ResultSummary>
	</TestRun>`
	rtrx, err := ParseBytes([]byte(trxXML), FormatTRX)
	if err != nil {
		t.Fatalf("trx: %v", err)
	}
	if len(rtrx.Passed) != 1 || len(rtrx.Skipped) != 1 || rtrx.Skipped[0].Case != "Skip" {
		t.Fatalf("trx got passed=%+v skipped=%+v", rtrx.Passed, rtrx.Skipped)
	}

	// 5. go-json: test-level skip excludes pkg from Passed & records Skipped; [no test files] pkg skip is ignored;
	// clean pkg records both top-level test Case and package pass.
	goJSON := `{"Action":"skip","Package":"example.com/lib"}
{"Action":"pass","Package":"example.com/partial","Test":"TestA","Elapsed":0.01}
{"Action":"skip","Package":"example.com/partial","Test":"TestB","Elapsed":0.00}
{"Action":"pass","Package":"example.com/partial","Elapsed":0.02}
{"Action":"pass","Package":"example.com/clean","Test":"TestClean","Elapsed":0.01}
{"Action":"pass","Package":"example.com/clean","Elapsed":0.02}
`
	rgo, err := ParseBytes([]byte(goJSON), FormatGoJSON)
	if err != nil {
		t.Fatalf("go-json: %v", err)
	}
	if len(rgo.Skipped) != 1 || rgo.Skipped[0].Package != "example.com/partial" || rgo.Skipped[0].Test != "TestB" {
		t.Fatalf("go-json skipped=%+v", rgo.Skipped)
	}
	if len(rgo.Passed) != 2 {
		t.Fatalf("go-json expected 2 passed entries (TestClean + package pass), got %+v", rgo.Passed)
	}
}

func TestTRXAbortAfterFailuresAndCodeBase(t *testing.T) {
	// A test failed, then the host crashed: the crash must still surface (the tests that never ran may have been narrowed
	// out). codeBase keeps the real case while VSTest lowercases storage, so codeBase wins.
	crashed := `<?xml version="1.0"?><TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">` +
		`<TestDefinitions>` +
		`<UnitTest id="1" storage="/home/ci/myrepo/tests/a.tests/bin/debug/a.tests.dll"><TestMethod codeBase="/home/ci/MyRepo/tests/A.Tests/bin/Debug/A.Tests.dll" className="A.Tests.Y" name="Fails"/></UnitTest>` +
		`<UnitTest id="2" storage="/home/ci/myrepo/tests/a.tests/bin/debug/a.tests.dll"><TestMethod codeBase="/home/ci/MyRepo/tests/A.Tests/bin/Debug/A.Tests.dll" className="A.Tests.X" name="Overflows"/></UnitTest>` +
		`</TestDefinitions>` +
		`<Results><UnitTestResult testId="1" testName="Fails" outcome="Failed"/></Results>` +
		`<ResultSummary outcome="Failed"><Counters total="2" executed="1" failed="1"/><RunInfos><RunInfo outcome="Error"><Text>The active test run was aborted. Reason: Test host process crashed : Stack overflow.</Text></RunInfo></RunInfos></ResultSummary>` +
		`</TestRun>`
	r, err := ParseBytes([]byte(crashed), "trx")
	if err != nil || len(r.Failures) != 2 || r.Failures[0].Case != "Fails" || r.Failures[1].Test != "(test run aborted)" {
		t.Fatalf("crash after a failure: %+v, %v", r, err)
	}
	const want = "/home/ci/MyRepo/tests/A.Tests/bin/Debug/A.Tests.dll"
	if r.Failures[0].Storage != want || r.Failures[1].Storage != want {
		t.Errorf("storage should come from codeBase: %+v", r.Failures)
	}

	// An ordinary failing run (outcome Failed, error counter for an Error-outcome test) gets no fabricated abort.
	failing := `<?xml version="1.0"?><TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">` +
		`<TestDefinitions><UnitTest id="1"><TestMethod className="A.Tests.Y" name="Fails"/></UnitTest></TestDefinitions>` +
		`<Results><UnitTestResult testId="1" testName="Fails" outcome="Error"/></Results>` +
		`<ResultSummary outcome="Failed"><Counters total="1" executed="1" error="1"/></ResultSummary>` +
		`</TestRun>`
	r, err = ParseBytes([]byte(failing), "trx")
	if err != nil || len(r.Failures) != 1 || r.Failures[0].Case != "Fails" {
		t.Fatalf("failing run: %+v, %v", r, err)
	}
}

func TestJUnitSuiteFailureWithNestedSuitesAndCases(t *testing.T) {
	xml := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="com.x.OuterTest">
    <error message="@BeforeAll boom"/>
    <testsuite name="com.x.OuterTest$Inner">
      <testcase classname="com.x.OuterTest$Inner" name="ok"/>
    </testsuite>
  </testsuite>
  <testsuite name="com.x.AfterAllTest">
    <testcase classname="com.x.AfterAllTest" name="a"><failure message="assert a"/></testcase>
    <error message="@AfterAll cleanup failed"/>
  </testsuite>
  <testsuite name="com.x.CopiedTest">
    <testcase classname="com.x.CopiedTest" name="b"><failure message="assert b"/></testcase>
    <failure message="assert b"/>
  </testsuite>
</testsuites>`
	r, err := ParseBytes([]byte(xml), "junit")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range r.Failures {
		got = append(got, f.Test+"|"+f.Message)
	}
	want := []string{
		"com.x.OuterTest|@BeforeAll boom",
		"com.x.AfterAllTest > a|assert a",
		"com.x.AfterAllTest|@AfterAll cleanup failed",
		"com.x.CopiedTest > b|assert b",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("failures:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
