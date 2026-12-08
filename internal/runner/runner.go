// Package runner turns a Selection into test-run commands for each test runner (docs/cli.md, command).
//
// Principle 11: NEVER emit a command with an empty list. scope none → no command; scope full → no selective command.
//
// Positional arguments mean different things between runners:
//   - vitest: a substring of the path → over-selection (aa.test.ts matches a.test.ts) is acceptable.
//   - jest: uses --runTestsByPath, so it is an exact path, not a regex.
//   - playwright: a regex → escaped with regexp.QuoteMeta; prefers --test-list when ListDir is set.
//   - bun: a regex → escaped with regexp.QuoteMeta (`bun test` matches positional filters as regular expressions).
//   - mocha, ava: paths/globs; a file name with glob characters → fall back to a whole-project command.
//   - pytest, django, unittest: see python.go (rootdir/config pinned, @argfile for long lists, dotted labels/modules, optional uv/poetry launcher).
//   - cargo, nextest: units are Cargo targets addressed by package (-p) and target flags (--lib, --test, ...); see cargo.go.
//   - dotnet: units are MSBuild projects, one `dotnet test <project>` each; see dotnet.go.
//   - maven, gradle: units are modules/projects built by the build tool; see maven.go and gradle.go.
//   - go: units are package directories, one `go test ./<dir> ./<dir2>` per module (run in the module directory); see gotest.go.
//   - rspec, rails, minitest, rake, cucumber: Ruby test files and features, grouped by project and runner; see ruby.go.
//   - swift: `swift test` skips unselected test modules in each package; see swift.go.
//   - ctest, meson: test names in a configured build directory; see cpp.go.
//   - dart, flutter: test files, one `dart test` / `flutter test` per package (integration tests separately); see dart.go.
//   - mix: Elixir ExUnit test files, one `mix test <files...>` per Mix project (batched under MaxArgChars); see elixir.go.
//   - node --test: globs (Node >= 21); a name with glob characters → fall back to a whole-project `node --test`.
package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/qxbao/bgraph/internal/eco/cpp"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/eco/jvm"
	"github.com/qxbao/bgraph/internal/eco/php"
	"github.com/qxbao/bgraph/internal/eco/ruby"
	"github.com/qxbao/bgraph/internal/eco/swift"
	"github.com/qxbao/bgraph/internal/eco/zig"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
)

// Options configures the adapter.
type Options struct {
	ListDir         string             // where list files are written; "" → no list file, pass arguments directly
	MaxArgChars     int                // default 8000 (below cmd.exe's 8191 limit)
	FullThreshold   float64            // 0 = off; selected units / total units > threshold → full
	BuildDir        string             // CTest and Meson build directory, relative to each project or absolute; default "build"
	BuildConfig     string             // CMake multi-config build configuration, e.g. Release
	NoRunnerArgs    bool               // do not apply SelectedTest.RunnerArgs or SelectedTest.RunnerEnv
	Order           string             // ""/"alpha" (default alphabetical) or "fail-fast" (priority order)
	ShardIndex      int                // 1..ShardTotal when partitioning across CI shards (0 = unsharded)
	ShardTotal      int                // total shard count N >= 1 when sharding (0 = unsharded)
	UnitDurations   map[string]float64 // optional historical median unit durations (seconds) for LPT shard balancing
	StripCoverage   bool               // inject coverage-disabling flags (--no-cov, --coverage=false) on narrowed non-full plans
	NoStripCoverage bool               // override Selection.ConfigStripCoverage when --strip-coverage=false is passed explicitly
	RustRunner      string             // "" (follow SelectedTest.Launcher / default "cargo") | "auto" | "cargo" | "nextest"
	PythonLauncher  string             // "" (follow SelectedTest.Launcher / default "python") | "python" | "uv" | "poetry"
	Root            string             // optional repository root on disk (used by RustRunner="auto" to detect .config/nextest.toml)
}

