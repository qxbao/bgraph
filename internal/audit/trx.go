package audit

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type trxRun struct {
	XMLName     xml.Name `xml:""`
	Definitions []struct {
		ID      string `xml:"id,attr"`
		Name    string `xml:"name,attr"`
		Storage string `xml:"storage,attr"`
		Method  struct {
			CodeBase  string `xml:"codeBase,attr"`
			ClassName string `xml:"className,attr"`
			Name      string `xml:"name,attr"`
		} `xml:"TestMethod"`
	} `xml:"TestDefinitions>UnitTest"`
	Results []trxUnitResult `xml:"Results>UnitTestResult"`
	Summary struct {
		Outcome  string `xml:"outcome,attr"`
		Counters struct {
			Error               int `xml:"error,attr"`
			Timeout             int `xml:"timeout,attr"`
			Aborted             int `xml:"aborted,attr"`
			Disconnected        int `xml:"disconnected,attr"`
			PassedButRunAborted int `xml:"passedButRunAborted,attr"`
			NotExecuted         int `xml:"notExecuted,attr"`
			Inconclusive        int `xml:"inconclusive,attr"`
		} `xml:"Counters"`
		RunInfos []struct {
			Outcome string `xml:"outcome,attr"`
			Text    string `xml:"Text"`
		} `xml:"RunInfos>RunInfo"`
	} `xml:"ResultSummary"`
}

type trxUnitResult struct {
	TestID   string          `xml:"testId,attr"`
	TestName string          `xml:"testName,attr"`
	Outcome  string          `xml:"outcome,attr"`
	Duration string          `xml:"duration,attr"`
	Output   trxOutput       `xml:"Output"`
	Inner    []trxUnitResult `xml:"InnerResults>UnitTestResult"`
}

type trxOutput struct {
	ErrorInfo struct {
		Message string `xml:"Message"`
	} `xml:"ErrorInfo"`
}

type trxDef struct {
	className string
	method    string
	storage   string
}

// parseTRX parses a Visual Studio / `dotnet test --logger trx` XML report (<TestRun>).
func parseTRX(data []byte) (Result, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var run trxRun
	if err := dec.Decode(&run); err != nil && err != io.EOF {
		return Result{}, fmt.Errorf("trx: %w", err)
	}
	if run.XMLName.Local != "TestRun" {
		return Result{}, fmt.Errorf("trx: unexpected root element <%s> (want <TestRun>)", run.XMLName.Local)
	}
	defs := make(map[string]trxDef, len(run.Definitions))
	var soleStorage string
	storages := map[string]bool{}
	for _, d := range run.Definitions {
		cls := cleanTRXClass(d.Method.ClassName)
		// VSTest writes UnitTest.storage lowercased; TestMethod.codeBase keeps the real case, which matters for
		// repo-relative attribution on case-sensitive file systems.
		st := firstNonEmpty(d.Method.CodeBase, d.Storage)
		if st != "" {
			storages[st] = true
			soleStorage = st
		}
		defs[d.ID] = trxDef{
			className: cls,
			method:    firstNonEmpty(d.Method.Name, d.Name),
			storage:   st,
		}
	}
	if len(storages) != 1 {
		soleStorage = ""
	}

	var r Result
	seen := map[[3]string]bool{}
	var visit func(ur trxUnitResult)
	visit = func(ur trxUnitResult) {
		if len(ur.Inner) > 0 {
			failedChild := false
			for _, in := range ur.Inner {
				if trxFailed(in) {
					failedChild = true
				}
				visit(in)
			}
			if failedChild || !trxFailedOutcome(ur.Outcome) {
				return
			}
		}
		r.Total++
		def := defs[ur.TestID]
		caseName := firstNonEmpty(ur.TestName, def.method)
		full := caseName
		if def.className != "" && caseName != "" && !strings.HasPrefix(caseName, def.className+".") {
			full = def.className + "." + caseName
		} else if full == "" {
			full = firstNonEmpty(def.className, "(unknown test)")
		}
		dur := parseTRXDuration(ur.Duration)
		cands := nonEmpty(def.className, caseName)
		outcome := strings.TrimSpace(ur.Outcome)
		if !trxFailedOutcome(ur.Outcome) {
			if strings.EqualFold(outcome, "Passed") {
				r.Cases = append(r.Cases, TestCase{
					Test:        full,
					Outcome:     OutcomePass,
					DurationSec: dur,
					Candidates:  cands,
					Classname:   def.className,
					Case:        caseName,
					Storage:     def.storage,
				})
				var durMs int64
				if dur > 0 {
					durMs = int64(dur*1000 + 0.5)
				}
				r.Passed = append(r.Passed, PassedCase{
					Test:       full,
					Candidates: cands,
					Classname:  def.className,
					Case:       caseName,
					Storage:    def.storage,
					DurationMs: durMs,
				})
			} else {
				// NotExecuted, Skipped, Inconclusive, Pending, empty, or non-Passed Completed
				r.Skipped = append(r.Skipped, Failure{
					Test:       full,
					Message:    clip(outcome),
					Candidates: cands,
					Classname:  def.className,
					Case:       caseName,
					Storage:    def.storage,
				})
			}
			return
		}
		r.Cases = append(r.Cases, TestCase{
			Test:        full,
			Outcome:     OutcomeFail,
			DurationSec: dur,
			Candidates:  cands,
			Classname:   def.className,
			Case:        caseName,
			Storage:     def.storage,
		})
		key := [3]string{def.storage, def.className, full}
		if seen[key] {
			return
		}
		seen[key] = true
		r.Failures = append(r.Failures, Failure{
			Test:        full,
			Message:     clip(ur.Output.ErrorInfo.Message),
			Candidates:  cands,
			Classname:   def.className,
			Case:        caseName,
			Storage:     def.storage,
			DurationSec: dur,
		})
	}
	for _, ur := range run.Results {
		visit(ur)
	}

	// A crashed or aborted test host leaves the tests after the crash without a UnitTestResult; ResultSummary records the
	// abort. Report it whether or not other tests failed first: the tests that never ran may include narrowed-out ones.
	// With no per-test failure, any error signal in the summary (error/timeout counters, a failed outcome) is unexplained
	// and must surface. With per-test failures those signals are already accounted for: only a real abort adds one.
	var why string
	if len(r.Failures) == 0 {
		why = trxRunFailure(&run)
	} else {
		why = trxRunAbort(&run)
	}
	if why != "" {
		r.Failures = append(r.Failures, Failure{
			Test:    "(test run aborted)",
			Message: clip(why),
			Storage: soleStorage,
		})
	}
	// If ResultSummary counters report NotExecuted/Inconclusive tests without individual skipped UnitTestResults, record a skipped entry.
	if c := run.Summary.Counters; (c.NotExecuted > 0 || c.Inconclusive > 0) && len(r.Skipped) == 0 {
		r.Skipped = append(r.Skipped, Failure{
			Test:    "(skipped tests in run summary)",
			Message: fmt.Sprintf("notExecuted=%d inconclusive=%d", c.NotExecuted, c.Inconclusive),
			Storage: soleStorage,
		})
	}
	return r, nil
}

