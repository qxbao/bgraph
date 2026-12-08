// Command bgraph is the CLI that selects affected tests (docs/cli.md).
//
// Exit codes: 0 success, 1 tool error, 2 usage error.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/explain"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/runner"
)

// version is set at release time (-ldflags "-X main.version=..."); see buildVersion for other builds.
var version = "dev"

// buildVersion returns the release version, else the module version recorded by `go install module@version`, else "dev".
func buildVersion() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return strings.TrimPrefix(bi.Main.Version, "v")
	}
	return version
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `bgraph - select affected tests from the file-level import graph (fail-closed)

Usage:
  bgraph affected   [--root DIR] [--state-dir DIR] [--base REF] [--head REF] [--order alpha|fail-fast] [--json] [--failed ID,...] [--skip-noop] [--dynamic[=false]] [--reuse-passed] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env]
  bgraph explain    [--root DIR] [--state-dir DIR] [--base REF] [--head REF] [--failed ID,...] [--json] [--skip-noop] [--dynamic[=false]] [--reuse-passed] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env] <test|file>
  bgraph unresolved [--root DIR] [--state-dir DIR] [--rev REF] [--class unknown|dynamic|ambiguous|uncertain_scan] [--json]
  bgraph command    [--root DIR] [--state-dir DIR] [--base REF] [--head REF] [--order alpha|fail-fast] [--failed ID,...] [--full-threshold RATIO] [--list-dir DIR] [--build-dir DIR] [--build-config NAME] [--rust-runner auto|cargo|nextest] [--no-runner-args] [--strip-coverage[=false]] [--shard I/N | --matrix-json [--max-shards K] [--min-units-per-shard M]] [--json] [--skip-noop] [--dynamic[=false]] [--reuse-passed] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env]
  bgraph impact     [--root DIR] [--state-dir DIR] [--rev REF] [--status M|A|D] [--order alpha|fail-fast] [--json] [--dynamic[=false]] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env] <file> [<file> ...]
  bgraph dependents [--root DIR] [--state-dir DIR] [--rev REF] [--json] <file> [<file> ...]
  bgraph index      [--root DIR] [--state-dir DIR] [--rev REF] [--json]
  bgraph mcp        [--root DIR] [--state-dir DIR] [--remote[=ADDR]] [--local-fallback] [--text-only] [--ops-log FILE] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env]  (MCP server on stdio)
  bgraph serve      [--root DIR] [--state-dir DIR] [--addr ADDR] [--idle D] [--status|--stop] [--json] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env]
  bgraph agent install   [--root DIR] [--target auto|claude|agents|claude,agents] [--skill] [--hook] [--mcp[=auto|all|claude,cursor,vscode,codex]] [--mcp-target auto|all|claude,cursor,vscode,codex] [--json]
  bgraph agent uninstall [--root DIR] [--json]
  bgraph agent hook      (PostToolUse hook of Claude Code and Codex, reads stdin)
  bgraph audit      --results FILE [--results FILE ...] [--format auto|junit|trx|jest-json|playwright-json|go-json] [--root DIR] [--state-dir DIR] [--base REF] [--head REF] [--failed ID,...] [--json] [--log FILE] [--strict] [--record-results] [--skip-noop] [--dynamic[=false]] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env]
  bgraph audit      --summary --log FILE [--json | --markdown] [--gate SPEC]
  bgraph record     [--root DIR] [--state-dir DIR] [--eco python|node|jvm|dotnet|ruby|php|go|rust|dart|elixir] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env] [--units GLOB] [--shard I/N] [--jobs N] [--timeout D] [--allow-dirty] [--resume] [--out FILE] [--build-args ARGS] [--keep-logs] [--quiet] [--json]
  bgraph dynamic import [--root DIR] [--state-dir DIR] FILE
  bgraph dynamic merge  -o OUT [--json] FILE [FILE ...]
  bgraph dynamic status [--root DIR] [--state-dir DIR] [--eco python|node|jvm|dotnet|ruby|php|go|rust|dart|elixir] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env] [--json]
  bgraph update     [--check] [--version VERSION] [--force]
  bgraph doctor     [--root DIR] [--state-dir DIR] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env] [--json]
  bgraph init       [--root DIR] [--state-dir DIR] [--write] [--force] [--agent] [--json]
  bgraph version | --version | help
`

