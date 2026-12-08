package bgraph

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/tree"
)

// Runner arguments and environment (docs/configuration.md "runner_args"): what a caller adds to the test runner's command line or
// environment beyond what bgraph composes (-tags dev, pytest -m "not slow", CGO_ENABLED=0...). They can change which code a test
// loads, so they are part of the environment a dynamic record was made in: a record is usable only when the unit's current runner
// arguments and environment match the recorded ones (docs/dynamic-layer.md "Runner arguments"). Flags that only change how a run is
// reported or scheduled (neutral flags, below) are left out, so adding -count=1 or -v does not invalidate the records.

// runnerSetup is the runner arguments and environment that apply to one test unit.
type runnerSetup struct {
	args []string // every argument (as configured)
	env  []string // KEY=VALUE
	// key is the canonical form of what the records depend on: the non-neutral arguments and the environment. Empty: nothing
	// beyond bgraph's own command, the records keep the plain environment fingerprint.
	key string
}

// runnerSetupOf resolves the runner arguments and environment of a unit of runner run in project directory project:
// "<runner>@<project>" wins over "<runner>" (docs/configuration.md). Options entries replace bgraph.toml entries with the same key.
func (ix *Index) runnerSetupOf(rf *rules.File, run, project string) runnerSetup {
	if run == "" {
		return runnerSetup{}
	}
	var s runnerSetup
	s.args = lookupRunner(ix.opt.RunnerArgs, rf.RunnerArgsTable(), run, project)
	s.env = lookupRunner(ix.opt.RunnerEnv, rf.RunnerEnvTable(), run, project)
	s.key = runnerKey(run, s.args, s.env)
	return s
}

func lookupRunner(opt, file map[string][]string, run, project string) []string {
	get := func(k string) ([]string, bool) {
		if v, ok := opt[k]; ok {
			return v, true
		}
		v, ok := file[k]
		return v, ok
	}
	if p := rules.NormRunnerProject(project); p != "" {
		if v, ok := get(run + "@" + p); ok {
			return v
		}
	}
	v, _ := get(run)
	return v
}

// runnerKey is the canonical text of the arguments and environment records depend on ("" when there are none).
func runnerKey(run string, args, env []string) string {
	rel := relevantArgs(run, args)
	if len(rel) == 0 && len(env) == 0 {
		return ""
	}
	return "args\x1f" + strings.Join(rel, "\x1f") + "\x00env\x1f" + strings.Join(env, "\x1f")
}

// mixEnv folds a runner key into an environment fingerprint; with no key the fingerprint is unchanged, so records made without
// runner arguments stay usable.
func mixEnv(base, key string) string {
	if key == "" || base == "" {
		return base
	}
	h := sha256.Sum256([]byte(base + "\x00runner\x00" + key))
	return hex.EncodeToString(h[:])
}

// unitOf is the test unit a record's unit ID belongs to (records of a test function, class or method carry "#<name>").
func unitOf(id string) string {
	u, _, _ := strings.Cut(id, "#")
	return u
}

// selectedKeys returns the runner key of each selected unit (only units that have one).
func (ix *Index) selectedKeys(rf *rules.File, tests []model.SelectedTest) map[string]string {
	var out map[string]string
	for _, t := range tests {
		if k := ix.runnerSetupOf(rf, t.Runner, t.Project).key; k != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[t.Unit] = k
		}
	}
	return out
}

// rekey prepares records for an ecosystem layer that compares record environments with base(unit): a record made with the unit's
// current runner key gets base(unit) (so it matches), one made without it gets a value that never matches. Records of units without a
// key are left as they are (a record made with a key no longer configured then does not match either, its environment being mixed).
// The input slice is not modified.
func rekey(recs []dynamic.Record, keys map[string]string, base func(unit string) string) []dynamic.Record {
	if len(keys) == 0 {
		return recs
	}
	out := make([]dynamic.Record, len(recs))
	copy(out, recs)
	for i := range out {
		u := unitOf(out[i].Unit)
		k := keys[u]
		if k == "" {
			continue
		}
		b := base(u)
		if out[i].Env == mixEnv(b, k) {
			out[i].Env = b
		} else if out[i].Env == b {
			out[i].Env = b + "\x00without runner arguments"
		}
	}
	return out
}