// trxRunAbort describes a test host crash or run abort recorded in ResultSummary, or returns "". Unlike trxRunFailure it
// ignores signals that per-test failures already explain (outcome "Failed", error/timeout counters).
func trxRunAbort(run *trxRun) string {
	c := run.Summary.Counters
	aborted := c.Aborted+c.Disconnected+c.PassedButRunAborted > 0
	for _, ri := range run.Summary.RunInfos {
		t := strings.ToLower(ri.Text)
		if strings.EqualFold(ri.Outcome, "Error") && (strings.Contains(t, "aborted") || strings.Contains(t, "crashed")) {
			return ri.Text
		}
	}
	if aborted {
		return fmt.Sprintf("test host reported %d aborted, %d disconnected", c.Aborted+c.PassedButRunAborted, c.Disconnected)
	}
	switch strings.TrimSpace(run.Summary.Outcome) {
	case "Aborted", "Disconnected":
		return "test run outcome: " + strings.TrimSpace(run.Summary.Outcome)
	}
	return ""
}

// cleanTRXClass strips optional assembly qualification ("Ns.Type, Assembly, Version=...") from TestMethod.className.
func cleanTRXClass(s string) string {
	cls, _, _ := strings.Cut(s, ",")
	return strings.TrimSpace(cls)
}

func trxFailed(ur trxUnitResult) bool {
	if trxFailedOutcome(ur.Outcome) {
		return true
	}
	for _, in := range ur.Inner {
		if trxFailed(in) {
			return true
		}
	}
	return false
}

func trxFailedOutcome(outcome string) bool {
	switch strings.TrimSpace(outcome) {
	case "", "Passed", "NotExecuted", "Inconclusive", "Skipped", "Pending", "Completed":
		return false
	default:
		return true
	}
}

func trxRunFailure(run *trxRun) string {
	c := run.Summary.Counters
	badCounters := c.Error+c.Timeout+c.Aborted+c.Disconnected+c.PassedButRunAborted > 0
	sumOutcome := strings.TrimSpace(run.Summary.Outcome)
	sumFailed := sumOutcome != "" && !strings.EqualFold(sumOutcome, "Completed") && !strings.EqualFold(sumOutcome, "Passed")
	for _, ri := range run.Summary.RunInfos {
		t := strings.ToLower(ri.Text)
		if strings.EqualFold(ri.Outcome, "Error") || ((badCounters || sumFailed) && (strings.Contains(t, "aborted") || strings.Contains(t, "crashed"))) {
			return ri.Text
		}
	}
	if badCounters {
		return fmt.Sprintf("test host reported %d error(s), %d timeout(s), %d aborted, %d disconnected",
			c.Error, c.Timeout, c.Aborted+c.PassedButRunAborted, c.Disconnected)
	}
	switch sumOutcome {
	case "Aborted", "Error", "Failed", "Timeout", "Disconnected":
		return "test run outcome: " + sumOutcome
	}
	return ""
}

// parseTRXDuration parses VSTest "HH:MM:SS.fffffff" timestamps into seconds.
func parseTRXDuration(raw string) float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return parseSeconds(s)
	}
	hh, err1 := strconv.ParseFloat(parts[0], 64)
	mm, err2 := strconv.ParseFloat(parts[1], 64)
	ss, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil || hh < 0 || mm < 0 || ss < 0 {
		return 0
	}
	return hh*3600 + mm*60 + ss
}