// Command is one test-run command.
type Command struct {
	Runner  string   `json:"runner"`
	Project string   `json:"project"` // working directory, relative to the repo root
	Argv    []string `json:"argv"`
	// Env: environment variables (KEY=VALUE) the command needs besides the caller's (e.g. MAVEN_ARGS carrying a class filter).
	Env      []string `json:"env,omitempty"`
	ListFile string   `json:"list_file,omitempty"`
	Batch    int      `json:"batch,omitempty"` // 1..Batches when split into batches
	Batches  int      `json:"batches,omitempty"`
	Note     string   `json:"note,omitempty"`
	Shell    string   `json:"shell,omitempty"` // POSIX shell line to run from the repository root (populated by bgraph.Commands)
}

// Plan is the run plan.
type Plan struct {
	Scope    model.Tier       `json:"scope"`
	Commands []Command        `json:"commands"`
	Shard    *ShardInfo       `json:"shard,omitempty"`
	Widening []model.Widening `json:"widening,omitempty"`
	Notes    []string         `json:"notes,omitempty"`
}

const defaultMaxArgChars = 8000

const outsideMark = "\x00outside"

var globMeta = regexp.MustCompile(`[*?\[\]{}!()]`)

// Commands builds the command plan from the selection.
func Commands(sel model.Selection, opt Options) (Plan, error) {
	if opt.Order == "" && sel.Order == rules.OrderFailFast {
		opt.Order = rules.OrderFailFast
	}
	if _, ok := rules.NormalizeOrder(opt.Order); !ok {
		return Plan{}, fmt.Errorf("invalid order %q (want %q or %q)", opt.Order, rules.OrderAlpha, rules.OrderFailFast)
	}
	if opt.ShardIndex != 0 || opt.ShardTotal != 0 {
		if opt.ShardTotal < 1 || opt.ShardIndex < 1 || opt.ShardIndex > opt.ShardTotal {
			return Plan{}, fmt.Errorf("invalid shard %d/%d (want 1 <= index <= total)", opt.ShardIndex, opt.ShardTotal)
		}
	}
	if opt.MaxArgChars <= 0 {
		opt.MaxArgChars = defaultMaxArgChars
	}
	sel = ensureSelectionOrdered(sel, opt)
	preserve := opt.failFast()
	if opt.NoRunnerArgs {
		stripped := make([]model.SelectedTest, len(sel.Tests))
		copy(stripped, sel.Tests)
		for i := range stripped {
			stripped[i].RunnerArgs = nil
			stripped[i].RunnerEnv = nil
		}
		sel.Tests = stripped
	}
	plan := Plan{Scope: sel.Scope, Commands: []Command{}}
	if len(sel.Widening) > 0 {
		plan.Widening = slices.Clone(sel.Widening)
	}
	if opt.ShardTotal > 0 {
		plan.Shard = &ShardInfo{Index: opt.ShardIndex, Total: opt.ShardTotal}
	}
	full := func(note string) (Plan, error) {
		plan.Scope = model.TierFull
		plan.Commands = []Command{}
		plan.Notes = []string{note}
		return plan, nil
	}
	switch sel.Scope {
	case model.TierNone:
		plan.Notes = append(plan.Notes, "no test is affected: nothing to run")
		return plan, nil
	case model.TierFull:
		return full("run the full suite")
	}
	if len(sel.Tests) == 0 {
		// A scope other than none with no tests: an empty command cannot be emitted, nor silently skipped → full.
		return full("scope " + string(sel.Scope) + " but no test was selected: run the full suite")
	}
	if total := sel.IndexStats["units"]; opt.FullThreshold > 0 && total > 0 &&
		float64(len(sel.Tests))/float64(total) > opt.FullThreshold {
		return full(fmt.Sprintf("selected %d/%d units, exceeding threshold %.2f: run the full suite", len(sel.Tests), total, opt.FullThreshold))
	}
	if note := unrepresentableSelectionNote(sel.Tests, opt); note != "" {
		return full(note)
	}
	if opt.ShardTotal > 0 {
		origCount := len(sel.Tests)
		parts, loads := PartitionTests(sel.Tests, opt.ShardTotal, opt.UnitDurations)
		part := parts[opt.ShardIndex-1]
		plan.Shard = &ShardInfo{
			Index:      opt.ShardIndex,
			Total:      opt.ShardTotal,
			Units:      len(part),
			EstSeconds: loads[opt.ShardIndex-1],
		}
		if len(part) == 0 {
			plan.Notes = append(plan.Notes, fmt.Sprintf("shard %d/%d is empty (%d selected units across %d shards): nothing to run",
				opt.ShardIndex, opt.ShardTotal, origCount, opt.ShardTotal))
			return plan, nil
		}
		sel.Tests = part
	}
	if (opt.StripCoverage || sel.ConfigStripCoverage) && !opt.NoStripCoverage {
		var mod bool
		sel.Tests, mod = stripCoverageTests(sel.Tests)
		if mod {
			plan.Notes = append(plan.Notes, "strip-coverage: disabled repo-wide coverage gates for narrowed selection")
		}
	}
	flakyUnits := 0
	for _, t := range sel.Tests {
		if t.Flaky {
			flakyUnits++
		}
	}
	if flakyUnits > 0 {
		plan.Notes = append(plan.Notes, fmt.Sprintf("flaky history: %d selected test unit(s) previously flaked on an identical git tree (kept in selection)", flakyUnits))
	}

	type key struct{ project, runner, setup string }
	type nodeGroup struct {
		files      []string
		runnerArgs []string
		runnerEnv  []string
	}
	groups := map[key]*nodeGroup{}
	var keys []key
	var cargoTests, pyTests, dotnetTests, jvmTests, goTests, rbTests, phpTests, swiftTests, dartTests []model.SelectedTest
	var cppTests, elixirTests, zigTests []model.SelectedTest
	for _, t := range sel.Tests {
		if t.Runner == "cargo" {
			cargoTests = append(cargoTests, t) // units are virtual targets, not files: dedicated adapter
			continue
		}
		if t.Runner == "dotnet" {
			dotnetTests = append(dotnetTests, t) // units are MSBuild projects: dedicated adapter
			continue
		}
		if t.Runner == jvm.RunnerMaven || t.Runner == jvm.RunnerGradle || t.Runner == jvm.RunnerSbt || t.Runner == jvm.RunnerMill {
			jvmTests = append(jvmTests, t) // units are modules/projects: dedicated adapter (maven.go, gradle.go, jvm.go)
			continue
		}
		if t.Runner == php.RunnerPHPUnit || t.Runner == php.RunnerPest {
			phpTests = append(phpTests, t)
			continue
		}
		if t.Runner == "go" {
			goTests = append(goTests, t) // units are package directories: dedicated adapter (gotest.go)
			continue
		}
		if t.Runner == swift.Runner {
			swiftTests = append(swiftTests, t)
			continue
		}
		if t.Runner == cpp.CTestRunner || t.Runner == cpp.MesonRunner {
			cppTests = append(cppTests, t)
			continue
		}
		if t.Runner == dart.RunnerDart || t.Runner == dart.RunnerFlutter {
			dartTests = append(dartTests, t) // one command per package, integration tests apart (dart.go)
			continue
		}
		if t.Runner == elixir.RunnerMix {
			elixirTests = append(elixirTests, t) // one `mix test` per Mix project (elixir.go)
			continue
		}
		if t.Runner == zig.RunnerZigBuild || t.Runner == zig.RunnerZigTest {
			zigTests = append(zigTests, t) // Zig test files and build.zig test steps (zig.go)
			continue
		}
		if t.Runner == "rspec" || t.Runner == "rails" || t.Runner == "minitest" || t.Runner == "rake" || t.Runner == ruby.RunnerCucumber {
			rbTests = append(rbTests, t) // dedicated adapter: bundle exec, minitest loader, -I directories (ruby.go)
			continue
		}
		if t.Runner == "pytest" || t.Runner == "django" || t.Runner == "unittest" {
			pyTests = append(pyTests, t) // dedicated adapter: rootdir/config pinning, dotted labels/modules, uv/poetry launchers
			continue
		}
		proj := cleanProject(t.Project)
		k := key{proj, t.Runner, setupKey(t)}
		grp, ok := groups[k]
		if !ok {
			grp = &nodeGroup{runnerArgs: t.RunnerArgs, runnerEnv: t.RunnerEnv}
			groups[k] = grp
			keys = append(keys, k)
		}
		files := t.Files
		if t.Whole {
			files = []string{outsideMark} // test files unknown: run the whole project
		} else if len(files) == 0 {
			files = []string{t.Unit}
		}
		for _, f := range files {
			rel, ok := relTo(proj, f)
			if !ok {
				// Cannot express the file relative to the project: fall back to the whole project (wider, safe).
				grp.files = append(grp.files, outsideMark)
				continue
			}
			grp.files = append(grp.files, rel)
		}
	}
	if !preserve {
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].project != keys[j].project {
				return keys[i].project < keys[j].project
			}
			if keys[i].runner != keys[j].runner {
				return keys[i].runner < keys[j].runner
			}
			return keys[i].setup < keys[j].setup
		})
	}

	for _, k := range keys {
		grp := groups[k]
		paths := dedupeOrder(grp.files, preserve)
		sp, ok := specs[k.runner]
		if !ok {
			return full(fmt.Sprintf("runner %q (project %s) is not supported: run the full suite", k.runner, k.project))
		}
		whole := false
		for _, p := range paths {
			if p == outsideMark || (sp.globby && globMeta.MatchString(p)) {
				whole = true
			}
		}
		if whole {
			plan.Commands = append(plan.Commands, Command{Runner: k.runner, Project: k.project,
				Argv: append(slices.Clone(sp.whole), grp.runnerArgs...), Env: mergeEnv(grp.runnerEnv),
				Note: "file name has glob characters or is outside the project: running the whole project instead of a list"})
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s/%s: falling back to a whole-project command", k.project, k.runner))
			continue
		}
		cmds, notes, err := sp.build(k.project, k.runner, k.setup, paths, grp.runnerArgs, grp.runnerEnv, opt)
		if err != nil {
			return Plan{}, err
		}
		plan.Commands = append(plan.Commands, cmds...)
		plan.Notes = append(plan.Notes, notes...)
	}
	if len(pyTests) > 0 {
		cmds, notes, err := pythonCommands(pyTests, opt)
		if err != nil {
			return Plan{}, err
		}
		plan.Commands = append(plan.Commands, cmds...)
		plan.Notes = append(plan.Notes, notes...)
	}
	if len(cargoTests) > 0 {
		cmds, notes := cargoCommands(cargoTests, opt)
		plan.Commands = append(plan.Commands, cmds...)
		plan.Notes = append(plan.Notes, notes...)
	}
	if len(dotnetTests) > 0 {
		cmds, notes := dotnetCommands(dotnetTests, opt)
		plan.Commands = append(plan.Commands, cmds...)
		plan.Notes = append(plan.Notes, notes...)
	}
	if len(jvmTests) > 0 {
		cmds, notes := jvmCommands(jvmTests, opt)
		plan.Commands = append(plan.Commands, cmds...)
		plan.Notes = append(plan.Notes, notes...)
	}
	if len(goTests) > 0 {
		cmds, notes := goCommands(goTests, opt)
		plan.Commands = append(plan.Commands, cmds...)
		plan.Notes = append(plan.Notes, notes...)
	}
	if len(rbTests) > 0 {
		cmds, notes := rubyCommands(rbTests, opt)
		plan.Commands = append(plan.Commands, cmds...)
		plan.Notes = append(plan.Notes, notes...)
	}
	if len(phpTests) > 0 {
		cmds, notes, ok := phpCommands(phpTests, opt)
		if !ok {
			return full("PHP project does not have a representable runner command: run the full suite")
		}
		plan.Commands = append(plan.Commands, cmds...)
		plan.Notes = append(plan.Notes, notes...)
	}
	if len(swiftTests) > 0 {
		plan.Commands = append(plan.Commands, swiftCommands(swiftTests, opt)...)
	}
	if len(cppTests) > 0 {
		cmds, err := cppCommands(cppTests, opt)
		if err != nil {
			return Plan{}, err
		}
		plan.Commands = append(plan.Commands, cmds...)
	}
	if len(dartTests) > 0 {
		plan.Commands = append(plan.Commands, dartCommands(dartTests, opt)...)
	}
	if len(elixirTests) > 0 {
		cmds, notes := elixirCommands(elixirTests, opt)
		plan.Commands = append(plan.Commands, cmds...)
		plan.Notes = append(plan.Notes, notes...)
	}
	if len(zigTests) > 0 {
		plan.Commands = append(plan.Commands, zigCommands(zigTests, opt)...)
	}
	if preserve {
		plan.Commands = orderCommandsFailFast(plan.Commands, sel.Tests)
	}
	return plan, nil
}

