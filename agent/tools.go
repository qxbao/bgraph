// Package agent is bgraph's integration surface for coding agents, independent of any MCP SDK:
//
//   - the tools (affected_tests, test_commands, dependents_of, explain_selection, unresolved_imports, repo_status) as typed Go
//     calls, their JSON schemas and a JSON dispatcher (Tools, Specs, Tools.Call), so a host can serve them from its own MCP
//     server or call them directly;
//   - the guidance an agent reads (Instructions, Block, Skill);
//   - the Claude Code and Codex hook that points at bgraph when an agent runs a whole test suite (IsFullSuiteCommand, Hook);
//   - Install and Uninstall, which write and remove that guidance in a repository.
//
// The package github.com/qxbao/bgraph/mcpserver serves the same tools with the official Go MCP SDK (`bgraph mcp`).
//
// Output is size-bounded: the long lists (changed, tests, dependents, unresolved) are capped at a per-call limit, and
// `compact=true` omits verbose per-item reason/chain arrays while keeping fail-closed sections intact. The fail-closed sections
// (widening, warnings, unresolved) are always present, are never omitted, and are capped far more generously; every cap is
// reported through *_total counts and the truncated flag. Run commands (test_commands) are never truncated: a partial command
// list would silently skip tests.
package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/qxbao/bgraph"
)

const (
	// DefaultLimit caps the long lists of one result unless the call passes `limit`.
	DefaultLimit = 200
	// MaxLimit is the largest accepted `limit`.
	MaxLimit = 5000
	// FailClosedLimit is the minimum cap of the widening / warnings / unresolved sections: they are truncated last.
	FailClosedLimit = 1000
	// textLines bounds the lists inside the human-readable text summary (the structured result carries the rest).
	textLines = 40
	// compactTextLines bounds non-fail-closed preview lists in Text() when compact=true.
	compactTextLines = 15
)

// Tool names.
const (
	ToolAffected     = "affected_tests"
	ToolTestCommands = "test_commands"
	ToolDependents   = "dependents_of"
	ToolExplain      = "explain_selection"
	ToolUnresolved   = "unresolved_imports"
	ToolRepoStatus   = "repo_status"
)

// Instructions is the MCP server instructions text: when to call which tool, and how to read a fail-closed result.
const Instructions = "bgraph selects the tests a code change can affect, and widens the selection instead of guessing (fail-closed). " +
	"Before editing manifests, configs, lockfiles or shared modules, call `impact_preview` to simulate the true fail-closed blast radius, risk tier, widenings and bottleneck hubs without touching disk (`dependents_of` only walks direct file graph nodes). " +
	"After editing code, call `test_commands` (pass `order=\"fail_fast\"` to run previously-failed and 1-hop tests first) and run the commands it returns instead of the whole test suite. " +
	"scope=full means run the whole suite (no narrower command is safe); scope=none means no test is affected. " +
	"To save context tokens on large repos, pass `compact=true`, `text_only=true` (omits duplicate structured JSON) or `budget_tokens` (fair waterFill cap that never cuts fail-closed sections). " +
	"Use `repo_status` to inspect detected ecosystems, bgraph.toml health and dynamic records, and `unresolved_imports` to inspect widening sites with bgraph.toml suggestions. " +
	"Always read the `widening` section: it says why the selection was widened. An unresolved import MAY depend on a file."

// Tools serves the agent tools for one Index. Calls are serialized: the Index drives one long-lived git process.
// Tools does not take ownership of the Index: the caller closes it.
type Tools struct {
	ix *bgraph.Index
	mu sync.Mutex
}

// NewTools returns the tools of ix.
func NewTools(ix *bgraph.Index) *Tools { return &Tools{ix: ix} }

// SelectedTest is a selected test unit in agent tool outputs. In default mode (compact=false) it carries the full reason chains
// and file lists, as bgraph.SelectedTest; in compact mode (compact=true) Files and Reasons are null to reduce token usage.
// RunnerPaths and TestModules are kept in both modes: a runner needs them to target exactly the selected tests.
type SelectedTest struct {
	Unit        string   `json:"unit"`
	Project     string   `json:"project,omitempty"`
	Runner      string   `json:"runner,omitempty"`
	Files       []string `json:"files"`   // null when compact=true
	Reasons     []string `json:"reasons"` // null when compact=true
	Whole       bool     `json:"whole,omitempty"`
	Package     string   `json:"package,omitempty"`
	Config      string   `json:"config,omitempty"`
	BinDir      string   `json:"bin_dir,omitempty"`
	RunnerPaths []string `json:"runner_paths,omitempty"`
	TestModules []string `json:"test_modules,omitempty"`
	Dir         string   `json:"dir,omitempty"`
	Widened     bool     `json:"widened,omitempty"`
	Dynamic     string   `json:"dynamic,omitempty"`
	ClassFilter bool     `json:"class_filter,omitempty"`
	Classes     []string `json:"classes,omitempty"`
}