// Neutral flags per runner: they change how a run is reported, scheduled or timed, not which code it loads. A trailing "=" marks a
// flag that takes a value (as "-flag value" or "-flag=value"); "*" ends a prefix (-Dmaven.repo.local=...). Any other argument counts.
var neutralFlags = map[string][]string{
	"go": {"-count=", "-timeout=", "-p=", "-parallel=", "-cpu=", "-v", "-json", "-failfast", "-shuffle=", "-vet=", "-cover", "-covermode=",
		"-coverpkg=", "-coverprofile=", "-x", "-n", "-work"},
	"pytest": {"-v", "-vv", "-vvv", "-q", "-qq", "-x", "--verbose", "--quiet", "--exitfirst", "--color=", "--tb=", "-r*", "--durations=",
		"--maxfail=", "-n=", "--numprocesses=", "--dist=", "--timeout=", "-s", "--capture=", "--no-header", "--showlocals", "-l"},
	"jest": {"--silent", "--verbose", "--bail", "--maxWorkers=", "-w=", "--runInBand", "-i", "--colors", "--no-color", "--ci",
		"--testTimeout=", "--reporters=", "--coverage=false"},
	"vitest": {"--silent", "--reporter=", "--bail=", "--maxWorkers=", "--minWorkers=", "--no-color", "--color", "--testTimeout=",
		"--run", "--no-file-parallelism"},
	"mocha":      {"--reporter=", "-R=", "--bail", "-b", "--timeout=", "-t=", "--color", "--no-color", "--parallel", "-p", "--jobs=", "-j="},
	"node-test":  {"--test-reporter=", "--test-reporter-destination=", "--test-concurrency=", "--test-timeout="},
	"bun":        {"--timeout=", "--bail", "--bail=", "--rerun-each=", "--concurrent", "--max-concurrency=", "--dots"},
	"playwright": {"--reporter=", "--workers=", "-j=", "--quiet", "--max-failures=", "-x", "--retries=", "--timeout="},
	"unittest":   {"-v", "--verbose", "-q", "--quiet", "-f", "--failfast", "-c", "--catch", "-b", "--buffer"},
	"rspec":      {"--format=", "-f=", "--color", "--no-color", "--force-color", "--fail-fast", "--profile=", "-p=", "--backtrace", "-b"},
	"minitest":   {"-v", "--verbose", "-p", "--pride"},
	"phpunit": {"--colors=", "--testdox", "--stop-on-failure", "--stop-on-error", "--no-coverage", "--no-progress", "--no-output",
		"--teamcity", "--debug"},
	"pest": {"--colors=", "--stop-on-failure", "--no-coverage", "--parallel", "--processes="},
	"maven": {"-q", "--quiet", "-B", "--batch-mode", "-T=", "--threads=", "-o", "--offline", "-ntp", "--no-transfer-progress", "-e",
		"--errors", "-X", "--debug", "-Dmaven.repo.local=*", "-Dsurefire.printSummary=*", "-Dstyle.color=*"},
	"gradle": {"-q", "--quiet", "--info", "--debug", "--console=", "--no-daemon", "--daemon", "--parallel", "--offline", "--stacktrace",
		"-s", "--warning-mode=", "--max-workers="},
	"dotnet": {"--nologo", "-v=", "--verbosity=", "--logger=", "-l=", "--no-restore", "--no-build", "--blame", "--results-directory="},
	"cargo":  {"-q", "--quiet", "-v", "-vv", "--verbose", "--color=", "--jobs=", "-j=", "--offline", "--frozen", "--locked", "--no-fail-fast", "--timings", "--timings="},
	"dart": {"-r=", "--reporter=", "--file-reporter=", "-j=", "--concurrency=", "--color", "--no-color",
		"--chain-stack-traces", "--no-chain-stack-traces", "--fail-fast", "--timeout="},
	"flutter": {"-r=", "--reporter=", "--file-reporter=", "-j=", "--concurrency=", "--color", "--no-color",
		"--suppress-analytics", "--no-pub"},
	"mix": {"--trace", "--color", "--no-color", "--slowest=", "--max-failures=", "--max-cases=",
		"--seed=", "--formatter=", "--warnings-as-errors"},
}