type spec struct {
	whole  []string // whole-project command
	globby bool     // positional arguments are globs: names with glob characters cannot be passed safely
	build  func(project, runner, setup string, paths, runnerArgs, runnerEnv []string, opt Options) ([]Command, []string, error)
}

func positional(prefix []string, extraBeforeFiles bool, note string) func(string, string, string, []string, []string, []string, Options) ([]Command, []string, error) {
	return func(project, runner, _ string, paths, runnerArgs, runnerEnv []string, opt Options) ([]Command, []string, error) {
		pre, suf := prefix, runnerArgs
		if extraBeforeFiles {
			// `node --test` requires Node's own options (--conditions, --import...) before test file operands (nodedyn.Args).
			pre, suf = append(slices.Clone(prefix), runnerArgs...), nil
		}
		cmds, notes := batchWith(runner, project, pre, paths, suf, runnerEnv, opt.MaxArgChars)
		if note != "" {
			notes = append(notes, note)
		}
		return cmds, notes, nil
	}
}

var specs = map[string]spec{
	"vitest": {whole: []string{"npx", "vitest", "run"},
		build: positional([]string{"npx", "vitest", "run"}, false,
			"vitest: the argument is a substring of the path, so a.test.ts also matches aa.test.ts (over-selection, safe)")},
	"jest": {whole: []string{"npx", "jest"},
		build: positional([]string{"npx", "jest", "--runTestsByPath"}, false, "")},
	"mocha": {whole: []string{"npx", "mocha"}, globby: true,
		build: positional([]string{"npx", "mocha"}, false, "")},
	"ava": {whole: []string{"npx", "ava"}, globby: true,
		build: positional([]string{"npx", "ava"}, false, "")},
	"node-test": {whole: []string{"node", "--test"}, globby: true,
		build: positional([]string{"node", "--test"}, true, "node --test: positional arguments are globs (Node >= 21); the selected paths contain no glob characters")},
	"playwright": {whole: []string{"npx", "playwright", "test"}, build: buildPlaywright},
	"bun":        {whole: []string{"bun", "test"}, build: buildBun},
}