// run is the testable entry point: it returns the exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, "bgraph", buildVersion())
		return 0
	case "mcp":
		return runMCP(rest, stderr)
	case "serve":
		return runServe(rest, stdout, stderr)
	case "audit":
		return runAudit(rest, stdout, stderr)
	case "record":
		return runRecord(rest, stdout, stderr)
	case "dynamic":
		return runDynamic(rest, stdout, stderr)
	case "agent":
		return runAgent(rest, os.Stdin, stdout, stderr)
	case "update":
		return runUpdate(rest, stdout, stderr)
	case "doctor":
		return runDoctor(rest, stdout, stderr)
	case "impact":
		return runImpact(rest, stdout, stderr)
	case "init":
		return runInit(rest, stdout, stderr)
	case "affected", "explain", "unresolved", "command", "dependents", "index":
	default:
		fmt.Fprintf(stderr, "invalid command: %q\n\n%s", cmd, usage)
		return 2
	}

	fs := flag.NewFlagSet("bgraph "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "directory inside the repo")
	stateDir := fs.String("state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
	var base, head, rev, failed, class, order, listDir, buildDir, buildConfig, rustRunner, shardSpec, python, nodeExe, rubyExe, phpExe, goExe, cargoExe, dartExe, flutterExe, elixirExe string
	var fullThreshold float64
	var asJSON, noRunnerArgs, matrixJSON, reusePassed bool
	var maxShards, minUnitsPerShard int
	var stripCov triBoolFlag
	var dyn dynamicFlag
	var trust, skipNoop bool
	switch cmd {
	case "affected", "explain", "command":
		dyn.register(fs)
		fs.BoolVar(&skipNoop, "skip-noop", false, "skip provably comment/formatting-only edits (as bgraph.toml [precision] semantic_noop = true)")
		fs.BoolVar(&reusePassed, "reuse-passed", false, "elide precise units with verified passing TASTING verifying-trace cache hits (opt-in, fail-closed)")
		fs.StringVar(&python, "python", "", "interpreter of the dynamic layer (overrides bgraph.toml [dynamic_layer] python)")
		fs.StringVar(&nodeExe, "node", "", "node executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] node)")
		fs.StringVar(&rubyExe, "ruby", "", "ruby executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] ruby)")
		fs.StringVar(&phpExe, "php", "", "php executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] php)")
		fs.StringVar(&goExe, "go", "", "go command of the dynamic layer (overrides bgraph.toml [dynamic_layer] go)")
		fs.StringVar(&cargoExe, "cargo", "", "cargo command of the dynamic layer (overrides bgraph.toml [dynamic_layer] cargo)")
		fs.StringVar(&dartExe, "dart", "", "dart executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] dart)")
		fs.StringVar(&flutterExe, "flutter", "", "flutter executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] flutter)")
		fs.StringVar(&elixirExe, "elixir", "", "elixir executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] elixir)")
		fs.BoolVar(&trust, "trust-native-env", false, "as bgraph.toml [dynamic_layer] trust_native_env = true")
	}
	switch cmd {
	case "affected":
		fs.StringVar(&base, "base", "", "base ref (default: merge-base with origin/HEAD, origin/main, main, master)")
		fs.StringVar(&head, "head", "", "target commit (default: working tree)")
		fs.StringVar(&failed, "failed", "", "ids of test units that failed in the previous run, comma-separated")
		fs.StringVar(&order, "order", "", "test ordering mode: alpha or fail-fast (default: bgraph.toml [options] order or alpha)")
		fs.BoolVar(&asJSON, "json", false, "in JSON")
	case "explain":
		fs.StringVar(&base, "base", "", "base ref (default: merge-base with origin/HEAD, origin/main, main, master)")
		fs.StringVar(&head, "head", "", "target commit (default: working tree)")
		fs.StringVar(&failed, "failed", "", "ids of test units that failed in the previous run, comma-separated")
		fs.BoolVar(&asJSON, "json", false, "in JSON")
	case "unresolved":
		fs.StringVar(&rev, "rev", "", "commit to analyze (default: working tree)")
		fs.StringVar(&class, "class", "", "filter by class: unknown|dynamic|ambiguous|uncertain_scan")
		fs.BoolVar(&asJSON, "json", false, "in JSON")
	case "index":
		fs.StringVar(&rev, "rev", "", "commit to analyze (default: working tree)")
		fs.BoolVar(&asJSON, "json", false, "in JSON")
	case "dependents":
		fs.StringVar(&rev, "rev", "", "commit to analyze (default: working tree)")
		fs.BoolVar(&asJSON, "json", false, "in JSON")
	case "command":
		fs.StringVar(&base, "base", "", "base ref (default: merge-base with origin/HEAD, origin/main, main, master)")
		fs.StringVar(&head, "head", "", "target commit (default: working tree)")
		fs.StringVar(&failed, "failed", "", "ids of test units that failed in the previous run, comma-separated")
		fs.StringVar(&order, "order", "", "test ordering mode: alpha or fail-fast (default: bgraph.toml [options] order or alpha)")
		fs.Float64Var(&fullThreshold, "full-threshold", 0, "selected/total unit ratio (0..1) above which the plan falls back to the full suite (0 = off)")
		fs.StringVar(&listDir, "list-dir", "", "directory to write the list file to")
		fs.StringVar(&buildDir, "build-dir", "", "configured CTest or Meson build directory (default: build relative to each project)")
		fs.StringVar(&buildConfig, "build-config", "", "CMake build configuration for multi-config generators")
		fs.StringVar(&rustRunner, "rust-runner", "", "Rust test runner: auto, cargo or nextest (overrides bgraph.toml [options] rust_runner)")
		fs.BoolVar(&noRunnerArgs, "no-runner-args", false, "do not apply [runner_args] and [runner_env] from bgraph.toml")
		stripCov.register(fs, "strip-coverage", "disable repo-wide coverage gates (--no-cov, --coverage=false) on narrowed non-full plans; =false overrides bgraph.toml")
		fs.StringVar(&shardSpec, "shard", "", "1-indexed CI shard I/N (e.g. 1/4), partitioned via timing-aware LPT")
		fs.BoolVar(&matrixJSON, "matrix-json", false, "output dynamic CI shard matrix JSON (collapsing empty shards)")
		fs.IntVar(&maxShards, "max-shards", runner.DefaultMaxShards, "maximum active shards emitted by --matrix-json")
		fs.IntVar(&minUnitsPerShard, "min-units-per-shard", 1, "minimum selected test units per shard for --matrix-json")
		fs.BoolVar(&asJSON, "json", false, "in JSON")
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	switch cmd {
	case "explain":
		if fs.NArg() != 1 {
			fmt.Fprintln(stderr, "explain needs exactly one argument: <test|file>")
			return 2
		}
	case "dependents":
		if fs.NArg() == 0 {
			fmt.Fprintln(stderr, "dependents needs at least one argument: <file>...")
			return 2
		}
	default:
		if fs.NArg() != 0 {
			fmt.Fprintf(stderr, "%s: extra arguments: %v\n", cmd, fs.Args())
			return 2
		}
	}
	if cmd == "unresolved" && class != "" && !slices.Contains([]string{"unknown", "dynamic", "ambiguous", "uncertain_scan"}, class) {
		fmt.Fprintf(stderr, "invalid --class: %q\n", class)
		return 2
	}
	if (cmd == "affected" || cmd == "command") && order != "" {
		if _, ok := rules.NormalizeOrder(order); !ok {
			fmt.Fprintf(stderr, "invalid --order: %q (want alpha or fail-fast)\n", order)
			return 2
		}
	}
	var shardIdx, shardTot int
	if cmd == "command" {
		if math.IsNaN(fullThreshold) || fullThreshold < 0 || fullThreshold > 1 {
			fmt.Fprintf(stderr, "invalid --full-threshold: %v (want 0..1)\n", fullThreshold)
			return 2
		}
		var ok bool
		shardIdx, shardTot, ok = validateCommandShardFlags(shardSpec, matrixJSON, maxShards, minUnitsPerShard, stderr)
		if !ok {
			return 2
		}
	}
	if cmd == "command" && rustRunner != "" && !slices.Contains([]string{rules.RustRunnerAuto, rules.RustRunnerCargo, rules.RustRunnerNextest}, rustRunner) {
		fmt.Fprintf(stderr, "invalid --rust-runner: %q (want auto, cargo or nextest)\n", rustRunner)
		return 2
	}

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, *root, bgraph.Options{StateDir: *stateDir, OneShot: true, Python: python, Node: nodeExe, Ruby: rubyExe, PHP: phpExe, Go: goExe, Cargo: cargoExe, Dart: dartExe, Flutter: flutterExe, Elixir: elixirExe, TrustNativeEnv: trust})
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer closeIndex(ix, stderr)

	fail := func(err error) int { fmt.Fprintln(stderr, "error:", err); return 1 }

	switch cmd {
	case "index":
		st, err := ix.AnalyzeRev(ctx, rev)
		if err != nil {
			return fail(err)
		}
		if asJSON {
			return printJSON(stdout, stderr, indexJSON{
				Rev:        st.Rev,
				Files:      st.Files,
				Edges:      st.Edges,
				TestUnits:  st.Units,
				Unresolved: st.UnresolvedImports(),
				ElapsedMS:  st.Elapsed.Milliseconds(),
			})
		}
		if st.Rev != "" {
			fmt.Fprintf(stdout, "rev: %s\n", st.Rev)
		}
		fmt.Fprintf(stdout, "files: %d\nedges: %d\ntest units: %d\nunresolved: %d\nelapsed: %s\n",
			st.Files, st.Edges, st.Units, st.UnresolvedImports(), st.Elapsed.Round(1e6))
		return 0
	case "unresolved":
		_, list, err := ix.UnresolvedAt(ctx, rev)
		if err != nil {
			return fail(err)
		}
		items := []unresolvedJSON{}
		for _, u := range list {
			if class != "" && string(u.Class) != class {
				continue
			}
			it := unresolvedJSON{Unresolved: u}
			if !(u.ScopeTier == model.TierNone && u.File == rules.FileName) {
				it.Suggest = suggestRule(u)
			}
			items = append(items, it)
		}
		if asJSON {
			return printJSON(stdout, stderr, items)
		}
		for _, it := range items {
			u := it.Unresolved
			fmt.Fprintf(stdout, "%s:%d  %q  [%s]  widens to %s %s\n", u.File, u.Line, u.Spec, u.Class, u.ScopeTier, scopeDir(u.ScopeDir))
			if u.Detail != "" {
				fmt.Fprintf(stdout, "    %s\n", u.Detail)
			}
			if it.Suggest == "" {
				continue // a stale [[dynamic]] declaration: the detail above says what to fix
			}
			fmt.Fprintf(stdout, "    bgraph.toml suggestion:\n%s\n", indent(it.Suggest, "      "))
		}
		fmt.Fprintf(stdout, "total: %d\n", len(items))
		return 0
	case "dependents":
		res, err := ix.Dependents(ctx, bgraph.DependentsQuery{Files: cwdPaths(ix.Root(), fs.Args()), Rev: rev})
		if err != nil {
			return fail(err)
		}
		if asJSON {
			return printJSON(stdout, stderr, res)
		}
		printDependents(stdout, res)
		return 0
	}

	// affected / explain / command: need the Selection.
	if base == "" {
		b, err := ix.DefaultBase(ctx)
		if err != nil {
			fmt.Fprintln(stderr, "warning:", err, "→ treating as no base (running full)")
		}
		base = b // empty → Select returns full (no_base)
	}
	ch := bgraph.Change{Base: base, Head: head, Worktree: head == "", Dynamic: dyn.mode, SkipNoop: skipNoop, ReusePassed: reusePassed, Order: order}
	if failed != "" {
		ch.PreviouslyFailed = strings.Split(failed, ",")
	}
	sel, err := ix.Select(ctx, ch)
	if err != nil {
		return fail(err)
	}

	switch cmd {
	case "affected":
		if asJSON {
			return printJSON(stdout, stderr, sel)
		}
		printSelection(stdout, sel)
	case "explain":
		lines := explain.Lines(sel, fs.Arg(0))
		if lines == nil {
			lines = []string{}
		}
		if asJSON {
			return printJSON(stdout, stderr, explainJSON{
				Target:       fs.Arg(0),
				Scope:        sel.Scope,
				Base:         sel.Base,
				Head:         sel.Head,
				Lines:        lines,
				Widening:     sel.Widening,
				Warnings:     sel.Warnings,
				Narrowed:     sel.Narrowed,
				NoopFiles:    sel.NoopFiles,
				CachedPassed: sel.CachedPassed,
			})
		}
		for _, l := range lines {
			fmt.Fprintln(stdout, l)
		}
	case "command":
		durations := ix.UnitDurations()
		if matrixJSON {
			mat, err := bgraph.Matrix(sel, bgraph.MatrixOptions{
				MaxShards:        maxShards,
				MinUnitsPerShard: minUnitsPerShard,
				FullThreshold:    fullThreshold,
				NoRunnerArgs:     noRunnerArgs,
				UnitDurations:    durations,
			})
			if err != nil {
				return fail(err)
			}
			return printJSON(stdout, stderr, mat)
		}
		plan, err := bgraph.Commands(sel, bgraph.CommandOptions{
			ListDir:         listDir,
			BuildDir:        buildDir,
			BuildConfig:     buildConfig,
			FullThreshold:   fullThreshold,
			NoRunnerArgs:    noRunnerArgs,
			Order:           order,
			ShardIndex:      shardIdx,
			ShardTotal:      shardTot,
			UnitDurations:   durations,
			StripCoverage:   stripCov.forceOn(),
			NoStripCoverage: stripCov.forceOff(),
			RustRunner:      rustRunner,
			Root:            ix.Root(),
		})
		if err != nil {
			return fail(err)
		}
		if len(sel.Notes) > 0 {
			plan.Notes = append(slices.Clone(sel.Notes), plan.Notes...)
		}
		if asJSON {
			return printJSON(stdout, stderr, plan)
		}
		fmt.Fprintf(stdout, "# scope: %s\n", plan.Scope)
		if plan.Shard != nil {
			fmt.Fprintf(stdout, "# shard: %d/%d (%d units)\n", plan.Shard.Index, plan.Shard.Total, plan.Shard.Units)
		}
		for _, n := range plan.Notes {
			fmt.Fprintf(stdout, "# %s\n", n)
		}
		for _, c := range plan.Commands {
			fmt.Fprintln(stdout, c.Shell)
		}
	}
	return 0
}

