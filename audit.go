package bgraph

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/audit"
	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/eco/node"
	"github.com/qxbao/bgraph/internal/eco/python"
	"github.com/qxbao/bgraph/internal/eco/ruby"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/runner"
)

// AuditResult is the parsed content of one test-results file (see internal/audit).
type AuditResult = audit.Result

// Audit run status values (Google ICSE-SEIP 3-state shadow taxonomy).
const (
	AuditStatusClean            = "clean"
	AuditStatusMissedRegression = "missed_regression"
	AuditStatusMissedFlaky      = "missed_flaky"
)

// AuditWidening is a compact widening record persisted in AuditReport and shadow audit JSONL logs.
type AuditWidening struct {
	Reason string `json:"reason"`
	Tier   Tier   `json:"tier"`
	Path   string `json:"path,omitempty"`
	Scope  string `json:"scope,omitempty"`
}

// FailedTest is one failed test case together with the test file and/or unit it was mapped to.
type FailedTest struct {
	File        string `json:"file,omitempty"` // repo-relative test file; empty for unmapped failures and unit-only mappings
	Unit        string `json:"unit,omitempty"` // test unit ID when mapped to a unit (Go, JVM, .NET, PHP, Rust, Swift, C/C++)
	Test        string `json:"test"`
	Source      string `json:"source,omitempty"` // results file it came from
	Reason      string `json:"reason"`           // why it is missed / unmapped
	Flaky       bool   `json:"flaky,omitempty"`  // proven flaky on this git tree or tagged <flakyFailure>/<flakyError>
	FlakeReason string `json:"flake_reason,omitempty"`
}

// AuditReport is the outcome of shadow-mode auditing (docs/cli.md, audit).
type AuditReport struct {
	Scope            Tier            `json:"scope"`
	Base             string          `json:"base,omitempty"`
	Head             string          `json:"head,omitempty"`
	Tree             string          `json:"tree,omitempty"`              // git tree SHA (or dirty worktree content digest)
	Status           string          `json:"status,omitempty"`            // "clean", "missed_regression", or "missed_flaky"
	Selected         int             `json:"selected"`                    // number of selected test units (0 for scope full)
	Total            int             `json:"total"`                       // test units at head (0 when unknown)
	Full             bool            `json:"full"`                        // the selection runs the whole suite (scope full, or a runner falls back to it)
	Widening         []AuditWidening `json:"widening,omitempty"`          // compact widening attribution for shadow analytics
	Narrowed         int             `json:"narrowed,omitempty"`          // widened test units removed by the dynamic layer
	Failed           int             `json:"failed"`                      // failed test cases across all results
	Missed           []FailedTest    `json:"missed"`                      // failed, but the selection would not have run them
	MissedRegression int             `json:"missed_regression,omitempty"` // non-flaky missed failures
	MissedFlaky      int             `json:"missed_flaky,omitempty"`      // missed failures proven flaky on this git tree or runner report
	Unmapped         []FailedTest    `json:"unmapped"`                    // failed, but not attributable to a known test file or unit
	Warnings         []string        `json:"warnings,omitempty"`          // warnings when coverage cannot be verified (e.g. 100% unmapped failures)
	Clean            bool            `json:"clean"`                       // no missed failure (unmapped failures do not affect it)
}