// buildBun escapes regex metacharacters in file paths cleanly because `bun test` treats positional filters as regular
// expressions matched against test file paths (Windows may use "\", so "/" becomes [\\/]).
func buildBun(project, runner, _ string, paths, runnerArgs, runnerEnv []string, opt Options) ([]Command, []string, error) {
	args := make([]string, len(paths))
	for i, p := range paths {
		q := strings.ReplaceAll(regexp.QuoteMeta(p), "/", `[\\/]`)
		if strings.HasPrefix(q, "-") {
			q = "[-]" + q[1:]
		}
		args[i] = q
	}
	cmds, notes := batchWith(runner, project, []string{"bun", "test"}, args, runnerArgs, runnerEnv, opt.MaxArgChars)
	return cmds, append(notes, "bun: the argument is a regex (QuoteMeta'd, unanchored): may over-select"), nil
}

// buildPlaywright: prefers positional arguments. The argument is a regex matched against the absolute path of the test file (Windows uses "\"),
// so each "/" becomes [\\/]. --test-list (Playwright ≥ 1.56) does not say what its paths are relative to: a line that does not match makes
// Playwright run 0 tests (a silent miss), so it is only used when the list is too long, with a note, and each line is a path relative to
// the project exactly as --list prints it.
func buildPlaywright(project, runner, setup string, paths, runnerArgs, runnerEnv []string, opt Options) ([]Command, []string, error) {
	args := make([]string, len(paths))
	total := argLen(runnerArgs)
	for i, p := range paths {
		args[i] = strings.ReplaceAll(regexp.QuoteMeta(p), "/", `[\\/]`)
		total += len(args[i]) + 1
	}
	if opt.ListDir != "" && total > maxArgs(opt) {
		if err := os.MkdirAll(opt.ListDir, 0o755); err != nil {
			return nil, nil, err
		}
		file := filepath.Join(opt.ListDir, "playwright-"+sanitize(project)+setupSlug(setup)+shardSlug(opt)+".txt")
		if err := os.WriteFile(file, []byte(strings.Join(paths, "\n")+"\n"), 0o644); err != nil {
			return nil, nil, err
		}
		argv := append([]string{"npx", "playwright", "test", "--test-list", file}, runnerArgs...)
		return []Command{{Runner: runner, Project: project, Argv: argv, Env: mergeEnv(runnerEnv), ListFile: file}},
			[]string{"playwright: --test-list needs Playwright ≥ 1.56; paths in the file are relative to the project directory — check with --list that the test count is > 0"}, nil
	}
	cmds, notes := batchWith(runner, project, []string{"npx", "playwright", "test"}, args, runnerArgs, runnerEnv, opt.MaxArgChars)
	return cmds, append(notes, "playwright: the argument is a regex (QuoteMeta'd, unanchored): may over-select"), nil
}

