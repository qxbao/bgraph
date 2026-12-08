package main

import (
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/model"
)

// auditSummary aggregates a shadow log (`bgraph audit --summary --log FILE`).
type auditSummary struct {
	Runs                 int                  `json:"runs"`
	Skipped              int                  `json:"skipped_lines"` // lines that are not audit runs
	Clean                int                  `json:"clean_runs"`
	CleanStreak          int                  `json:"clean_streak"`          // clean runs in a row at the end of the log
	DeflakedCleanStreak  int                  `json:"deflaked_clean_streak"` // consecutive runs without missed_regression at the tail
	MissedRegressionRuns int                  `json:"missed_regression_runs"`
	MissedFlakyRuns      int                  `json:"missed_flaky_runs"`
	MissRate             float64              `json:"miss_rate"`            // len(MissedRuns) / Runs
	RegressionMissRate   float64              `json:"regression_miss_rate"` // MissedRegressionRuns / Runs
	MissedRuns           []missedRun          `json:"missed_runs"`          // every run with >= 1 missed failure, oldest first
	Unmapped             int                  `json:"unmapped"`             // unmapped failures over all runs
	UnmappedIn           int                  `json:"unmapped_runs"`        // runs with at least one unmapped failure
	FullRuns             int                  `json:"full_runs"`            // runs whose selection was the whole suite
	FullShare            float64              `json:"full_share"`           // FullRuns / Runs
	Measured             int                  `json:"measured_runs"`
	MeanSelected         float64              `json:"mean_selected"` // units, over Measured runs (a full run counts its total)
	MeanTotal            float64              `json:"mean_total"`
	MeanShare            float64              `json:"mean_share"`
	MedianShare          float64              `json:"median_share"`
	SkippedShare         float64              `json:"skipped_share"` // 1 - MeanShare over Measured runs
	UnmeasuredRuns       int                  `json:"unmeasured_runs"`
	NarrowedUnits        int                  `json:"narrowed_units"`
	TopWideningReasons   []wideningReasonStat `json:"top_widening_reasons,omitempty"`
	TopWideningPaths     []wideningPathStat   `json:"top_widening_paths,omitempty"`
	Gate                 *auditGateResult     `json:"gate,omitempty"`
}

type missedRun struct {
	Time   string   `json:"time"`
	Base   string   `json:"base,omitempty"`
	Head   string   `json:"head,omitempty"`
	Tree   string   `json:"tree,omitempty"`
	Status string   `json:"status,omitempty"` // "missed_regression" or "missed_flaky"
	Missed int      `json:"missed"`
	Flaky  int      `json:"flaky,omitempty"`
	Tests  []string `json:"tests"` // "<file or unit> :: <test>"
}

type wideningReasonStat struct {
	Reason string  `json:"reason"`
	Runs   int     `json:"runs"`
	Share  float64 `json:"share"` // Runs / summary.Runs
	Remedy string  `json:"remedy"`
}

type wideningPathStat struct {
	Path   string      `json:"path"`
	Reason string      `json:"reason"`
	Tier   bgraph.Tier `json:"tier"`
	Runs   int         `json:"runs"`
	Remedy string      `json:"remedy"`
}

type auditGateSpec struct {
	raw               string
	minStreak         *int
	minDeflakedStreak *int
	minRuns           *int
	maxMissed         *int
	maxRegressions    *int
	maxUnmapped       *int
	maxShare          *float64
	maxFullShare      *float64
	allowFlaky        bool
}

type auditGateResult struct {
	Spec     string   `json:"spec"`
	Passed   bool     `json:"passed"`
	Checks   []string `json:"checks"`
	Failures []string `json:"failures,omitempty"`
}