// neutral reports whether argument a of runner run is a neutral flag, and whether it takes the next argument as its value.
func neutral(run, a string) (ok, takesNext bool) {
	name, _, hasValue := strings.Cut(a, "=")
	for _, f := range neutralFlags[run] {
		switch {
		case strings.HasSuffix(f, "*"):
			if strings.HasPrefix(a, strings.TrimSuffix(f, "*")) {
				return true, false
			}
		case strings.HasSuffix(f, "="):
			if name == strings.TrimSuffix(f, "=") {
				return true, !hasValue
			}
		case strings.Contains(f, "="):
			if a == f {
				return true, false
			}
		default:
			if a == f {
				return true, false
			}
		}
	}
	return false, false
}

// relevantArgs drops the neutral flags (and their values) of args.
func relevantArgs(run string, args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if ok, next := neutral(run, args[i]); ok {
			if next && i+1 < len(args) {
				i++
			}
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// Go flags of `go build`/`go test -c` (passed to go list and the test build of a recording) and the test-binary flags a recording
// can pass on as -test.<name>. A trailing "=" marks a flag that takes a value.
var (
	goBuildFlags = []string{"-tags=", "-race", "-msan", "-asan", "-gcflags=", "-ldflags=", "-asmflags=", "-mod=", "-modfile=", "-trimpath",
		"-buildvcs=", "-pgo=", "-overlay=", "-installsuffix=", "-compiler=", "-gccgoflags=", "-a", "-buildmode=", "-linkshared",
		"-toolexec="}
	goTestFlags = []string{"-short", "-benchtime=", "-failfast"}
)

// splitGoArgs splits relevant go test arguments into build arguments and test-binary arguments (-test.<name>). why is set when an
// argument is neither, or filters the test functions itself (-run, -skip): the recording cannot reproduce it.
func splitGoArgs(args []string) (build, test []string, why string) {
	match := func(set []string, a string) (bool, bool) {
		name, _, hasValue := strings.Cut(a, "=")
		for _, f := range set {
			if strings.HasSuffix(f, "=") {
				if name == strings.TrimSuffix(f, "=") {
					return true, !hasValue
				}
			} else if name == f {
				return true, false
			}
		}
		return false, false
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if ok, next := match(goBuildFlags, a); ok {
			build = append(build, a)
			if next && i+1 < len(args) {
				i++
				build = append(build, args[i])
			}
			continue
		}
		if ok, next := match(goTestFlags, a); ok {
			v := a
			if next && i+1 < len(args) {
				i++
				v += "=" + args[i]
			}
			test = append(test, "-test."+strings.TrimLeft(v, "-"))
			continue
		}
		return nil, nil, "go test argument " + a + " cannot be reproduced by the recording"
	}
	return build, test, ""
}

// Cargo flags passed to `cargo test --no-run` and libtest flags passed after `--`. A trailing "=" marks a flag that takes a value.
var (
	cargoBuildFlags = []string{"--features=", "-F=", "--all-features", "--no-default-features", "--release", "--profile=", "--target=", "--config="}
	cargoTestFlags  = []string{"--nocapture", "--show-output", "--include-ignored"}
)

// splitCargoArgs splits relevant cargo test arguments into Cargo build arguments (before "--") and libtest arguments (after "--").
// why is set when an argument is unsupported or filters test functions itself (--exact, --skip, --ignored, positional filters).
func splitCargoArgs(args []string) (build, test []string, why string) {
	match := func(set []string, a string) (bool, bool) {
		name, _, hasValue := strings.Cut(a, "=")
		for _, f := range set {
			if strings.HasSuffix(f, "=") {
				if name == strings.TrimSuffix(f, "=") {
					return true, !hasValue
				}
			} else if a == f {
				return true, false
			}
		}
		return false, false
	}
	afterDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" && !afterDash {
			afterDash = true
			continue
		}
		if !afterDash {
			if ok, next := match(cargoBuildFlags, a); ok {
				build = append(build, a)
				if next && i+1 < len(args) {
					i++
					build = append(build, args[i])
				}
				continue
			}
			return nil, nil, "cargo test argument " + a + " cannot be reproduced by the recording"
		}
		if ok, next := match(cargoTestFlags, a); ok {
			test = append(test, a)
			if next && i+1 < len(args) {
				i++
				test = append(test, args[i])
			}
			continue
		}
		return nil, nil, "cargo test binary argument " + a + " cannot be reproduced by the recording"
	}
	return build, test, ""
}