func maxArgs(opt Options) int {
	if opt.MaxArgChars > 0 {
		return opt.MaxArgChars
	}
	return 8000
}

// batchWith splits args into batches so that the command-line length is <= max (an over-long argument still gets its own batch and is not dropped).
func batchWith(runner, project string, prefix, args, suffix, env []string, max int) ([]Command, []string) {
	base := argLen(prefix) + argLen(suffix)
	var groups [][]string
	var cur []string
	size := base
	for _, a := range args {
		n := len(a) + 1
		if len(cur) > 0 && size+n > max {
			groups = append(groups, cur)
			cur, size = nil, base
		}
		cur = append(cur, a)
		size += n
	}
	if len(cur) > 0 {
		groups = append(groups, cur)
	}
	mergedEnv := mergeEnv(env)
	cmds := make([]Command, 0, len(groups))
	for i, g := range groups {
		argv := make([]string, 0, len(prefix)+len(g)+len(suffix))
		argv = append(argv, prefix...)
		argv = append(argv, g...)
		argv = append(argv, suffix...)
		c := Command{Runner: runner, Project: project, Argv: argv, Env: slices.Clone(mergedEnv)}
		if len(groups) > 1 {
			c.Batch, c.Batches = i+1, len(groups)
			c.Note = "batched: session-scoped fixtures re-run in every batch; exit codes must be merged (take the largest error code)"
		}
		cmds = append(cmds, c)
	}
	var notes []string
	if len(groups) > 1 {
		notes = append(notes, fmt.Sprintf("%s/%s: split into %d batches because the command line exceeds %d characters; batching changes session-scoped fixtures and how exit codes are merged", project, runner, len(groups), max))
	}
	return cmds, notes
}