func parseAuditGate(spec string) (*auditGateSpec, error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return nil, nil
	}
	g := &auditGateSpec{raw: s}
	clauses := 0
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("invalid --gate clause %q (want key=value)", part)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		clauses++
		parseNonNegInt := func() (*int, error) {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid --gate %s=%q (want integer >= 0)", k, v)
			}
			return &n, nil
		}
		parseRatio := func() (*float64, error) {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0 || f > 1 {
				return nil, fmt.Errorf("invalid --gate %s=%q (want ratio 0..1)", k, v)
			}
			return &f, nil
		}
		var err error
		switch k {
		case "min_streak":
			g.minStreak, err = parseNonNegInt()
		case "min_deflaked_streak":
			g.minDeflakedStreak, err = parseNonNegInt()
		case "min_runs":
			g.minRuns, err = parseNonNegInt()
		case "max_missed":
			g.maxMissed, err = parseNonNegInt()
		case "max_regressions":
			g.maxRegressions, err = parseNonNegInt()
		case "max_unmapped":
			g.maxUnmapped, err = parseNonNegInt()
		case "max_share":
			g.maxShare, err = parseRatio()
		case "max_full_share":
			g.maxFullShare, err = parseRatio()
		case "allow_flaky":
			b, berr := strconv.ParseBool(v)
			if berr != nil {
				return nil, fmt.Errorf("invalid --gate allow_flaky=%q (want true or false)", v)
			}
			g.allowFlaky = b
		default:
			return nil, fmt.Errorf("unknown --gate key %q (supported: min_streak, min_deflaked_streak, min_runs, max_missed, max_regressions, max_share, max_full_share, max_unmapped, allow_flaky)", k)
		}
		if err != nil {
			return nil, err
		}
	}
	if clauses == 0 {
		return nil, fmt.Errorf("empty --gate specification")
	}
	return g, nil
}

func evaluateAuditGate(s auditSummary, g *auditGateSpec) *auditGateResult {
	if g == nil {
		return nil
	}
	res := &auditGateResult{Spec: g.raw, Passed: true}
	check := func(ok bool, desc string) {
		res.Checks = append(res.Checks, desc)
		if !ok {
			res.Passed = false
			res.Failures = append(res.Failures, desc)
		}
	}
	if g.minRuns != nil {
		check(s.Runs >= *g.minRuns, fmt.Sprintf("runs %d >= min_runs %d", s.Runs, *g.minRuns))
	}
	if g.minStreak != nil {
		actual := s.CleanStreak
		label := "clean_streak"
		if g.allowFlaky {
			actual = s.DeflakedCleanStreak
			label = "deflaked_clean_streak"
		}
		check(actual >= *g.minStreak, fmt.Sprintf("%s %d >= min_streak %d", label, actual, *g.minStreak))
	}
	if g.minDeflakedStreak != nil {
		check(s.DeflakedStreak() >= *g.minDeflakedStreak, fmt.Sprintf("deflaked_clean_streak %d >= min_deflaked_streak %d", s.DeflakedCleanStreak, *g.minDeflakedStreak))
	}
	if g.maxMissed != nil {
		actual := len(s.MissedRuns)
		label := "missed_runs"
		if g.allowFlaky {
			actual = s.MissedRegressionRuns
			label = "missed_regression_runs"
		}
		check(actual <= *g.maxMissed, fmt.Sprintf("%s %d <= max_missed %d", label, actual, *g.maxMissed))
	}
	if g.maxRegressions != nil {
		check(s.MissedRegressionRuns <= *g.maxRegressions, fmt.Sprintf("missed_regression_runs %d <= max_regressions %d", s.MissedRegressionRuns, *g.maxRegressions))
	}
	if g.maxUnmapped != nil {
		check(s.Unmapped <= *g.maxUnmapped, fmt.Sprintf("unmapped %d <= max_unmapped %d", s.Unmapped, *g.maxUnmapped))
	}
	if g.maxShare != nil {
		if s.Measured == 0 {
			check(false, fmt.Sprintf("measured_runs 0 cannot satisfy max_share %.3f", *g.maxShare))
		} else {
			check(s.MeanShare <= *g.maxShare+1e-12, fmt.Sprintf("mean_share %.3f <= max_share %.3f", s.MeanShare, *g.maxShare))
		}
	}
	if g.maxFullShare != nil {
		if s.Runs == 0 {
			check(false, fmt.Sprintf("runs 0 cannot satisfy max_full_share %.3f", *g.maxFullShare))
		} else {
			check(s.FullShare <= *g.maxFullShare+1e-12, fmt.Sprintf("full_share %.3f <= max_full_share %.3f", s.FullShare, *g.maxFullShare))
		}
	}
	return res
}

