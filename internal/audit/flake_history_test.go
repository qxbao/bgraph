package audit

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestJUnitFlakyFailureRerunAndDurations(t *testing.T) {
	xml := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="suite" file="tests/api.test.ts">
    <testcase name="retried_and_passed" classname="api" time="1.250">
      <flakyFailure message="connection reset"/>
    </testcase>
    <testcase name="failed_every_retry" classname="api" time="2.500">
      <failure message="still failing"/>
      <rerunFailure message="attempt 2 also failed"/>
    </testcase>
    <testcase name="explicit_flaky_with_failure" classname="api" time="1.000">
      <failure message="failed"/>
      <flakyFailure message="flagged flaky"/>
    </testcase>
    <testcase name="clean_pass" classname="api" time="0.750"/>
    <testcase name="skipped_case" classname="api" time="0.001">
      <skipped/>
    </testcase>
  </testsuite>
</testsuites>`

	r, err := ParseBytes([]byte(xml), FormatAuto)
	if err != nil {
		t.Fatal(err)
	}
	if r.Total != 5 || len(r.Failures) != 2 {
		t.Fatalf("Total=%d Failures=%d, want 5 and 2 (%+v)", r.Total, len(r.Failures), r)
	}
	// <failure> + <rerunFailure> failed initial attempt AND every retry -> deterministic failure (Flaky=false, OutcomeFail).
	if r.Failures[0].Flaky || math.Abs(r.Failures[0].DurationSec-2.5) > 1e-6 {
		t.Errorf("failed_every_retry = %+v, want Flaky=false DurationSec=2.5", r.Failures[0])
	}
	// Explicit <flakyFailure> marks Flaky=true.
	if !r.Failures[1].Flaky || math.Abs(r.Failures[1].DurationSec-1.0) > 1e-6 {
		t.Errorf("explicit_flaky_with_failure = %+v, want Flaky=true DurationSec=1.0", r.Failures[1])
	}
	// Executed cases: retried_and_passed (FLAKED), failed_every_retry (FAIL), explicit_flaky_with_failure (FLAKED), clean_pass (PASS).
	if len(r.Cases) != 4 {
		t.Fatalf("Cases = %+v, want 4 non-skipped cases", r.Cases)
	}
	if r.Cases[0].Outcome != OutcomeFlaked || r.Cases[1].Outcome != OutcomeFail || r.Cases[2].Outcome != OutcomeFlaked || r.Cases[3].Outcome != OutcomePass {
		t.Errorf("unexpected case outcomes: %+v", r.Cases)
	}
}

func TestHistoryGitTreeSHAFlakeAndMedianDurations(t *testing.T) {
	stateDir := t.TempDir()
	const treeA = "1111111111111111111111111111111111111111"
	const treeB = "2222222222222222222222222222222222222222"

	// Single run where one test in go:pkg passes and another test in go:pkg fails MUST NOT be marked flaky.
	// Likewise, a single run where one test in go:mixed had <flakyFailure> (OutcomeFlaked) and another test in go:mixed
	// had a deterministic <failure> (OutcomeFail) MUST NOT populate flakyOnTree["go:mixed"] (never excusing the
	// deterministic failure!), while still tracking go:mixed in LoadKnownFlakyUnits.
	flaky, err := RecordObservations(stateDir, treeA, []UnitObservation{
		{Unit: "go:pkg", Outcome: OutcomePass, DurationSec: 1.0},
		{Unit: "go:pkg", Outcome: OutcomeFail, DurationSec: 3.0},
		{Unit: "go:mixed", Outcome: OutcomeFlaked, DurationSec: 1.0},
		{Unit: "go:mixed", Outcome: OutcomeFail, DurationSec: 2.0},
		{Unit: "go:flaky", Outcome: OutcomePass, DurationSec: 2.0},
		{Unit: "go:flaky2", Outcome: OutcomeFlaked, DurationSec: 6.0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(flaky) != 0 {
		t.Fatalf("single-run mixed pass/flaked + fail within one unit must not populate flakyOnTree, got %v", flaky)
	}

	// Second run on the IDENTICAL GitTreeSHA where go:flaky and go:flaky2 (which whole-unit succeeded on Run 1) now fail
	// -> both have cross-run whole-unit PASS + FAIL on treeA -> proven flake on treeA!
	flaky2, err := RecordObservations(stateDir, treeA, []UnitObservation{
		{Unit: "go:flaky", Outcome: OutcomeFail, DurationSec: 4.0},
		{Unit: "go:flaky2", Outcome: OutcomeFail, DurationSec: 8.0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if flaky2["go:flaky"] == "" || flaky2["go:flaky2"] == "" {
		t.Fatalf("expected go:flaky and go:flaky2 proven flaky across runs on treeA, got %v", flaky2)
	}

	// A brand-new failure on a DIFFERENT treeB is NOT flaky on treeB.
	flakyB, err := RecordObservations(stateDir, treeB, []UnitObservation{
		{Unit: "go:flaky", Outcome: OutcomeFail, DurationSec: 10.0},
		{Unit: "go:realbug", Outcome: OutcomeFail, DurationSec: 5.0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if flakyB["go:flaky"] != "" || flakyB["go:realbug"] != "" {
		t.Fatalf("new failure on treeB without treeB pass must not be excused as flaky on treeB: %v", flakyB)
	}

	// Median duration for go:flaky across [2.0, 4.0, 10.0] is 4.0s; known flaky set includes go:flaky, go:flaky2, and go:mixed.
	durs := LoadUnitDurations(stateDir)
	if math.Abs(durs["go:flaky"]-4.0) > 1e-6 {
		t.Errorf("median duration for go:flaky = %v, want 4.0", durs["go:flaky"])
	}
	knownFlaky := LoadKnownFlakyUnits(stateDir)
	if !knownFlaky["go:flaky"] || !knownFlaky["go:flaky2"] || !knownFlaky["go:mixed"] || knownFlaky["go:pkg"] || knownFlaky["go:realbug"] {
		t.Errorf("LoadKnownFlakyUnits = %v", knownFlaky)
	}

	// Corrupt history SQLite self-heals on next RecordObservations call.
	// '#' and '?' would end the SQLite URI's path if left unescaped; Windows file names cannot contain '?'.
	special := "dir#with?chars"
	if runtime.GOOS == "windows" {
		special = "dir#with%chars"
	}
	corruptDir := filepath.Join(t.TempDir(), special)
	if err := os.MkdirAll(corruptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, historyDBName), []byte("not-a-valid-sqlite-header"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordObservations(corruptDir, treeA, []UnitObservation{{Unit: "go:healed", Outcome: OutcomePass, DurationSec: 1.5}}); err != nil {
		t.Fatalf("expected corrupt audit_history.sqlite to self-heal, got error: %v", err)
	}
	if d := LoadUnitDurations(corruptDir)["go:healed"]; math.Abs(d-1.5) > 1e-6 {
		t.Errorf("healed duration = %v, want 1.5", d)
	}
}

func TestGoJSONFailedPackageUsesPackageWallDurationOnce(t *testing.T) {
	stream := `{"Action":"run","Package":"example.com/m/pkg","Test":"TestParallelA"}
{"Action":"pass","Package":"example.com/m/pkg","Test":"TestParallelA","Elapsed":4.0}
{"Action":"fail","Package":"example.com/m/pkg","Test":"TestSub/one"}
{"Action":"fail","Package":"example.com/m/pkg","Test":"TestSub/two"}
{"Action":"fail","Package":"example.com/m/pkg","Test":"TestSub","Elapsed":3.0}
{"Action":"fail","Package":"example.com/m/pkg","Elapsed":4.25}
`
	r, err := ParseBytes([]byte(stream), FormatGoJSON)
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	for _, tc := range r.Cases {
		sum += tc.DurationSec
	}
	if math.Abs(sum-4.25) > 1e-6 {
		t.Fatalf("sum of go-json case durations = %v, want package wall time 4.25 (cases=%+v)", sum, r.Cases)
	}
}