func argLen(args []string) int {
	n := 0
	for _, a := range args {
		n += len(a) + 1
	}
	return n
}

func setupKey(t model.SelectedTest) string {
	if len(t.RunnerArgs) == 0 && len(t.RunnerEnv) == 0 && t.Launcher == "" {
		return ""
	}
	return "l\x1f" + t.Launcher + "\x00a\x1f" + strings.Join(t.RunnerArgs, "\x1f") + "\x00e\x1f" + strings.Join(t.RunnerEnv, "\x1f")
}

func setupSlug(sk string) string {
	if sk == "" {
		return ""
	}
	h := sha256.Sum256([]byte(sk))
	return "-" + hex.EncodeToString(h[:])[:8]
}

func shardSlug(opt Options) string {
	if opt.ShardTotal <= 0 {
		return ""
	}
	return fmt.Sprintf("-shard-%d-of-%d", opt.ShardIndex, opt.ShardTotal)
}

func isDedicatedRunner(r string) bool {
	switch r {
	case "cargo", "dotnet", "go",
		jvm.RunnerMaven, jvm.RunnerGradle, jvm.RunnerSbt, jvm.RunnerMill,
		php.RunnerPHPUnit, php.RunnerPest,
		swift.Runner,
		cpp.CTestRunner, cpp.MesonRunner,
		dart.RunnerDart, dart.RunnerFlutter,
		zig.RunnerZigBuild, zig.RunnerZigTest,
		elixir.RunnerMix,
		"rspec", "rails", "minitest", "rake", ruby.RunnerCucumber,
		"pytest", "django", "unittest":
		return true
	}
	return false
}