func printJSON(stdout, stderr io.Writer, v any) int {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	fmt.Fprintln(stdout, string(b))
	return 0
}

func scopeDir(d string) string {
	if d == "" {
		return "(repo)"
	}
	return d
}

type indexJSON struct {
	Rev        string `json:"rev,omitempty"`
	Files      int    `json:"files"`
	Edges      int    `json:"edges"`
	TestUnits  int    `json:"test_units"`
	Unresolved int    `json:"unresolved"`
	ElapsedMS  int64  `json:"elapsed_ms"`
}

type unresolvedJSON struct {
	model.Unresolved
	Suggest string `json:"suggest,omitempty"`
}

type explainJSON struct {
	Target       string               `json:"target"`
	Scope        model.Tier           `json:"scope"`
	Base         string               `json:"base,omitempty"`
	Head         string               `json:"head,omitempty"`
	Lines        []string             `json:"lines"`
	Widening     []model.Widening     `json:"widening,omitempty"`
	Warnings     []model.Widening     `json:"warnings,omitempty"`
	Narrowed     []model.NarrowedTest `json:"narrowed,omitempty"`
	NoopFiles    []string             `json:"noop_files,omitempty"`
	CachedPassed []model.CachedTest   `json:"cached_passed,omitempty"`
}

func printDependents(w io.Writer, res bgraph.DependentsResult) {
	fmt.Fprintf(w, "queried: %s\n", strings.Join(res.Files, ", "))
	if len(res.Missing) > 0 {
		fmt.Fprintf(w, "not in graph: %s\n", strings.Join(res.Missing, ", "))
	}
	fmt.Fprintf(w, "\ndependents: %d\n", len(res.Dependents))
	for _, d := range res.Dependents {
		kind := "file"
		if d.Test {
			kind = "test"
		}
		fmt.Fprintf(w, "  [%s] %s  %s\n", kind, d.File, strings.Join(d.Chain, " ; "))
	}
	fmt.Fprintf(w, "\ntests: %d\n", len(res.Tests))
	for _, t := range res.Tests {
		fmt.Fprintf(w, "  %s  (%s)\n", t.Unit, t.Runner)
	}
	if len(res.Unresolved) > 0 {
		fmt.Fprintf(w, "\nunresolved imports in scope: %d\n", len(res.Unresolved))
		for _, u := range res.Unresolved {
			fmt.Fprintf(w, "  %s:%d  %q  [%s]  scope=%s %s\n", u.File, u.Line, u.Spec, u.Class, u.ScopeTier, scopeDir(u.ScopeDir))
		}
	}
}