func (s auditSummary) DeflakedStreak() int { return s.DeflakedCleanStreak }

func summarizeAuditLog(runs []auditLogLine, skipped int) auditSummary {
	s := auditSummary{Runs: len(runs), Skipped: skipped, CleanStreak: cleanStreak(runs), MissedRuns: []missedRun{}}

	var shares []float64
	var sel, tot float64
	reasonRuns := map[string]int{}
	type pathKey struct {
		path   string
		reason string
		tier   bgraph.Tier
	}
	pathRuns := map[pathKey]int{}

	deflakedStreak := 0
	for _, r := range runs {
		if r.Clean {
			s.Clean++
		}
		s.NarrowedUnits += r.Narrowed

		// Attribute distinct widening reasons & (path, reason, tier) per run.
		seenReason := map[string]bool{}
		seenPath := map[pathKey]bool{}
		for _, w := range r.Widening {
			if w.Reason != "" && !seenReason[w.Reason] {
				seenReason[w.Reason] = true
				reasonRuns[w.Reason]++
			}
			p := w.Path
			if p == "" {
				p = w.Scope
			}
			if p != "" {
				pk := pathKey{path: p, reason: w.Reason, tier: w.Tier}
				if !seenPath[pk] {
					seenPath[pk] = true
					pathRuns[pk]++
				}
			}
		}

		hasRegressionMiss := false
		if len(r.Missed) > 0 {
			flakyCount := 0
			m := missedRun{Time: r.Time, Base: r.Base, Head: r.Head, Tree: r.Tree, Missed: len(r.Missed)}
			for _, f := range r.Missed {
				isFlaky := f.Flaky || r.Status == bgraph.AuditStatusMissedFlaky
				label := failedName(f) + " :: " + f.Test
				if isFlaky {
					flakyCount++
					label += " [flaky]"
				} else {
					hasRegressionMiss = true
				}
				m.Tests = append(m.Tests, label)
			}
			m.Flaky = flakyCount
			if !hasRegressionMiss {
				m.Status = bgraph.AuditStatusMissedFlaky
				s.MissedFlakyRuns++
			} else {
				m.Status = bgraph.AuditStatusMissedRegression
				s.MissedRegressionRuns++
			}
			s.MissedRuns = append(s.MissedRuns, m)
		}
		if r.Clean || (len(r.Missed) > 0 && !hasRegressionMiss) {
			// A run whose only failure was unmapped under --strict (`r.Clean == false && len(r.Missed) == 0`) still resets streaks.
			if r.Clean || len(r.Missed) > 0 {
				deflakedStreak++
			}
		} else {
			deflakedStreak = 0
		}
		if !r.Clean && len(r.Missed) == 0 {
			deflakedStreak = 0
		}

		s.Unmapped += len(r.Unmapped)
		if len(r.Unmapped) > 0 {
			s.UnmappedIn++
		}
		full := r.Full || r.Scope == model.TierFull
		if full {
			s.FullRuns++
		}
		if r.Total <= 0 {
			s.UnmeasuredRuns++
			continue
		}
		n := float64(r.Selected)
		if full {
			n = float64(r.Total)
		}
		sel += n
		tot += float64(r.Total)
		shares = append(shares, n/float64(r.Total))
	}
	s.DeflakedCleanStreak = deflakedStreak

	if s.Runs > 0 {
		s.FullShare = float64(s.FullRuns) / float64(s.Runs)
		s.MissRate = float64(len(s.MissedRuns)) / float64(s.Runs)
		s.RegressionMissRate = float64(s.MissedRegressionRuns) / float64(s.Runs)
	}
	if s.Measured = len(shares); s.Measured > 0 {
		s.MeanSelected, s.MeanTotal = sel/float64(s.Measured), tot/float64(s.Measured)
		sum := 0.0
		for _, x := range shares {
			sum += x
		}
		s.MeanShare = sum / float64(s.Measured)
		s.SkippedShare = max(0, 1.0-s.MeanShare)
		slices.Sort(shares)
		if m := len(shares); m%2 == 1 {
			s.MedianShare = shares[m/2]
		} else {
			s.MedianShare = (shares[m/2-1] + shares[m/2]) / 2
		}
	}

	if len(reasonRuns) > 0 && s.Runs > 0 {
		for reason, cnt := range reasonRuns {
			s.TopWideningReasons = append(s.TopWideningReasons, wideningReasonStat{
				Reason: reason,
				Runs:   cnt,
				Share:  float64(cnt) / float64(s.Runs),
				Remedy: wideningRemedy(reason, ""),
			})
		}
		sort.Slice(s.TopWideningReasons, func(i, j int) bool {
			if s.TopWideningReasons[i].Runs != s.TopWideningReasons[j].Runs {
				return s.TopWideningReasons[i].Runs > s.TopWideningReasons[j].Runs
			}
			return s.TopWideningReasons[i].Reason < s.TopWideningReasons[j].Reason
		})
	}
	if len(pathRuns) > 0 {
		for pk, cnt := range pathRuns {
			s.TopWideningPaths = append(s.TopWideningPaths, wideningPathStat{
				Path:   pk.path,
				Reason: pk.reason,
				Tier:   pk.tier,
				Runs:   cnt,
				Remedy: wideningRemedy(pk.reason, pk.path),
			})
		}
		sort.Slice(s.TopWideningPaths, func(i, j int) bool {
			if s.TopWideningPaths[i].Runs != s.TopWideningPaths[j].Runs {
				return s.TopWideningPaths[i].Runs > s.TopWideningPaths[j].Runs
			}
			if s.TopWideningPaths[i].Path != s.TopWideningPaths[j].Path {
				return s.TopWideningPaths[i].Path < s.TopWideningPaths[j].Path
			}
			return s.TopWideningPaths[i].Reason < s.TopWideningPaths[j].Reason
		})
		if len(s.TopWideningPaths) > 15 {
			s.TopWideningPaths = s.TopWideningPaths[:15]
		}
	}
	return s
}