// Audit compares what bgraph would have selected for ch with the failures in results (a full suite run) and reports
// every failed test the selection would have skipped. A missed failure is either an unsafe miss, a flaky test or a
// failure that already existed on the base: Audit cannot tell, so it reports and the caller judges.
//
// Coverage rule (fail-closed toward reporting). A failing test is covered iff:
//   - the selection scope is full (the runner runs everything; nothing can be missed), or
//   - runner.Commands turns the selection into a full run (unsupported runner, or a non-empty scope with no tests), or
//   - for file-unit ecosystems (Node, Python, Ruby, Dart, Elixir), the file is in Files of some SelectedTest or below
//     one of them (a Python directory unit: pytest collection hooks), or covered by a Whole SelectedTest of its ecosystem, or
//   - for virtual-node and package ecosystems (Go, JVM, .NET, PHP, Rust, Swift, C/C++, Zig), every candidate owning unit is
//     selected (or covered by a Whole unit of the same ecosystem) AND, when narrowed by ClassFilter (Go/Rust functions,
//     JVM/.NET test classes, PHP test files), its sub-unit is in SelectedTest.Classes.
//
// Units or sub-units removed by the dynamic layer (Selection.Narrowed / ClassFilter) are not run: their failures are
// missed like any other.
//
// Failures that cannot be attributed to a known test file or unit (describe-name-only JUnit classnames, files unknown to
// the head tree, or targets ambiguous between a selected and an unselected unit) are returned in Unmapped and never
// dropped. When every failure in a non-full run is unmapped, AuditReport.Warnings surfaces an explicit warning.
func (ix *Index) Audit(ctx context.Context, ch Change, results []AuditResult) (AuditReport, error) {
	sel, err := ix.Select(ctx, ch)
	if err != nil {
		return AuditReport{}, err
	}
	plan, err := runner.Commands(sel, runner.Options{})
	if err != nil {
		return AuditReport{}, err
	}
	full := sel.Scope == model.TierFull || plan.Scope == model.TierFull
	rev := ""
	if !ch.Worktree && ch.Head != "" {
		rev = ch.Head
	}
	total := 0
	if n, ok := sel.IndexStats["units"]; ok {
		total = n
	}
	var an *analyzed
	failedCount, caseCount := 0, 0
	for _, r := range results {
		failedCount += len(r.Failures)
		caseCount += len(r.Cases)
	}
	needHistory := ix.stateDir != "" && caseCount > 0
	if (!full && failedCount > 0) || needHistory {
		an, err = ix.analyzeRev(ctx, rev)
		if err != nil {
			if !full && failedCount > 0 {
				return AuditReport{}, err
			}
		} else if total == 0 {
			for _, a := range an.Analyses {
				total += len(a.Tests)
			}
		}
	} else if total == 0 {
		if a2, aerr := ix.analyzeRev(ctx, rev); aerr == nil {
			for _, a := range a2.Analyses {
				total += len(a.Tests)
			}
		}
	}
	treeSHA := ix.auditTreeSHA(ctx, ch)
	flakyOnTree := ix.recordAuditHistory(treeSHA, an, results)
	return ix.auditSelectionWithHistory(sel, full, total, treeSHA, flakyOnTree, an, results), nil
}

func (ix *Index) auditSelection(sel Selection, full bool, total int, an *analyzed, results []AuditResult) AuditReport {
	return ix.auditSelectionWithHistory(sel, full, total, "", nil, an, results)
}

