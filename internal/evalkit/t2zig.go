package evalkit

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/eco/zig"
	"github.com/qxbao/bgraph/internal/model"
)

// Zig T2: one-token bugs are seeded into the non-test code of the `.zig` files at R (not build.zig, test blocks, or files under
// test/, tests/, example(s)/, bench(mark)/ and cache directories). The oracle's unit is a test step of a Zig project: each listed
// step (manifest `steps`, or every step whose name starts with "test" in `zig build -l`) runs alone with `zig build <step>`; a step
// is red when it fails, and a compile error (`file.zig:L:C: error:`) makes the mutant nocompile.
//
// Steps aggregate: `test` usually depends on `test-foo`, so a bug can turn several steps red. bgraph's commands catch the mutant
// when at least one red step is selected (or the whole project is), so zigMissed reports a violation only when no red step is
// covered; red steps are recorded as "<project dir>#<step>".

type zigSuite struct {
	r     T2Repo
	cfg   *T2Config
	root  string
	steps map[string][]string // project dir -> test steps
}

func (r T2Repo) buildOracleZig(ctx context.Context, cfg *T2Config, store *OracleStore, have map[string]T2Record) error {
	return r.buildOracleNative(ctx, cfg, store, have, &zigSuite{r: r, cfg: cfg, root: filepath.Join(cfg.Dir, r.Dir)})
}

func (s *zigSuite) env() []string { return s.r.Env }

var reZigStepLine = regexp.MustCompile(`^\s{2}(\S+)`)

// parseZigSteps returns the steps listed by `zig build -l` whose name starts with "test".
func parseZigSteps(out string) []string {
	var steps []string
	for _, l := range strings.Split(out, "\n") {
		m := reZigStepLine.FindStringSubmatch(l)
		if m == nil || !strings.HasPrefix(m[1], "test") {
			continue
		}
		steps = append(steps, m[1])
	}
	sort.Strings(steps)
	return dedup(steps)
}

func (s *zigSuite) prepare(ctx context.Context) error {
	s.steps = map[string][]string{}
	for _, p := range s.r.t2Packages() {
		dir := filepath.Join(s.root, filepath.FromSlash(p))
		out, to, err := runGroup(ctx, dir, s.env(), 20*time.Minute, "zig", "build", "--fetch")
		if err != nil || to {
			return fmt.Errorf("%s: zig build --fetch: %v (timeout=%v) %s", p, err, to, tailOf(out, 800))
		}
		if len(s.r.Steps) > 0 {
			s.steps[p] = s.r.Steps
			continue
		}
		out, to, err = runGroup(ctx, dir, s.env(), 10*time.Minute, "zig", "build", "-l")
		if err != nil || to {
			return fmt.Errorf("%s: zig build -l: %v (timeout=%v) %s", p, err, to, tailOf(out, 800))
		}
		s.steps[p] = parseZigSteps(out)
		if len(s.steps[p]) == 0 {
			return fmt.Errorf("%s: no test step in `zig build -l`: %s", p, tailOf(out, 800))
		}
	}
	return nil
}

// zigMutable: a .zig source that is not a build script and not under a test, example, benchmark or cache directory.
func zigMutable(f string) bool {
	if !strings.HasSuffix(f, ".zig") || path.Base(f) == "build.zig" {
		return false
	}
	for _, seg := range strings.Split(path.Dir(f), "/") {
		switch seg {
		case "test", "tests", "example", "examples", "bench", "benches", "benchmark", "benchmarks", "zig-cache", ".zig-cache", "zig-out", "zig-pkg":
			return false
		}
		if strings.HasPrefix(seg, ".") && seg != "." {
			return false
		}
	}
	return true
}

func (s *zigSuite) sources(ctx context.Context) ([]RustMutantSource, error) {
	files, err := s.r.lsTreeAt(ctx, s.root)
	if err != nil {
		return nil, err
	}
	var out []RustMutantSource
	for _, f := range files {
		if !zigMutable(f) || !s.r.includedFile(f) {
			continue
		}
		b, oid, err := s.r.blob(ctx, s.root, f)
		if err != nil {
			return nil, err
		}
		out = append(out, RustMutantSource{Path: f, Blob: oid, Data: b})
	}
	return out, nil
}