func wideningRemedy(reason, path string) string {
	p := path
	if p == "" {
		p = "<path>"
	}
	switch reason {
	case model.ReasonNoBase:
		return "checkout full git history in CI (`fetch-depth: 0` / `GIT_DEPTH: 0`)"
	case model.ReasonLockChanged:
		return "set `[lockfile] level = \"L2\"` in `bgraph.toml` to narrow lockfile diffs by dependency"
	case model.ReasonGlobalInput:
		return "set `[options] nested_global_inputs = \"subtree\"` or scope via `[[rule]]` in `bgraph.toml`"
	case model.ReasonUnknownFile, model.ReasonUnreferenced:
		return fmt.Sprintf("declare `[[rule]]` for `%s` (`affects = \"none\"` or owning project dirs) in `bgraph.toml`", p)
	case model.ReasonDynamicImport:
		return fmt.Sprintf("declare `[[dynamic]] file = %q` with `loads = [...]` in `bgraph.toml`", p)
	case model.ReasonConfigIsCode, model.ReasonTestConfig:
		return fmt.Sprintf("declare `[[config]] file = %q` or enable `[dynamic_layer]` recording", p)
	case model.ReasonGeneratedOutput:
		return fmt.Sprintf("declare `[[generated]]` for `%s` in `bgraph.toml`", p)
	case model.ReasonManifestChanged:
		return "enable `[dynamic_layer]` recording (`bgraph record`) to narrow manifest-widened selections"
	case model.ReasonUnknownImport, model.ReasonAmbiguousImport:
		return "run `bgraph unresolved` to inspect and scope unresolved imports in `bgraph.toml`"
	case model.ReasonDiffTooLarge:
		return "raise `[options] max_changed` in `bgraph.toml` if large generated diffs are expected"
	default:
		return "enable `[dynamic_layer]` recording (`bgraph record`) or add a scoping `[[rule]]` in `bgraph.toml`"
	}
}

