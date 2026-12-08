// Package audit parses test-result files (JUnit XML, VSTest TRX, Jest/Vitest JSON, Playwright JSON, `go test -json`) into
// a flat list of failed test cases, and maps failures to repo-relative test files (docs/cli.md, audit).
//
// It only extracts facts from the results; deciding whether bgraph's selection covers a failure is done by the
// root package (Index.Audit).
package audit

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Format names.
const (
	FormatAuto       = "auto"
	FormatJUnit      = "junit"
	FormatTRX        = "trx"
	FormatJestJSON   = "jest-json"
	FormatPlaywright = "playwright-json"
	FormatGoJSON     = "go-json"
)

// Formats lists every format name accepted by Parse, auto first.
var Formats = []string{FormatAuto, FormatJUnit, FormatTRX, FormatJestJSON, FormatPlaywright, FormatGoJSON}

// Failure is one failed (or errored; never skipped) test case.
type Failure struct {
	Test    string // test case name (full name when the format provides one)
	Message string // first line of the failure message, possibly empty
	// Candidates are the paths that may identify the test file, best first, exactly as written in the results
	// (not normalized). The mapper tries them in order.
	Candidates []string
	// Classname is the structured class, target or suite identifier reported on the test case (JUnit classname/class,
	// TRX TestMethod.className), when present.
	Classname string
	// Suite is the enclosing <testsuite name="..."> (JUnit), when present.
	Suite string
	// Case is the leaf test method or registered test name (JUnit testcase name, TRX TestMethod.name), when present.
	Case string
	// Storage is the test assembly or binary path (TRX UnitTest.storage / TestMethod.codeBase), when present.
	Storage string
	// Package is the Go import path of the failed test's package (go-json only). Go test units are packages, so the
	// failure maps to the unit by import path instead of by file.
	Package string
	// Flaky is true when the test report explicitly flagged this case with <flakyFailure>, <flakyError>, or Playwright
	// status="flaky" (note: <failure>+<rerunFailure> means failed on initial attempt and every retry, so Flaky is false).
	Flaky bool
	// DurationSec is the reported execution duration in seconds when > 0.
	DurationSec float64
}

// CaseOutcome is the execution outcome of an observed test case for flake & duration tracking.
type CaseOutcome string

const (
	OutcomePass   CaseOutcome = "PASS"
	OutcomeFail   CaseOutcome = "FAIL"
	OutcomeFlaked CaseOutcome = "FLAKED"
)

// TestCase is one executed (non-skipped) test case observed in a results file, used to populate per-unit duration
// medians for LPT sharding and Git-Tree-SHA pass/fail flake history.
type TestCase struct {
	Test        string
	Outcome     CaseOutcome
	DurationSec float64
	Candidates  []string
	Classname   string
	Suite       string
	Case        string
	Storage     string
	Package     string
}

// PassedCase is one passing (never failed, errored, skipped, or flaky-retried) test case parsed from a results file.
// It carries the same location metadata as Failure so TASTING result caching can attribute passes unambiguously.
type PassedCase struct {
	Test       string
	Candidates []string
	Classname  string
	Suite      string
	Case       string
	Storage    string
	Package    string
	DurationMs int64
}

// Result is the parsed content of one results file.
type Result struct {
	Source   string       // path of the results file ("" when parsed from memory)
	Format   string       // the concrete format (never "auto")
	Total    int          // test cases seen
	Failures []Failure    // failed or errored test cases
	Cases    []TestCase   // all executed (non-skipped) test cases with outcome and duration
	Passed   []PassedCase // passing (never failed, errored, skipped, or flaky-retried) test cases
	Flaky    []Failure    // retried-and-passed / flaky test cases (never in Failures or Passed)
	Skipped  []Failure    // skipped / pending / disabled / not-executed test cases (never in Failures or Passed)
}

// Parse reads and parses a results file. format is one of Formats.
func Parse(path, format string) (Result, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Result{}, err
	}
	r, err := ParseBytes(b, format)
	r.Source = path
	if err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// ParseBytes parses results held in memory.
func ParseBytes(data []byte, format string) (Result, error) {
	if format == "" {
		format = FormatAuto
	}
	if format == FormatAuto {
		f, err := Detect(data)
		if err != nil {
			return Result{}, err
		}
		format = f
	}
	var (
		r   Result
		err error
	)
	switch format {
	case FormatJUnit:
		r, err = parseJUnit(data)
	case FormatTRX:
		r, err = parseTRX(data)
	case FormatJestJSON:
		r, err = parseJest(data)
	case FormatPlaywright:
		r, err = parsePlaywright(data)
	case FormatGoJSON:
		r, err = parseGoJSON(data)
	default:
		return Result{}, fmt.Errorf("unknown format %q (want %s)", format, strings.Join(Formats, "|"))
	}
	r.Format = format
	return r, err
}

// Detect guesses the format from the content: XML <TestRun> → trx; XML <testsuite>/<testsuites> → junit; JSON lines
// whose first object has an Action key → go-json; JSON with testResults → jest-json; JSON with suites and config →
// playwright-json.
func Detect(data []byte) (string, error) {
	t := bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	t = bytes.TrimSpace(t)
	if len(t) == 0 {
		return "", errors.New("empty results file")
	}
	switch t[0] {
	case '<':
		return detectXML(t)
	case '{':
		if isGoJSON(t) {
			return FormatGoJSON, nil
		}
		keys, err := topKeys(t)
		if err != nil {
			return "", err
		}
		if keys["testResults"] {
			return FormatJestJSON, nil
		}
		if keys["suites"] && keys["config"] {
			return FormatPlaywright, nil
		}
		return "", errors.New("unrecognized JSON results (no testResults, or suites+config)")
	}
	return "", errors.New("unrecognized results format (neither XML nor JSON)")
}

func detectXML(data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", fmt.Errorf("xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "testsuite", "testsuites":
			return FormatJUnit, nil
		case "TestRun":
			return FormatTRX, nil
		default:
			return "", fmt.Errorf("unrecognized XML results root <%s> (want <testsuite>, <testsuites> or <TestRun>)", se.Name.Local)
		}
	}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}