func printSelection(w io.Writer, sel model.Selection) {
	fmt.Fprintf(w, "scope: %s\n", sel.Scope)
	if sel.Base != "" {
		fmt.Fprintf(w, "base: %s\n", sel.Base)
	}
	fmt.Fprintf(w, "changed files: %d\n", len(sel.Changed))
	if len(sel.NoopFiles) > 0 {
		fmt.Fprintf(w, "semantic no-op files skipped: %d\n", len(sel.NoopFiles))
	}
	if len(sel.Widening) > 0 {
		fmt.Fprintln(w, "\nwidenings:")
		for _, x := range sel.Widening {
			fmt.Fprintf(w, "  - %s  %s  scope=%s %s\n", x.Reason, x.Path, x.Tier, x.Scope)
			if x.Detail != "" {
				fmt.Fprintf(w, "      %s\n", x.Detail)
			}
			if x.Suggest != "" {
				fmt.Fprintf(w, "      suggestion:\n%s\n", indent(x.Suggest, "        "))
			}
		}
	}
	if len(sel.Warnings) > 0 {
		fmt.Fprintln(w, "\nwarnings:")
		for _, x := range sel.Warnings {
			fmt.Fprintf(w, "  - %s  %s  %s\n", x.Reason, x.Path, x.Detail)
		}
	}
	fmt.Fprintf(w, "\nselected tests: %d\n", len(sel.Tests))
	for _, t := range sel.Tests {
		first := ""
		if len(t.Reasons) > 0 {
			first = t.Reasons[0]
		}
		fmt.Fprintf(w, "  %s  (%s)  %s\n", t.Unit, t.Runner, first)
	}
	if len(sel.Narrowed) > 0 {
		fmt.Fprintf(w, "\nnarrowed by dynamic records: %d\n", len(sel.Narrowed))
		for _, n := range sel.Narrowed {
			fmt.Fprintf(w, "  %s  %s\n", n.Unit, n.Reason)
		}
	}
	if len(sel.CachedPassed) > 0 {
		fmt.Fprintf(w, "\nelided by result cache: %d\n", len(sel.CachedPassed))
		for _, c := range sel.CachedPassed {
			fmt.Fprintf(w, "  %s  %s\n", c.Unit, c.Reason)
		}
	}
}