func failedName(f bgraph.FailedTest) string {
	switch {
	case f.File != "":
		return f.File
	case f.Unit != "":
		return f.Unit
	}
	return "(unknown file)"
}

func runAuditSummary(path string, asJSON, markdown bool, gateSpec string, stdout, stderr io.Writer) int {
	gate, err := parseAuditGate(gateSpec)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer f.Close()
	runs, skipped, err := readAuditLog(f)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	s := summarizeAuditLog(runs, skipped)
	s.Gate = evaluateAuditGate(s, gate)

	exitCode := 0
	if s.Gate != nil && !s.Gate.Passed {
		exitCode = exitAuditMissed
	}

	if asJSON {
		if code := printJSON(stdout, stderr, s); code != 0 {
			return code
		}
		return exitCode
	}
	if markdown {
		printAuditSummaryMarkdown(stdout, s)
		return exitCode
	}

	fmt.Fprintf(stdout, "runs: %d\nclean runs: %d\nclean runs in a row: %d\n", s.Runs, s.Clean, s.CleanStreak)
	if s.MissedFlakyRuns > 0 || s.DeflakedCleanStreak != s.CleanStreak {
		fmt.Fprintf(stdout, "3-state breakdown: clean %d, missed_regression %d, missed_flaky %d (deflaked streak: %d)\n",
			s.Clean, s.MissedRegressionRuns, s.MissedFlakyRuns, s.DeflakedCleanStreak)
	}
	if s.Skipped > 0 {
		fmt.Fprintf(stdout, "skipped lines (not audit runs): %d\n", s.Skipped)
	}
	fmt.Fprintf(stdout, "runs with missed failures: %d (miss rate: %.1f%%, regression miss rate: %.1f%%)\n",
		len(s.MissedRuns), 100*s.MissRate, 100*s.RegressionMissRate)
	for _, m := range s.MissedRuns {
		suffix := ""
		if m.Status == bgraph.AuditStatusMissedFlaky {
			suffix = " [missed_flaky]"
		}
		fmt.Fprintf(stdout, "  %s  head %s  %d missed%s\n", m.Time, orDash(m.Head), m.Missed, suffix)
		for i, t := range m.Tests {
			if i == 5 {
				fmt.Fprintf(stdout, "      ... and %d more (use --json)\n", len(m.Tests)-i)
				break
			}
			fmt.Fprintf(stdout, "      %s\n", t)
		}
	}
	fmt.Fprintf(stdout, "unmapped failures: %d (in %d runs)\n", s.Unmapped, s.UnmappedIn)
	fmt.Fprintf(stdout, "full runs: %d (%.0f%%)\n", s.FullRuns, 100*s.FullShare)
	if s.Measured > 0 {
		fmt.Fprintf(stdout, "selected units: mean %.1f of %.1f; share of the suite: mean %.1f%%, median %.1f%% (%d runs); skipped: %.1f%%\n",
			s.MeanSelected, s.MeanTotal, 100*s.MeanShare, 100*s.MedianShare, s.Measured, 100*s.SkippedShare)
	}
	if s.NarrowedUnits > 0 {
		fmt.Fprintf(stdout, "dynamic layer units saved: %d\n", s.NarrowedUnits)
	}
	if s.UnmeasuredRuns > 0 {
		fmt.Fprintf(stdout, "runs without a unit total (older log lines): %d\n", s.UnmeasuredRuns)
	}
	if len(s.TopWideningReasons) > 0 {
		fmt.Fprintln(stdout, "top widening reasons:")
		for i, wr := range s.TopWideningReasons {
			if i == 5 {
				break
			}
			fmt.Fprintf(stdout, "  - %s: %d runs (%.0f%%) — %s\n", wr.Reason, wr.Runs, 100*wr.Share, wr.Remedy)
		}
	}
	if s.Gate != nil {
		verdict := "PASS"
		if !s.Gate.Passed {
			verdict = "FAIL"
		}
		fmt.Fprintf(stdout, "graduation gate (%s): %s\n", s.Gate.Spec, verdict)
		for _, fail := range s.Gate.Failures {
			fmt.Fprintf(stdout, "  - unmet: %s\n", fail)
		}
	}
	return exitCode
}