func toSelectedTests(in []bgraph.SelectedTest, compact bool) []SelectedTest {
	out := make([]SelectedTest, len(in))
	for i, s := range in {
		st := SelectedTest{
			Unit:        s.Unit,
			Project:     s.Project,
			Runner:      s.Runner,
			Whole:       s.Whole,
			Package:     s.Package,
			Config:      s.Config,
			BinDir:      s.BinDir,
			Dir:         s.Dir,
			Widened:     s.Widened,
			Dynamic:     s.Dynamic,
			ClassFilter: s.ClassFilter,
			Classes:     s.Classes,
			RunnerPaths: s.RunnerPaths,
			TestModules: s.TestModules,
		}
		if !compact {
			st.Files = s.Files
			st.Reasons = s.Reasons
		}
		out[i] = st
	}
	return out
}

// Dependent is a file reached by the reverse dependency walk in DependentsOutput, as bgraph.Dependent. When compact=true,
// Chain is null.
type Dependent struct {
	File  string   `json:"file"`
	Test  bool     `json:"test"`
	Chain []string `json:"chain"` // null when compact=true
}

func toDependents(in []bgraph.Dependent, compact bool) []Dependent {
	out := make([]Dependent, len(in))
	for i, d := range in {
		dep := Dependent{File: d.File, Test: d.Test}
		if !compact {
			dep.Chain = d.Chain
		}
		out[i] = dep
	}
	return out
}

// AffectedInput is the input of affected_tests.
type AffectedInput struct {
	Base             string   `json:"base,omitempty" jsonschema:"base ref or commit; default: merge-base of HEAD with origin/HEAD, origin/main, main or master"`
	Head             string   `json:"head,omitempty" jsonschema:"target commit; default: the working tree (staged, unstaged and untracked changes included)"`
	PreviouslyFailed []string `json:"previously_failed,omitempty" jsonschema:"ids of test units that failed in the previous run; they are always re-selected"`
	Exclude          []string `json:"exclude,omitempty" jsonschema:"repo-relative globs of non-test state files to drop from the change set when unreferenced"`
	Order            string   `json:"order,omitempty" jsonschema:"test ordering: alpha (default) or fail_fast (previously_failed and 1-hop RTP_add before widened suites)"`
	Limit            int      `json:"limit,omitempty" jsonschema:"cap for the changed/tests lists (default 200, max 5000)"`
	Dynamic          *bool    `json:"dynamic,omitempty" jsonschema:"narrow widened tests with recorded dependencies (true) or never (false); default: bgraph.toml [dynamic_layer]"`
	ReusePassed      bool     `json:"reuse_passed,omitempty" jsonschema:"elide precise units with a verified passing TASTING verifying-trace cache hit (opt-in, fail-closed)"`
	Compact          bool     `json:"compact,omitempty" jsonschema:"set per-test reasons/files to null to save context tokens; runner_paths, test_modules, scope, widening, warnings and counts are kept"`
	BudgetTokens     int      `json:"budget_tokens,omitempty" jsonschema:"optional soft token budget: fairly trims non-fail-closed lists via waterFill while keeping scope, risk, widening and warnings complete"`
	TextOnly         bool     `json:"text_only,omitempty" jsonschema:"omit duplicate structuredContent JSON on the MCP wire and return concise TextContent only"`
}

func (in AffectedInput) wantsTextOnly() bool { return in.TextOnly }

// AffectedOutput is the structured result of affected_tests.
type AffectedOutput struct {
	Scope             bgraph.Tier           `json:"scope" jsonschema:"none|graph|package|module|full; full means run the whole suite"`
	Risk              bgraph.ImpactRisk     `json:"risk,omitempty" jsonschema:"fail-closed risk tier: UNKNOWN, HIGH, MEDIUM or LOW"`
	Order             string                `json:"order,omitempty"`
	Base              string                `json:"base,omitempty"`
	Head              string                `json:"head,omitempty"`
	Changed           []string              `json:"changed"`
	ChangedTotal      int                   `json:"changed_total"`
	Tests             []SelectedTest        `json:"tests"`
	TestsTotal        int                   `json:"tests_total"`
	Widening          []bgraph.Widening     `json:"widening" jsonschema:"why the scope was widened; always present"`
	WideningTotal     int                   `json:"widening_total"`
	Warnings          []bgraph.Widening     `json:"warnings" jsonschema:"problems that do not change the scope; always present"`
	WarningsTotal     int                   `json:"warnings_total"`
	AlwaysRun         []string              `json:"always_run"`
	Narrowed          []bgraph.NarrowedTest `json:"narrowed" jsonschema:"widened tests removed by the dynamic layer (recorded dependencies); always present"`
	NarrowedTotal     int                   `json:"narrowed_total"`
	CachedPassed      []bgraph.CachedTest   `json:"cached_passed,omitempty" jsonschema:"precise tests elided by the opt-in verifying-trace result cache"`
	CachedPassedTotal int                   `json:"cached_passed_total,omitempty"`
	Notes             []string              `json:"notes"`
	Truncated         bool                  `json:"truncated" jsonschema:"true when any list was cut; see the *_total counts"`
	Limit             int                   `json:"limit"`
	Compact           bool                  `json:"compact,omitempty"`
	BudgetTokens      int                   `json:"budget_tokens,omitempty"`
	textOnly          bool
}