func (ix *Index) auditSelectionWithHistory(sel Selection, full bool, total int, treeSHA string, flakyOnTree map[string]string, an *analyzed, results []AuditResult) AuditReport {
	rep := AuditReport{
		Scope:    sel.Scope,
		Base:     sel.Base,
		Head:     sel.Head,
		Tree:     treeSHA,
		Status:   AuditStatusClean,
		Selected: len(sel.Tests),
		Total:    total,
		Full:     full,
		Widening: compactAuditWidening(sel.Widening),
		Narrowed: len(sel.Narrowed),
		Missed:   []FailedTest{},
		Unmapped: []FailedTest{},
		Clean:    true,
	}
	for _, r := range results {
		rep.Failed += len(r.Failures)
	}
	if rep.Full || rep.Failed == 0 || an == nil {
		return rep
	}
	var known, fileProjects []string
	fileEco := map[string]string{}
	unitEco := map[string]string{}
	byPkg := map[string][]model.TestUnit{} // Go import path → units
	for _, a := range an.Analyses {
		hasFileEco := false
		for _, u := range a.Tests {
			unitEco[u.ID] = u.Eco
			switch u.Eco {
			case node.Name, python.Name, ruby.Name, dart.Name, elixir.Name:
				hasFileEco = true
				if !slices.Contains(fileProjects, u.Project) {
					fileProjects = append(fileProjects, u.Project)
				}
			}
			for _, f := range u.Files {
				if !strings.HasPrefix(f, "<") {
					known = append(known, f)
					fileEco[f] = u.Eco
					if !slices.Contains(fileProjects, u.Project) {
						fileProjects = append(fileProjects, u.Project)
					}
				}
			}
			if u.Eco == golang.Name && u.Package != "" {
				byPkg[u.Package] = append(byPkg[u.Package], u)
			}
		}
		if hasFileEco {
			for f, role := range a.Roles {
				if role == model.RoleTest && !strings.HasPrefix(f, "<") {
					known = append(known, f)
					if len(a.Tests) > 0 && fileEco[f] == "" {
						fileEco[f] = a.Tests[0].Eco
					}
				}
			}
		}
	}
	slices.Sort(known)
	known = slices.Compact(known)

	covered := func(f string) bool {
		fe := fileEco[f]
		for _, t := range sel.Tests {
			if slices.ContainsFunc(t.Files, func(tf string) bool { return !strings.HasPrefix(tf, "<") && eco.Within(f, tf) }) {
				return true
			}
			if t.Whole && (fe == "" || unitEco[t.Unit] == "" || unitEco[t.Unit] == fe) && eco.Within(f, t.Project) {
				return true
			}
		}
		return false
	}
	// wholeCovers reports whether an unselected virtual-node unit u is still run by a selected Whole unit of its own
	// ecosystem. covered() cannot be used on u.Files: virtual nodes (<go:dir>) have no file ecosystem, so a Whole unit
	// of any other ecosystem at an enclosing directory would claim them.
	wholeCovers := func(u model.TestUnit) bool {
		return slices.ContainsFunc(sel.Tests, func(t SelectedTest) bool {
			return t.Whole && unitEco[t.Unit] == u.Eco && eco.Within(normDir(u.Project), normDir(t.Project))
		})
	}
	why := fmt.Sprintf("not reached from any changed file (scope %s, %d changed, %d test units selected)", sel.Scope, len(sel.Changed), len(sel.Tests))
	if len(sel.Changed) == 0 {
		why = "no changed file: the selection is empty"
	}

	var altRoots []string
	if r, err := filepath.EvalSymlinks(ix.repo.Root); err == nil && r != ix.repo.Root {
		altRoots = append(altRoots, r)
	}
	vix := newVirtualAuditIndex(ix.repo.Root, altRoots, an)

	for _, r := range results {
		resDir := ""
		if r.Source != "" {
			if abs, err := filepath.Abs(filepath.Dir(r.Source)); err == nil {
				resDir = abs
			}
		}
		m := &audit.Mapper{Root: ix.repo.Root, AltRoots: altRoots, ResultsDir: resDir, Known: known, Projects: fileProjects}
		for _, f := range r.Failures {
			ft := FailedTest{Test: f.Test, Source: r.Source}
			if f.Flaky {
				ft.Flaky = true
				ft.FlakeReason = "reported as flaky/retried by test runner"
			}
			if f.Package != "" {
				units := byPkg[f.Package]
				switch len(units) {
				case 1:
					ft.Unit = units[0].ID
					i := slices.IndexFunc(sel.Tests, func(t SelectedTest) bool { return t.Unit == units[0].ID })
					switch {
					case i < 0 && !wholeCovers(units[0]):
						ft.Reason = why
						rep.Missed = append(rep.Missed, ft)
					case i >= 0 && sel.Tests[i].ClassFilter && f.Test != "" && f.Test != "(package failed)" && f.Test != "TestMain":
						// A package-level failure (build, vet, TestMain, init) is not a removed function: the narrowed
						// package still builds and runs TestMain.
						// The Go layer runs only the kept top-level test functions of a narrowed package.
						top, _, _ := strings.Cut(f.Test, "/")
						if !slices.Contains(sel.Tests[i].Classes, top) {
							ft.Reason = "selected package, but its test function " + top + " was removed by the dynamic layer"
							for _, n := range sel.Narrowed {
								if n.Unit == units[0].ID+"#"+top {
									ft.Reason += ": " + n.Reason
								}
							}
							rep.Missed = append(rep.Missed, ft)
						}
					}
				case 0:
					ft.Reason = "no Go test package with import path " + f.Package
					rep.Unmapped = append(rep.Unmapped, ft)
				default:
					ft.Reason = "Go import path " + f.Package + " names several test packages"
					rep.Unmapped = append(rep.Unmapped, ft)
				}
				continue
			}

			if r.Format != audit.FormatTRX && len(known) > 0 {
				file, out := m.Map(f.Candidates)
				switch out {
				case audit.Mapped:
					ft.File = file
					if covered(file) {
						continue
					}
					ft.Reason = why
					for _, n := range sel.Narrowed {
						if n.Unit == file {
							ft.Reason = "selected but removed by the dynamic layer: " + n.Reason
						}
					}
					rep.Missed = append(rep.Missed, ft)
					continue
				case audit.Ambiguous:
					ft.Reason = "test file is ambiguous (candidate matches several known test files)"
					rep.Unmapped = append(rep.Unmapped, ft)
					continue
				}
			}

			matches, amb := vix.resolve(f, r.Format, resDir)
			if amb {
				ft.Reason = "test file is ambiguous (candidate matches several known test files)"
				rep.Unmapped = append(rep.Unmapped, ft)
				continue
			}
			if len(matches) == 0 {
				ft.Reason = "cannot map to a known test file (candidates: " + fmt.Sprint(f.Candidates) + ")"
				rep.Unmapped = append(rep.Unmapped, ft)
				continue
			}

			nCovered, nMissed := 0, 0
			var firstMiss unitMatch
			firstMissWhy := ""
			var unitIDs []string
			sameFile := matches[0].file
			for _, cand := range matches {
				unitIDs = addUniqueStr(unitIDs, cand.unit.ID)
				if cand.file != sameFile {
					sameFile = ""
				}
				v, mwhy := vix.evaluateMatch(cand, sel, unitEco, why)
				switch v {
				case verdictCovered:
					nCovered++
				case verdictMissed:
					if nMissed == 0 {
						firstMiss, firstMissWhy = cand, mwhy
					}
					nMissed++
				}
			}

			switch {
			case nCovered == len(matches):
				continue
			case nMissed == len(matches):
				ft.File = sameFile
				ft.Unit = firstMiss.unit.ID
				ft.Reason = firstMissWhy
				if len(unitIDs) > 1 {
					ft.Reason += " (candidate units: " + strings.Join(unitIDs, ", ") + ")"
				}
				rep.Missed = append(rep.Missed, ft)
			case len(matches) == 1:
				ft.File = matches[0].file
				ft.Unit = matches[0].unit.ID
				ft.Reason = "selected unit " + matches[0].unit.ID + " is narrowed by the dynamic layer, and the failure does not identify its class or test file"
				rep.Unmapped = append(rep.Unmapped, ft)
			case len(unitIDs) == 1:
				// Matches are keyed by (unit, file) for PHP and (unit, class) for JVM/.NET/Go: one unit with a kept and
				// a removed sub-unit.
				ft.Unit = unitIDs[0]
				ft.Reason = "test target is ambiguous between test files or classes of " + unitIDs[0] +
					" (narrowed by the dynamic layer)"
				rep.Unmapped = append(rep.Unmapped, ft)
			default:
				ft.Reason = "test target is ambiguous across units (" + strings.Join(unitIDs, ", ") + ")"
				rep.Unmapped = append(rep.Unmapped, ft)
			}
		}
	}

	if rep.Failed > 0 && len(rep.Unmapped) == rep.Failed {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf(
			"all %d failed test case(s) are unmapped: shadow audit could not verify selection coverage (pass --strict to fail on unmapped failures, or enable file/class attributes in your test reporter)",
			rep.Failed))
	}
	finalizeAuditFlakyStatus(&rep, flakyOnTree)
	rep.Clean = len(rep.Missed) == 0
	return rep
}