func printAuditSummaryMarkdown(w io.Writer, s auditSummary) {
	fmt.Fprintln(w, "### bgraph Shadow Audit Summary")
	fmt.Fprintln(w)
	if s.Gate != nil {
		if s.Gate.Passed {
			fmt.Fprintf(w, "**Graduation Gate (`%s`)**: PASS\n\n", s.Gate.Spec)
		} else {
			fmt.Fprintf(w, "**Graduation Gate (`%s`)**: FAIL (%s)\n\n", s.Gate.Spec, strings.Join(s.Gate.Failures, "; "))
		}
	}
	fmt.Fprintln(w, "| Metric | Value |")
	fmt.Fprintln(w, "|---|---:|")
	fmt.Fprintf(w, "| Total Shadow Runs | %d |\n", s.Runs)
	fmt.Fprintf(w, "| Clean Runs (`clean`) | %d (streak: %d) |\n", s.Clean, s.CleanStreak)
	fmt.Fprintf(w, "| Missed Regressions (`missed_regression`) | %d (%.1f%%) |\n", s.MissedRegressionRuns, 100*s.RegressionMissRate)
	fmt.Fprintf(w, "| Missed Flaky Runs (`missed_flaky`) | %d (deflaked streak: %d) |\n", s.MissedFlakyRuns, s.DeflakedCleanStreak)
	fmt.Fprintf(w, "| Full-Suite Runs | %d (%.0f%%) |\n", s.FullRuns, 100*s.FullShare)
	if s.Measured > 0 {
		fmt.Fprintf(w, "| Mean / Median Suite Share | %.1f%% / %.1f%% |\n", 100*s.MeanShare, 100*s.MedianShare)
		fmt.Fprintf(w, "| Mean Tests Skipped | **%.1f%%** (%.1f / %.1f units run) |\n", 100*s.SkippedShare, s.MeanSelected, s.MeanTotal)
	}
	if s.NarrowedUnits > 0 {
		fmt.Fprintf(w, "| Dynamic-Layer Units Saved | %d |\n", s.NarrowedUnits)
	}
	if s.Unmapped > 0 {
		fmt.Fprintf(w, "| Unmapped Failures | %d (in %d runs) |\n", s.Unmapped, s.UnmappedIn)
	}

	if len(s.TopWideningReasons) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "#### Top Widening Reasons & How to Shrink Selection")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "| Reason | Runs | Share | How to Shrink |")
		fmt.Fprintln(w, "|---|---:|---:|---|")
		for i, wr := range s.TopWideningReasons {
			if i == 10 {
				break
			}
			fmt.Fprintf(w, "| `%s` | %d | %.0f%% | %s |\n", wr.Reason, wr.Runs, 100*wr.Share, wr.Remedy)
		}
	}
	if len(s.TopWideningPaths) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "#### Top Widening Paths")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "| Path / Scope | Reason | Tier | Runs |")
		fmt.Fprintln(w, "|---|---|---|---:|")
		for i, wp := range s.TopWideningPaths {
			if i == 10 {
				break
			}
			fmt.Fprintf(w, "| `%s` | `%s` | `%s` | %d |\n", strings.ReplaceAll(wp.Path, "|", "\\|"), wp.Reason, wp.Tier, wp.Runs)
		}
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