// Affected selects the tests affected by the change between in.Base and in.Head.
func (t *Tools) Affected(ctx context.Context, in AffectedInput) (AffectedOutput, error) {
	if _, ok := bgraph.NormalizeOrder(in.Order); !ok {
		return AffectedOutput{}, fmt.Errorf("invalid order %q (want alpha or fail_fast)", in.Order)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	sel, notes, err := t.selection(ctx, in.Base, in.Head, in.PreviouslyFailed, in.Exclude, in.Dynamic, in.Order, in.ReusePassed)
	if err != nil {
		return AffectedOutput{}, err
	}
	out := affectedOutput(sel, notes, clampLimit(in.Limit), in.Compact)
	out.textOnly = in.TextOnly
	if in.BudgetTokens > 0 {
		fitAffectedBudget(&out, sel.Changed, sel.Tests, sel.Narrowed, sel.CachedPassed, in.Compact, in.BudgetTokens, in.TextOnly)
	}
	return out, nil
}

// selection runs Select the way the CLI does, including the default base; a missing default base is a note, not an error
// (Select then returns scope=full / no_base). Store warnings from ix.Warnings() are surfaced in notes.
func (t *Tools) selection(ctx context.Context, base, head string, failed, exclude []string, dyn *bool, order string, reusePassed bool) (bgraph.Selection, []string, error) {
	notes := []string{}
	if base == "" {
		b, err := t.ix.DefaultBase(ctx)
		if err != nil {
			notes = append(notes, err.Error()+" → treating as no base (running full)")
		}
		base = b
	}
	mode := bgraph.DynamicDefault
	if dyn != nil {
		mode = bgraph.DynamicOff
		if *dyn {
			mode = bgraph.DynamicOn
		}
	}
	sel, err := t.ix.Select(ctx, bgraph.Change{
		Base:             base,
		Head:             head,
		Worktree:         head == "",
		PreviouslyFailed: failed,
		Dynamic:          mode,
		ReusePassed:      reusePassed,
		Exclude:          exclude,
		Order:            order,
	})
	if err != nil {
		return sel, notes, err
	}
	notes = append(notes, sel.Notes...)
	return sel, appendWarnings(notes, t.ix.Warnings()), nil
}

func appendWarnings(notes, warnings []string) []string {
	out := nonNil(notes)
	for _, w := range warnings {
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

func affectedOutput(sel bgraph.Selection, notes []string, limit int, compact bool) AffectedOutput {
	totalUnits := sel.IndexStats["units"]
	share := 0.0
	if sel.Scope == bgraph.TierFull {
		share = 1.0
	} else if totalUnits > 0 {
		share = float64(len(sel.Tests)) / float64(totalUnits)
	}
	risk, _ := bgraph.ComputeImpactRisk(sel.Scope, len(sel.Tests), max(totalUnits, len(sel.Tests)), share, sel.Widening, 0)
	if sel.Scope == bgraph.TierNone && len(sel.Widening) == 0 {
		risk = bgraph.RiskLow
	}
	out := AffectedOutput{Scope: sel.Scope, Risk: risk, Order: sel.Order, Base: sel.Base, Head: sel.Head, Notes: nonNil(notes), Limit: limit, Compact: compact}
	var t1, t2, t3, t4, t5, t6 bool
	out.Changed, out.ChangedTotal, t1 = capList(sel.Changed, limit)
	out.TestsTotal = len(sel.Tests)
	cappedTests, t2 := waterFillSlice(sel.Tests, selectedTestProjectBucket, limit)
	out.Tests = toSelectedTests(cappedTests, compact)
	out.Widening, out.WideningTotal, t3 = capList(sel.Widening, failClosedLimit(limit))
	out.Warnings, out.WarningsTotal, t4 = capList(sel.Warnings, failClosedLimit(limit))
	out.Narrowed, out.NarrowedTotal, t5 = capList(sel.Narrowed, limit)
	if len(sel.CachedPassed) > 0 {
		out.CachedPassed, out.CachedPassedTotal, t6 = capList(sel.CachedPassed, limit)
	}
	out.AlwaysRun = nonNil(sel.AlwaysRun)
	out.Truncated = t1 || t2 || t3 || t4 || t5 || t6
	return out
}

// TestCommandsInput is the input of test_commands.
type TestCommandsInput struct {
	Base             string   `json:"base,omitempty" jsonschema:"base ref or commit; default: merge-base of HEAD with origin/HEAD, origin/main, main or master"`
	Head             string   `json:"head,omitempty" jsonschema:"target commit; default: the working tree (staged, unstaged and untracked changes included)"`
	PreviouslyFailed []string `json:"previously_failed,omitempty" jsonschema:"ids of test units that failed in the previous run; they are always re-selected"`
	Exclude          []string `json:"exclude,omitempty" jsonschema:"repo-relative globs of non-test state files to drop from the change set when unreferenced"`
	Order            string   `json:"order,omitempty" jsonschema:"command and test ordering: alpha (default) or fail_fast (previously_failed and 1-hop RTP_add before widened suites)"`
	Limit            int      `json:"limit,omitempty" jsonschema:"cap for the widening/warnings lists (default 200, max 5000); commands are never truncated"`
	Dynamic          *bool    `json:"dynamic,omitempty" jsonschema:"narrow widened tests with recorded dependencies (true) or never (false); default: bgraph.toml [dynamic_layer]"`
	ReusePassed      bool     `json:"reuse_passed,omitempty" jsonschema:"elide precise units with a verified passing TASTING verifying-trace cache hit (opt-in, fail-closed)"`
	ListDir          string   `json:"list_dir,omitempty" jsonschema:"directory where long runner argument list files (@file / --test-list) may be written; a relative path is placed under bgraph's state directory (never in the working tree), and a directory inside the repository is refused"`
	FullThreshold    float64  `json:"full_threshold,omitempty" jsonschema:"ratio in [0, 1] above which selected/total units switches the plan to scope=full (0 = off)"`
	BuildDir         string   `json:"build_dir,omitempty" jsonschema:"configured CTest or Meson build directory, relative to each project or absolute; default build"`
	BuildConfig      string   `json:"build_config,omitempty" jsonschema:"CMake build configuration for multi-config generators"`
	RustRunner       string   `json:"rust_runner,omitempty" jsonschema:"Rust test runner: auto, cargo or nextest (overrides bgraph.toml [options] rust_runner)"`
	NoRunnerArgs     bool     `json:"no_runner_args,omitempty" jsonschema:"do not apply [runner_args] and [runner_env] from bgraph.toml"`
	TextOnly         bool     `json:"text_only,omitempty" jsonschema:"omit duplicate structuredContent JSON on the MCP wire and return concise TextContent only"`
}

func (in TestCommandsInput) wantsTextOnly() bool { return in.TextOnly }

// CommandLine is one command of a run plan, with the shell line to run it from the repository root.
type CommandLine struct {
	bgraph.Command
	Shell string `json:"shell" jsonschema:"the command as one POSIX shell line, to run from the repository root"`
}

// TestCommandsOutput is the structured result of test_commands.
type TestCommandsOutput struct {
	Scope         bgraph.Tier       `json:"scope" jsonschema:"none|graph|package|module|full; full means run the whole suite (no command is returned)"`
	Order         string            `json:"order,omitempty"`
	Base          string            `json:"base,omitempty"`
	Head          string            `json:"head,omitempty"`
	Commands      []CommandLine     `json:"commands" jsonschema:"run every command, from the repository root; never truncated"`
	TestsTotal    int               `json:"tests_total" jsonschema:"number of selected test units"`
	ChangedTotal  int               `json:"changed_total"`
	Widening      []bgraph.Widening `json:"widening" jsonschema:"why the scope was widened; always present"`
	WideningTotal int               `json:"widening_total"`
	Warnings      []bgraph.Widening `json:"warnings" jsonschema:"problems that do not change the scope; always present"`
	WarningsTotal int               `json:"warnings_total"`
	Notes         []string          `json:"notes" jsonschema:"notes of the selection and of the plan (e.g. why the plan became full)"`
	Truncated     bool              `json:"truncated" jsonschema:"true when the widening or warnings list was cut; see the *_total counts"`
	Limit         int               `json:"limit"`
	textOnly      bool
}

// TestCommands selects the affected tests and turns them into runner commands, as `bgraph command` does. A plan whose scope is
// full has no command: the caller runs its whole suite.
func (t *Tools) TestCommands(ctx context.Context, in TestCommandsInput) (TestCommandsOutput, error) {
	if math.IsNaN(in.FullThreshold) || in.FullThreshold < 0 || in.FullThreshold > 1 {
		return TestCommandsOutput{}, fmt.Errorf("full_threshold must be between 0 and 1 (got %v)", in.FullThreshold)
	}
	if _, ok := bgraph.NormalizeOrder(in.Order); !ok {
		return TestCommandsOutput{}, fmt.Errorf("invalid order %q (want alpha or fail_fast)", in.Order)
	}
	switch in.RustRunner {
	case "", "auto", "cargo", "nextest":
	default:
		return TestCommandsOutput{}, fmt.Errorf("rust_runner must be auto, cargo or nextest (got %q)", in.RustRunner)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	sel, notes, err := t.selection(ctx, in.Base, in.Head, in.PreviouslyFailed, in.Exclude, in.Dynamic, in.Order, in.ReusePassed)
	if err != nil {
		return TestCommandsOutput{}, err
	}
	listDir, err := t.resolveListDir(in.ListDir)
	if err != nil {
		return TestCommandsOutput{}, err
	}
	plan, err := bgraph.Commands(sel, bgraph.CommandOptions{
		ListDir:       listDir,
		FullThreshold: in.FullThreshold,
		BuildDir:      in.BuildDir,
		BuildConfig:   in.BuildConfig,
		NoRunnerArgs:  in.NoRunnerArgs,
		Order:         in.Order,
		RustRunner:    in.RustRunner,
		Root:          t.ix.Root(),
	})
	if err != nil {
		return TestCommandsOutput{}, err
	}
	limit := clampLimit(in.Limit)
	out := TestCommandsOutput{Scope: plan.Scope, Order: sel.Order, Base: sel.Base, Head: sel.Head, Commands: []CommandLine{},
		TestsTotal: len(sel.Tests), ChangedTotal: len(sel.Changed), Notes: append(nonNil(notes), plan.Notes...), Limit: limit, textOnly: in.TextOnly}
	for _, c := range plan.Commands {
		out.Commands = append(out.Commands, CommandLine{Command: c, Shell: bgraph.ShellLine(c)})
	}
	var t1, t2 bool
	out.Widening, out.WideningTotal, t1 = capList(sel.Widening, failClosedLimit(limit))
	out.Warnings, out.WarningsTotal, t2 = capList(sel.Warnings, failClosedLimit(limit))
	out.Truncated = t1 || t2
	return out, nil
}

// resolveListDir places list_dir outside the working tree: list files written inside it would be untracked files, so the
// next selection would count them as changes. A relative dir goes under the index's state directory (lists/), or under a
// per-repository temporary directory for a memory-only index; a dir inside the repository is refused.
func (t *Tools) resolveListDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) {
		clean := filepath.Clean(dir)
		if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.VolumeName(clean) != "" {
			return "", fmt.Errorf("list_dir %q: a relative list_dir must stay inside bgraph's list directory", dir)
		}
		base := t.ix.StateDir()
		if base == "" {
			sum := sha256.Sum256([]byte(t.ix.Root()))
			base = filepath.Join(os.TempDir(), "bgraph-"+hex.EncodeToString(sum[:6]))
		}
		dir = filepath.Join(base, "lists", clean)
	}
	if insideDir(t.ix.Root(), dir) {
		return "", fmt.Errorf("list_dir %s is inside the repository %s: list files there would become changes of the next selection", dir, t.ix.Root())
	}
	return dir, nil
}

// insideDir reports whether p is root or below it, symbolic links of root and of p's nearest existing ancestor resolved.
func insideDir(root, p string) bool {
	if _, ok := relPrefixUnder(root, p); ok {
		return true
	}
	rr, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	existing, rest := filepath.Clean(p), ""
	for {
		if real, err := filepath.EvalSymlinks(existing); err == nil {
			_, ok := relPrefixUnder(rr, filepath.Join(real, rest))
			return ok
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return false
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
}

// DependentsInput is the input of dependents_of.
type DependentsInput struct {
	Files        []string `json:"files" jsonschema:"repo-relative (or absolute) paths of the files to query"`
	Rev          string   `json:"rev,omitempty" jsonschema:"commit to analyze; default: the working tree"`
	Limit        int      `json:"limit,omitempty" jsonschema:"cap for the dependents/tests lists (default 200, max 5000)"`
	Compact      bool     `json:"compact,omitempty" jsonschema:"set chain on dependents and reasons/files on tests to null; runner_paths, test_modules, unresolved imports and counts are kept"`
	BudgetTokens int      `json:"budget_tokens,omitempty" jsonschema:"optional soft token budget: fairly trims dependents/tests across queried files via waterFill while keeping unresolved and missing complete"`
	TextOnly     bool     `json:"text_only,omitempty" jsonschema:"omit duplicate structuredContent JSON on the MCP wire and return concise TextContent only"`
}

func (in DependentsInput) wantsTextOnly() bool { return in.TextOnly }

// DependentsOutput is the structured result of dependents_of.
type DependentsOutput struct {
	Files           []string                  `json:"files" jsonschema:"normalized queried files"`
	Risk            bgraph.ImpactRisk         `json:"risk,omitempty" jsonschema:"fail-closed graph risk: UNKNOWN when unresolved>0 or missing>0, else HIGH/MEDIUM/LOW"`
	Missing         []string                  `json:"missing" jsonschema:"queried files that are not nodes of the graph (they may still be used outside it)"`
	Dependents      []Dependent               `json:"dependents" jsonschema:"tests first, then by path; each with its dependency chain unless compact=true"`
	DependentsTotal int                       `json:"dependents_total"`
	Tests           []SelectedTest            `json:"tests"`
	TestsTotal      int                       `json:"tests_total"`
	Unresolved      []bgraph.UnresolvedImport `json:"unresolved" jsonschema:"unresolved imports in scope of a queried file: they MAY also depend on it; always present"`
	UnresolvedTotal int                       `json:"unresolved_total"`
	Notes           []string                  `json:"notes"`
	Truncated       bool                      `json:"truncated"`
	Limit           int                       `json:"limit"`
	Compact         bool                      `json:"compact,omitempty"`
	BudgetTokens    int                       `json:"budget_tokens,omitempty"`
	textOnly        bool
}

// Dependents lists the files that depend (transitively) on in.Files.
func (t *Tools) Dependents(ctx context.Context, in DependentsInput) (DependentsOutput, error) {
	if len(in.Files) == 0 {
		return DependentsOutput{}, fmt.Errorf("files must not be empty")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	res, err := t.ix.Dependents(ctx, bgraph.DependentsQuery{Files: in.Files, Rev: in.Rev})
	if err != nil {
		return DependentsOutput{}, err
	}
	limit := clampLimit(in.Limit)
	risk := bgraph.RiskLow
	switch {
	case len(res.Unresolved) > 0 || len(res.Missing) > 0:
		risk = bgraph.RiskUnknown
	case len(res.Tests) >= 25:
		risk = bgraph.RiskHigh
	case len(res.Tests) > 3:
		risk = bgraph.RiskMedium
	}
	out := DependentsOutput{
		Files:    nonNil(res.Files),
		Risk:     risk,
		Missing:  nonNil(res.Missing),
		Notes:    appendWarnings(nil, t.ix.Warnings()),
		Limit:    limit,
		Compact:  in.Compact,
		textOnly: in.TextOnly,
	}
	var t1, t2, t3 bool
	out.DependentsTotal = len(res.Dependents)
	cappedDeps, t1 := waterFillSlice(res.Dependents, dependentSeedBucket, limit)
	out.Dependents = toDependents(cappedDeps, in.Compact)
	out.TestsTotal = len(res.Tests)
	cappedTests, t2 := waterFillSlice(res.Tests, selectedTestProjectBucket, limit)
	out.Tests = toSelectedTests(cappedTests, in.Compact)
	out.Unresolved, out.UnresolvedTotal, t3 = capList(res.Unresolved, failClosedLimit(limit))
	out.Truncated = t1 || t2 || t3
	if in.BudgetTokens > 0 {
		fitDependentsBudget(&out, res.Dependents, res.Tests, in.Compact, in.BudgetTokens, in.TextOnly)
	}
	return out, nil
}

// ExplainInput is the input of explain_selection.
type ExplainInput struct {
	Target           string   `json:"target" jsonschema:"a test unit id or a file path"`
	Base             string   `json:"base,omitempty" jsonschema:"base ref or commit; default: merge-base with the default branch"`
	Head             string   `json:"head,omitempty" jsonschema:"target commit; default: the working tree"`
	PreviouslyFailed []string `json:"previously_failed,omitempty" jsonschema:"ids of test units that failed in the previous run; they are always re-selected"`
	Exclude          []string `json:"exclude,omitempty" jsonschema:"repo-relative globs of non-test state files to drop from the change set when unreferenced"`
	Limit            int      `json:"limit,omitempty" jsonschema:"cap for the explanation lines (default 200, max 5000)"`
	// Dynamic: see AffectedInput.Dynamic.
	Dynamic     *bool `json:"dynamic,omitempty" jsonschema:"narrow widened tests with recorded dependencies (true) or never (false); default: bgraph.toml [dynamic_layer]"`
	ReusePassed bool  `json:"reuse_passed,omitempty" jsonschema:"elide precise units with a verified passing TASTING verifying-trace cache hit (opt-in, fail-closed)"`
	TextOnly    bool  `json:"text_only,omitempty" jsonschema:"omit duplicate structuredContent JSON on the MCP wire and return concise TextContent only"`
}

func (in ExplainInput) wantsTextOnly() bool { return in.TextOnly }

// ExplainOutput is the structured result of explain_selection.
type ExplainOutput struct {
	Target            string                `json:"target"`
	Scope             bgraph.Tier           `json:"scope"`
	Lines             []string              `json:"lines" jsonschema:"the explanation, one line per element"`
	LinesTotal        int                   `json:"lines_total"`
	Widening          []bgraph.Widening     `json:"widening" jsonschema:"always present"`
	WideningTotal     int                   `json:"widening_total"`
	Warnings          []bgraph.Widening     `json:"warnings" jsonschema:"always present"`
	WarningsTotal     int                   `json:"warnings_total"`
	Narrowed          []bgraph.NarrowedTest `json:"narrowed" jsonschema:"widened tests removed by the dynamic layer (recorded dependencies); always present"`
	NarrowedTotal     int                   `json:"narrowed_total"`
	CachedPassed      []bgraph.CachedTest   `json:"cached_passed,omitempty" jsonschema:"precise tests elided by the opt-in verifying-trace result cache"`
	CachedPassedTotal int                   `json:"cached_passed_total,omitempty"`
	Notes             []string              `json:"notes"`
	Truncated         bool                  `json:"truncated"`
	Limit             int                   `json:"limit"`
	textOnly          bool
}

// Explain explains why a test unit is selected, or where a changed file leads.
func (t *Tools) Explain(ctx context.Context, in ExplainInput) (ExplainOutput, error) {
	if strings.TrimSpace(in.Target) == "" {
		return ExplainOutput{}, fmt.Errorf("target must not be empty")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	sel, notes, err := t.selection(ctx, in.Base, in.Head, in.PreviouslyFailed, in.Exclude, in.Dynamic, "", in.ReusePassed)
	if err != nil {
		return ExplainOutput{}, err
	}
	limit := clampLimit(in.Limit)
	out := ExplainOutput{Target: in.Target, Scope: sel.Scope, Notes: nonNil(notes), Limit: limit, textOnly: in.TextOnly}
	var t1, t2, t3, t4, t5 bool
	out.Lines, out.LinesTotal, t1 = capList(bgraph.Explain(sel, in.Target), limit)
	out.Widening, out.WideningTotal, t2 = capList(sel.Widening, failClosedLimit(limit))
	out.Warnings, out.WarningsTotal, t3 = capList(sel.Warnings, failClosedLimit(limit))
	out.Narrowed, out.NarrowedTotal, t4 = capList(sel.Narrowed, limit)
	if len(sel.CachedPassed) > 0 {
		out.CachedPassed, out.CachedPassedTotal, t5 = capList(sel.CachedPassed, limit)
	}
	out.Truncated = t1 || t2 || t3 || t4 || t5
	return out, nil
}

// UnresolvedInput is the input of unresolved_imports.
type UnresolvedInput struct {
	Rev        string `json:"rev,omitempty" jsonschema:"commit or ref to analyze; default: the working tree"`
	Class      string `json:"class,omitempty" jsonschema:"filter by class: unknown|dynamic|ambiguous|uncertain_scan"`
	PathPrefix string `json:"path_prefix,omitempty" jsonschema:"only unresolved imports whose file starts with this repo-relative path or directory prefix"`
	Limit      int    `json:"limit,omitempty" jsonschema:"cap for the unresolved list (default 200, max 5000)"`
	TextOnly   bool   `json:"text_only,omitempty" jsonschema:"omit duplicate structuredContent JSON on the MCP wire and return concise TextContent only"`
}

func (in UnresolvedInput) wantsTextOnly() bool { return in.TextOnly }

// UnresolvedEntry is one unresolved import paired with a bgraph.toml declaration suggestion.
type UnresolvedEntry struct {
	bgraph.UnresolvedImport
	Suggest string `json:"suggest,omitempty" jsonschema:"suggested bgraph.toml [[rule]], [[config]] or [[dynamic]] declaration"`
}

// UnresolvedOutput is the structured result of unresolved_imports.
type UnresolvedOutput struct {
	Rev             string            `json:"rev,omitempty" jsonschema:"resolved commit OID when rev was set; omitted for the working tree"`
	Unresolved      []UnresolvedEntry `json:"unresolved"`
	UnresolvedTotal int               `json:"unresolved_total"`
	ByClass         map[string]int    `json:"by_class" jsonschema:"counts by class over all matching unresolved imports before limit truncation"`
	Notes           []string          `json:"notes"`
	Truncated       bool              `json:"truncated"`
	Limit           int               `json:"limit"`
	textOnly        bool
}

// Unresolved lists unresolved imports in the working tree (or at in.Rev) with bgraph.toml suggestions.
func (t *Tools) Unresolved(ctx context.Context, in UnresolvedInput) (UnresolvedOutput, error) {
	switch in.Class {
	case "", "unknown", "dynamic", "ambiguous", "uncertain_scan":
	default:
		return UnresolvedOutput{}, fmt.Errorf("invalid class %q (want unknown, dynamic, ambiguous or uncertain_scan)", in.Class)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	prefix, err := t.normalizePrefix(in.PathPrefix)
	if err != nil {
		return UnresolvedOutput{}, err
	}
	rev, raw, err := t.ix.UnresolvedAt(ctx, in.Rev)
	if err != nil {
		return UnresolvedOutput{}, err
	}
	byClass := map[string]int{}
	filtered := make([]UnresolvedEntry, 0, len(raw))
	for _, u := range raw {
		if in.Class != "" && string(u.Class) != in.Class {
			continue
		}
		if prefix != "" && !matchesPathPrefix(u.File, prefix) {
			continue
		}
		byClass[string(u.Class)]++
		filtered = append(filtered, UnresolvedEntry{
			UnresolvedImport: u,
			Suggest:          bgraph.SuggestRule(u),
		})
	}
	limit := clampLimit(in.Limit)
	out := UnresolvedOutput{
		Rev:      rev,
		ByClass:  byClass,
		Notes:    appendWarnings(nil, t.ix.Warnings()),
		Limit:    limit,
		textOnly: in.TextOnly,
	}
	out.Unresolved, out.UnresolvedTotal, out.Truncated = capList(filtered, limit)
	return out, nil
}

func matchesPathPrefix(file, prefix string) bool {
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(file, prefix)
	}
	return file == prefix || strings.HasPrefix(file, prefix+"/")
}

func (t *Tools) normalizePrefix(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	hadTrailingSlash := strings.HasSuffix(s, "/") || strings.HasSuffix(s, "\\")
	if filepath.IsAbs(s) {
		rel, ok := relPrefixUnder(t.ix.Root(), s)
		if !ok {
			if rootReal, err := filepath.EvalSymlinks(t.ix.Root()); err == nil {
				if targetReal, err := filepath.EvalSymlinks(s); err == nil {
					rel, ok = relPrefixUnder(rootReal, targetReal)
				}
			}
		}
		if !ok {
			return "", fmt.Errorf("path_prefix %q lies outside repository root %s", raw, t.ix.Root())
		}
		s = rel
	} else {
		s = strings.ReplaceAll(s, "\\", "/")
		// A rooted but not absolute path (`/src`, `\src` on Windows) means the repository root, not the drive root.
		s = strings.TrimLeft(s, "/")
		for strings.HasPrefix(s, "./") {
			s = strings.TrimPrefix(s, "./")
		}
	}
	clean := path.Clean(s)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path_prefix %q leaves the repository", raw)
	}
	if clean == "." {
		return "", nil
	}
	if hadTrailingSlash {
		return clean + "/", nil
	}
	return clean, nil
}

func relPrefixUnder(root, target string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// RepoStatusInput is the input of repo_status.
type RepoStatusInput struct {
	Eco      string `json:"eco,omitempty" jsonschema:"optional ecosystem filter (node|rust|python|dotnet|jvm|go|php|ruby|swift|cpp|dart|zig|elixir)"`
	TextOnly bool   `json:"text_only,omitempty" jsonschema:"omit duplicate structuredContent JSON on the MCP wire and return concise TextContent only"`
}

func (in RepoStatusInput) wantsTextOnly() bool { return in.TextOnly }

// RepoStatusOutput is the structured result of repo_status.
type RepoStatusOutput struct {
	bgraph.RepoStatus
	Notes []string `json:"notes"`
}

// RepoStatus reports repository configuration, index statistics, detected ecosystems/runners, cache warnings and dynamic stores.
func (t *Tools) RepoStatus(ctx context.Context, in RepoStatusInput) (RepoStatusOutput, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.ix.RepoStatusFor(ctx, strings.TrimSpace(in.Eco))
	if err != nil {
		return RepoStatusOutput{}, err
	}
	return RepoStatusOutput{RepoStatus: st, Notes: appendWarnings(nil, st.Warnings)}, nil
}

// Result is the answer of Tools.Call: the structured output (one of the *Output types), its text summary,
// and whether the caller requested omitting duplicate structured JSON on the MCP wire (TextOnly).
type Result struct {
	Structured any
	Text       string
	TextOnly   bool
}

// Call decodes args (a JSON object; empty means {}) into the input of the tool name, runs it and returns its result. Unknown
// fields are rejected, as the input schemas forbid them. It lets a host serve the tools from its own MCP server.
func (t *Tools) Call(ctx context.Context, name string, args json.RawMessage) (Result, error) {
	switch name {
	case ToolAffected:
		return call(ctx, args, t.Affected)
	case ToolTestCommands:
		return call(ctx, args, t.TestCommands)
	case ToolDependents:
		return call(ctx, args, t.Dependents)
	case ToolExplain:
		return call(ctx, args, t.Explain)
	case ToolUnresolved:
		return call(ctx, args, t.Unresolved)
	case ToolRepoStatus:
		return call(ctx, args, t.RepoStatus)
	case ToolImpactPreview:
		return call(ctx, args, t.ImpactPreview)
	}
	return Result{}, fmt.Errorf("unknown tool %q", name)
}

// texter is implemented by every *Output type.
type texter interface{ Text() string }

type textOnlyRequester interface{ wantsTextOnly() bool }

func call[In any, Out texter](ctx context.Context, args json.RawMessage, f func(context.Context, In) (Out, error)) (Result, error) {
	var in In
	if len(bytes.TrimSpace(args)) > 0 && !bytes.Equal(bytes.TrimSpace(args), []byte("null")) {
		coerced := coerceToolArgs(args)
		dec := json.NewDecoder(bytes.NewReader(coerced))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return Result{}, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	out, err := f(ctx, in)
	if err != nil {
		return Result{}, err
	}
	textOnly := false
	if req, ok := any(in).(textOnlyRequester); ok {
		textOnly = req.wantsTextOnly()
	}
	return Result{Structured: out, Text: out.Text(), TextOnly: textOnly}, nil
}

func clampLimit(n int) int {
	switch {
	case n <= 0:
		return DefaultLimit
	case n > MaxLimit:
		return MaxLimit
	}
	return n
}

func failClosedLimit(limit int) int { return max(limit, FailClosedLimit) }

// capList returns at most n elements of s (never nil), the total count and whether it was cut.
func capList[T any](s []T, n int) ([]T, int, bool) {
	if len(s) > n {
		return append([]T{}, s[:n]...), len(s), true
	}
	return append([]T{}, s...), len(s), false
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