// unrepresentableSelectionNote checks the full unsharded selection for any unsupported runner or unrepresentable PHP
// unit before sharding or matrix construction, ensuring every shard and --matrix-json agree 100% on TierFull fallbacks.
func unrepresentableSelectionNote(tests []model.SelectedTest, opt Options) string {
	type uk struct{ project, runner string }
	var unknown []uk
	seenUnknown := map[uk]bool{}
	var phpTests []model.SelectedTest
	for _, t := range tests {
		if t.Runner == php.RunnerPHPUnit || t.Runner == php.RunnerPest {
			phpTests = append(phpTests, t)
			continue
		}
		if isDedicatedRunner(t.Runner) {
			continue
		}
		if _, ok := specs[t.Runner]; !ok {
			k := uk{cleanProject(t.Project), t.Runner}
			if !seenUnknown[k] {
				seenUnknown[k] = true
				unknown = append(unknown, k)
			}
		}
	}
	if len(unknown) > 0 {
		sort.Slice(unknown, func(i, j int) bool {
			if unknown[i].project != unknown[j].project {
				return unknown[i].project < unknown[j].project
			}
			return unknown[i].runner < unknown[j].runner
		})
		return fmt.Sprintf("runner %q (project %s) is not supported: run the full suite", unknown[0].runner, unknown[0].project)
	}
	if len(phpTests) > 0 {
		checkOpt := opt
		if checkOpt.MaxArgChars <= 0 {
			checkOpt.MaxArgChars = defaultMaxArgChars
		}
		if checkOpt.NoRunnerArgs {
			cp := slices.Clone(phpTests)
			for i := range cp {
				cp[i].RunnerArgs = nil
				cp[i].RunnerEnv = nil
			}
			phpTests = cp
		}
		if _, _, ok := phpCommands(phpTests, checkOpt); !ok {
			return "PHP project does not have a representable runner command: run the full suite"
		}
	}
	return ""
}

// mergeEnv combines KEY=VALUE slices, deduplicating by variable name (last occurrence wins) while preserving first-seen order.
func mergeEnv(base []string, extra ...string) []string {
	all := make([]string, 0, len(base)+len(extra))
	all = append(all, base...)
	all = append(all, extra...)
	if len(all) == 0 {
		return nil
	}
	pos := map[string]int{}
	var out []string
	for _, kv := range all {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if idx, exists := pos[k]; exists {
			out[idx] = kv
		} else {
			pos[k] = len(out)
			out = append(out, kv)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// splitAtToken splits args at the first token equal to one of seps; after starts with that token.
func splitAtToken(args []string, seps ...string) (before, after []string) {
	for i, a := range args {
		if slices.Contains(seps, a) {
			return args[:i], args[i:]
		}
	}
	return args, nil
}

// posixQuoteJoin joins args into one string that a POSIX shell lexer (Python's shlex.split) splits back into args.
func posixQuoteJoin(args []string) string {
	parts := make([]string, len(args))
	for i, s := range args {
		if s != "" && strings.IndexFunc(s, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=@+,", r))
		}) < 0 {
			parts[i] = s
			continue
		}
		parts[i] = "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
	}
	return strings.Join(parts, " ")
}

func cleanProject(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = path.Clean(p)
	if p == "" || p == "/" {
		return "."
	}
	return strings.TrimPrefix(p, "./")
}

// relTo returns f (relative to the repo root, forward or back slashes) relative to the project directory.
func relTo(project, f string) (string, bool) {
	f = path.Clean(strings.ReplaceAll(f, "\\", "/"))
	if project == "." {
		return f, !strings.HasPrefix(f, "../") && !strings.HasPrefix(f, "/")
	}
	if !strings.HasPrefix(f, project+"/") {
		return "", false
	}
	return strings.TrimPrefix(f, project+"/"), true
}

func dedupe(in []string) []string {
	m := map[string]bool{}
	var out []string
	for _, s := range in {
		if !m[s] {
			m[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func sanitize(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			b[i] = '_'
		}
	}
	return string(b)
}