func (s *zigSuite) generate(src []RustMutantSource, seed, idPrefix string, n int) []T2Mutant {
	return GenZigMutants(src, seed, idPrefix, n)
}

// compiles: Zig reports compile errors from the step runs (only code a test reaches is analysed).
func (s *zigSuite) compiles(context.Context, time.Duration) (bool, string, error) {
	return true, "", nil
}

var reZigCompileError = regexp.MustCompile(`(?m)\.zig:\d+:\d+: error: `)

func (s *zigSuite) run(ctx context.Context, timeout time.Duration) (GoRun, bool, bool, error) {
	run := GoRun{Units: map[string]string{}, Names: map[string][]string{}}
	deadline := time.Now().Add(timeout)
	pkgs := s.r.t2Packages()
	for _, p := range pkgs {
		for _, step := range s.steps[p] {
			left := time.Until(deadline)
			if left <= 0 {
				return run, false, true, nil
			}
			out, to, err := runGroup(ctx, filepath.Join(s.root, filepath.FromSlash(p)), s.env(), left, "zig", "build", step, "--summary", "none")
			if ctx.Err() != nil {
				return run, false, false, ctx.Err()
			}
			if to {
				if err == errMemoryLimit {
					run.Detail = err.Error()
				}
				return run, false, true, nil
			}
			if reZigCompileError.MatchString(out) {
				run.Detail = tailOf(out, 600)
				return run, true, false, nil
			}
			id := zigRedID(p, step)
			if err != nil {
				run.Units[id] = "failed"
				run.Names[id] = append(run.Names[id], zigFailedTests(out)...)
				if run.Detail == "" {
					run.Detail = tailOf(out, 400)
				}
			} else {
				run.Units[id] = "passed"
			}
		}
	}
	return run, false, false, nil
}

var reZigFailedTest = regexp.MustCompile(`error: '([^']+)' failed`)

// zigFailedTests extracts the failed test names from a test run's output.
func zigFailedTests(out string) []string {
	var names []string
	for _, m := range reZigFailedTest.FindAllStringSubmatch(out, -1) {
		names = append(names, m[1])
	}
	sort.Strings(names)
	return dedup(names)
}

// zigRedID names the oracle unit of step in project dir p.
func zigRedID(p, step string) string { return path.Clean(p) + "#" + step }

// zigCoversStep reports whether sel runs step of project dir p: a selected zig-build unit of that project lists the step, or the
// project is selected whole (`zig build test` runs the project's aggregate step).
func zigCoversStep(sel model.Selection, p, step string) bool {
	p = path.Clean(p)
	for _, u := range sel.Tests {
		if u.Runner != zig.RunnerZigBuild && u.Runner != zig.RunnerZigTest {
			continue
		}
		dir, target, ok := zig.ParseUnitID(u.Unit)
		if !ok {
			continue
		}
		if path.Clean(dir) != p && !(u.Whole && (u.Project == "." || under(p, u.Project))) {
			continue
		}
		if u.Whole || target == "" {
			if step == "test" {
				return true
			}
			continue
		}
		if u.Runner != zig.RunnerZigBuild {
			continue
		}
		steps := strings.Fields(u.Package)
		if len(steps) == 0 {
			steps = []string{"test"}
		}
		for _, s := range steps {
			if s == step {
				return true
			}
		}
	}
	return false
}

// zigMissed returns the red steps when none of them is run by the selection (bgraph's commands would pass), nil otherwise.
func zigMissed(sel model.Selection, red []string) []string {
	if sel.Scope == model.TierFull {
		return nil
	}
	for _, id := range red {
		p, step, ok := strings.Cut(id, "#")
		if ok && zigCoversStep(sel, p, step) {
			return nil
		}
	}
	return append([]string(nil), red...)
}