// dynamicFlag is --dynamic: absent → bgraph.toml decides, --dynamic → on, --dynamic=false → off.
type dynamicFlag struct{ mode bgraph.DynamicMode }

func (d *dynamicFlag) register(fs *flag.FlagSet) {
	fs.Var(d, "dynamic", "narrow widened tests with recorded dependencies (docs/dynamic-layer.md); =false disables it even if bgraph.toml enables it")
}
func (d *dynamicFlag) IsBoolFlag() bool { return true }
func (d *dynamicFlag) String() string   { return string(d.mode) }
func (d *dynamicFlag) Set(v string) error {
	b, err := strconv.ParseBool(v)
	if err != nil {
		return err
	}
	d.mode = bgraph.DynamicOff
	if b {
		d.mode = bgraph.DynamicOn
	}
	return nil
}

func suggestRule(u model.Unresolved) string {
	return rules.Suggest(u)
}

func indent(s, pre string) string {
	return pre + strings.ReplaceAll(s, "\n", "\n"+pre)
}

// cwdPaths resolves relative file arguments against the current directory when it lies inside the repository at root (in
// src/, `a.ts` means src/a.ts, as for git); from outside the repository (--root pointing elsewhere) they stay repo-relative.
func cwdPaths(root string, args []string) []string {
	cwd, err := os.Getwd()
	if err != nil || !dirWithin(root, cwd) {
		return args
	}
	out := make([]string, len(args))
	for i, a := range args {
		if filepath.IsAbs(a) {
			out[i] = a
		} else {
			out[i] = filepath.Join(cwd, a)
		}
	}
	return out
}

// dirWithin reports whether dir is root or below it (comparing resolved paths: symlinks, Windows short names).
func dirWithin(root, dir string) bool {
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	rel, err := filepath.Rel(root, dir)
	return err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
