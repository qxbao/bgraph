package bgraph

import (
	"strings"

	"github.com/qxbao/bgraph/internal/explain"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/runner"
)

// Run plans: the runner commands for a Selection, as `bgraph command --json` prints them.
type (
	// Plan is the run plan: the scope and one Command per runner invocation (none for scope none and full).
	Plan = runner.Plan
	// Command is one test-run command: Argv to run in Project (relative to the repository root) with Env added to the
	// caller's environment; ListFile, Batch/Batches and Note as documented in docs/cli.md (`command`).
	Command = runner.Command
	// CommandOptions configures Commands: ListDir (where list files are written; "" passes arguments directly),
	// MaxArgChars (default 8000), FullThreshold (0 = off; a selected/total unit ratio above it makes the plan full),
	// NoRunnerArgs (true omits [runner_args] and [runner_env]), ShardIndex/ShardTotal, StripCoverage,
	// RustRunner ("auto"|"cargo"|"nextest"), PythonLauncher ("python"|"uv"|"poetry"), and the native runner
	// options BuildDir and BuildConfig.
	CommandOptions = runner.Options
	// ShardInfo describes a single CI shard in Plan.Shard.
	ShardInfo = runner.ShardInfo
	// MatrixPlan is the dynamic CI shard matrix produced by Matrix (bgraph command --matrix-json).
	MatrixPlan = runner.MatrixPlan
	// MatrixShard is one active shard entry in MatrixPlan.Include.
	MatrixShard = runner.MatrixShard
	// MatrixOptions configures Matrix.
	MatrixOptions = runner.MatrixOptions
)

// Commands builds the run plan of sel. A plan whose Scope is TierFull has no commands: the caller runs its full suite.
func Commands(sel Selection, opt CommandOptions) (Plan, error) {
	plan, err := runner.Commands(sel, opt)
	if err != nil {
		return Plan{}, err
	}
	for i := range plan.Commands {
		plan.Commands[i].Shell = ShellLine(plan.Commands[i])
	}
	return plan, nil
}

// Matrix builds a dynamic LPT shard matrix for sel, collapsing empty shards.
func Matrix(sel Selection, opt MatrixOptions) (MatrixPlan, error) {
	return runner.BuildMatrix(sel, opt)
}

// Explain explains target (a test unit or a file path) against sel, one line per element, as `bgraph explain` prints it.
func Explain(sel Selection, target string) []string { return explain.Lines(sel, target) }

// Test ordering modes (Change.Order, CommandOptions.Order, ImpactOptions.Order, bgraph.toml [options] order).
const (
	OrderAlpha    = rules.OrderAlpha
	OrderFailFast = rules.OrderFailFast
)

// NormalizeOrder validates and canonicalizes a test ordering mode ("", "alpha", "fail-fast", or "fail_fast").
func NormalizeOrder(s string) (string, bool) { return rules.NormalizeOrder(s) }

// Scope tiers, narrowest first (Selection.Scope, Widening.Tier).
const (
	TierNone    = model.TierNone    // no test is affected
	TierGraph   = model.TierGraph   // the selection is provable from the graph
	TierPackage = model.TierPackage // widened to a directory, package or Cargo target
	TierModule  = model.TierModule  // widened to a project (package.json, crate, Maven module, .NET project, Go module)
	TierFull    = model.TierFull    // run everything
)

// Widening reasons (Widening.Reason; stable machine-readable codes, see docs/architecture.md, "Widening reasons").
const (
	ReasonUnknownImport   = model.ReasonUnknownImport
	ReasonDynamicImport   = model.ReasonDynamicImport
	ReasonAmbiguousImport = model.ReasonAmbiguousImport
	ReasonUncertainScan   = model.ReasonUncertainScan
	ReasonConfigIsCode    = model.ReasonConfigIsCode
	ReasonManifestChanged = model.ReasonManifestChanged
	ReasonTestConfig      = model.ReasonTestConfig
	ReasonLockChanged     = model.ReasonLockChanged
	ReasonGlobalInput     = model.ReasonGlobalInput
	ReasonNoBase          = model.ReasonNoBase
	ReasonDiffTooLarge    = model.ReasonDiffTooLarge
	ReasonCaseMismatch    = model.ReasonCaseMismatch
	ReasonUserRule        = model.ReasonUserRule
	ReasonUnknownFile     = model.ReasonUnknownFile
	ReasonUnreferenced    = model.ReasonUnreferenced
	ReasonUnsupported     = model.ReasonUnsupported
	ReasonGeneratedOutput = model.ReasonGeneratedOutput
	ReasonFrameworkMagic  = model.ReasonFrameworkMagic
	ReasonSymlinkOutside  = model.ReasonSymlinkOutside
	ReasonSubmodule       = model.ReasonSubmodule
	ReasonInternalError   = model.ReasonInternalError
	ReasonRuleRejected    = model.ReasonRuleRejected   // warnings only
	ReasonDynamicSkipped  = model.ReasonDynamicSkipped // warnings only
)

// ShellLine renders c as one POSIX shell line to run from the repository root.
// A subshell keeps project directory changes local to each command.
func ShellLine(c Command) string {
	q := make([]string, len(c.Argv))
	for i, a := range c.Argv {
		q[i] = shellQuote(a)
	}
	line := strings.Join(q, " ")
	var envPrefix []string
	var nonIdentEnv []string
	for _, entry := range c.Env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if isShellVarName(k) {
			envPrefix = append(envPrefix, k+"="+shellQuote(v))
		} else {
			nonIdentEnv = append(nonIdentEnv, shellQuote(entry))
		}
	}
	if len(nonIdentEnv) > 0 {
		line = "env " + strings.Join(nonIdentEnv, " ") + " " + line
	}
	if len(envPrefix) > 0 {
		line = strings.Join(envPrefix, " ") + " " + line
	}
	if c.Project != "." && c.Project != "" {
		line = "(cd " + shellQuote(c.Project) + " && " + line + ")"
	}
	return line
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=@+,", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isShellVarName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}