// runnerKeyValid reports whether k is a runner_args/runner_env key: "<runner>" or "<runner>@<project directory>".
func runnerKeyValid(k string) bool {
	run, proj, at := strings.Cut(k, "@")
	if !rules.ValidRunnerName(run) {
		return false
	}
	return !at || rules.NormRunnerProject(proj) != ""
}

// analysisKeys returns the runner key of each test unit of ecosystem eco in an analysis (only units that have one).
func (ix *Index) analysisKeys(an *analyzed, eco string) map[string]string {
	var out map[string]string
	for _, a := range an.Analyses {
		for _, u := range a.Tests {
			if u.Eco != eco {
				continue
			}
			if k := ix.runnerSetupOf(an.Rules, u.Runner, u.Project).key; k != "" {
				if out == nil {
					out = map[string]string{}
				}
				out[u.ID] = k
			}
		}
	}
	return out
}

// attachRunnerSetup populates RunnerArgs, RunnerEnv, and Launcher on each selected test unit from Options and bgraph.toml.
func (ix *Index) attachRunnerSetup(rf *rules.File, headTree tree.Tree, sel *model.Selection) {
	for i := range sel.Tests {
		run, proj := sel.Tests[i].Runner, sel.Tests[i].Project
		s := ix.runnerSetupOf(rf, run, proj)
		if len(s.args) > 0 {
			sel.Tests[i].RunnerArgs = slices.Clone(s.args)
		}
		if len(s.env) > 0 {
			sel.Tests[i].RunnerEnv = slices.Clone(s.env)
		}
		if l := ix.runnerLauncherOf(rf, headTree, run, proj); l != "" {
			sel.Tests[i].Launcher = l
		}
	}
}

func (ix *Index) runnerLauncherOf(rf *rules.File, headTree tree.Tree, run, proj string) string {
	switch run {
	case "cargo":
		switch rf.RustRunner() {
		case rules.RustRunnerNextest:
			return rules.RustRunnerNextest
		case rules.RustRunnerCargo:
			return rules.RustRunnerCargo
		case rules.RustRunnerAuto:
			if hasNextestInTree(headTree, proj) {
				return rules.RustRunnerNextest
			}
		}
	case "pytest", "django", "unittest":
		return pythonLauncherOf(rf, run, proj)
	}
	return ""
}

func hasNextestInTree(t tree.Tree, proj string) bool {
	if t == nil {
		return false
	}
	d := rules.NormRunnerProject(proj)
	if d == "" {
		d = "."
	}
	for {
		cfg := ".config/nextest.toml"
		if d != "." {
			cfg = d + "/.config/nextest.toml"
		}
		if t.Has(cfg) {
			return true
		}
		if d == "." || d == "/" || d == "" {
			return false
		}
		d = path.Dir(d)
	}
}

func pythonLauncherOf(rf *rules.File, run, proj string) string {
	if rf == nil {
		return ""
	}
	tbl := rf.RunnerLauncherTable()
	if len(tbl) > 0 {
		p := rules.NormRunnerProject(proj)
		if p != "" {
			if v, ok := tbl[run+"@"+p]; ok {
				return v
			}
			if v, ok := tbl["python@"+p]; ok {
				return v
			}
		}
		if v, ok := tbl[run]; ok {
			return v
		}
		if v, ok := tbl["python"]; ok {
			return v
		}
	}
	return rf.PythonLauncher()
}
