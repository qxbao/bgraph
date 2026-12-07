package evalkit

import (
	"bufio"
	"context"
	_ "embed"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Elixir T2: one-token bugs are seeded into the `.ex` files of each Mix project at R (not test/, deps/, _build/, config/ or priv/);
// `mix compile` decides nocompile; the whole suite runs with `mix test` in every listed project (an umbrella root runs all its apps)
// with an extra ExUnit formatter (t2_exunit_formatter.exs, required into the VM before Mix starts) that writes one line per test and
// module. A unit is a test file (repo-relative path, bgraph's Mix unit ID); it is red when one of its tests fails or its module's
// setup_all fails.

//go:embed t2_exunit_formatter.exs
var exunitFormatter []byte

type elixirSuite struct {
	r    T2Repo
	cfg  *T2Config
	root string
}

func (r T2Repo) buildOracleElixir(ctx context.Context, cfg *T2Config, store *OracleStore, have map[string]T2Record) error {
	return r.buildOracleNative(ctx, cfg, store, have, &elixirSuite{r: r, cfg: cfg, root: filepath.Join(cfg.Dir, r.Dir)})
}

func (s *elixirSuite) env() []string {
	return append([]string{"MIX_ENV=test", "ELIXIR_ERL_OPTIONS=+fnu"}, s.r.Env...)
}

func (s *elixirSuite) prepare(ctx context.Context) error {
	for _, p := range s.r.t2Packages() {
		out, to, err := runGroup(ctx, filepath.Join(s.root, filepath.FromSlash(p)), s.env(), 20*time.Minute, "mix", "deps.get")
		if err != nil || to {
			return fmt.Errorf("%s: mix deps.get: %v (timeout=%v) %s", p, err, to, tailOf(out, 800))
		}
		out, to, err = runGroup(ctx, filepath.Join(s.root, filepath.FromSlash(p)), s.env(), 30*time.Minute, "mix", "compile")
		if err != nil || to {
			return fmt.Errorf("%s: mix compile at R: %v (timeout=%v) %s", p, err, to, tailOf(out, 800))
		}
	}
	return nil
}

// elixirMutable: a .ex file inside one of the projects, outside test/, deps/, _build/, config/, priv/ and hidden directories.
func elixirMutable(f string, pkgs []string) bool {
	if !strings.HasSuffix(f, ".ex") {
		return false
	}
	for _, seg := range strings.Split(path.Dir(f), "/") {
		switch {
		case seg == "test" || seg == "deps" || seg == "_build" || seg == "config" || seg == "priv" || seg == "node_modules":
			return false
		case strings.HasPrefix(seg, ".") && seg != ".":
			return false
		}
	}
	for _, p := range pkgs {
		if p == "." || strings.HasPrefix(f, strings.TrimSuffix(p, "/")+"/") {
			return true
		}
	}
	return false
}

func (s *elixirSuite) sources(ctx context.Context) ([]RustMutantSource, error) {
	files, err := s.r.lsTreeAt(ctx, s.root)
	if err != nil {
		return nil, err
	}
	var out []RustMutantSource
	for _, f := range files {
		if !elixirMutable(f, s.r.t2Packages()) || !s.r.includedFile(f) {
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

func (s *elixirSuite) generate(src []RustMutantSource, seed, idPrefix string, n int) []T2Mutant {
	return GenElixirMutants(src, seed, idPrefix, n)
}

func (s *elixirSuite) compiles(ctx context.Context, timeout time.Duration) (bool, string, error) {
	for _, p := range s.r.t2Packages() {
		out, to, err := runGroup(ctx, filepath.Join(s.root, filepath.FromSlash(p)), s.env(), timeout, "mix", "compile")
		if ctx.Err() != nil {
			return false, "", ctx.Err()
		}
		if to {
			if err == errMemoryLimit {
				return false, "", fmt.Errorf("mix compile in %s: %w", p, err)
			}
			return false, "", fmt.Errorf("mix compile timed out in %s", p)
		}
		if err != nil {
			return false, tailOf(out, 600), nil
		}
	}
	return true, "", nil
}

func (s *elixirSuite) run(ctx context.Context, timeout time.Duration) (GoRun, bool, bool, error) {
	run := GoRun{Units: map[string]string{}, Names: map[string][]string{}}
	tmp := filepath.Join(s.cfg.Dir, "tmp", s.r.Dir)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return run, false, false, err
	}
	fmtFile := filepath.Join(tmp, "bgraph_eval_formatter.exs")
	if err := os.WriteFile(fmtFile, exunitFormatter, 0o644); err != nil {
		return run, false, false, err
	}
	deadline := time.Now().Add(timeout)
	for _, p := range s.r.t2Packages() {
		res := filepath.Join(tmp, "exunit-results.tsv")
		os.Remove(res)
		left := time.Until(deadline)
		if left <= 0 {
			return run, false, true, nil
		}
		dir := filepath.Join(s.root, filepath.FromSlash(p))
		out, to, err := runGroup(ctx, dir, append(s.env(), "BGRAPH_EVAL_RESULTS="+res), left,
			"elixir", "-r", fmtFile, "-S", "mix", "test", "--formatter", "ExUnit.CLIFormatter", "--formatter", "BgraphEval.Formatter")
		if ctx.Err() != nil {
			return run, false, false, ctx.Err()
		}
		if to {
			if err == errMemoryLimit {
				run.Detail = err.Error()
			}
			return run, false, true, nil
		}
		b, _ := os.ReadFile(res)
		suites := parseExUnitResults(s.root, string(b), &run)
		if suites == 0 {
			if reElixirCompileError.MatchString(out) {
				run.Detail = tailOf(out, 600)
				return run, true, false, nil
			}
			run.Detail = fmt.Sprintf("%s: mix test reported no finished suite (%v): %s", p, err, tailOf(out, 600))
			return run, false, false, nil
		}
	}
	for _, n := range run.Names {
		sort.Strings(n)
	}
	return run, false, false, nil
}

// parseExUnitResults folds the formatter's lines (`T<TAB>status<TAB>file<TAB>name`, `M<TAB>status<TAB>file<TAB>module`,
// `S<TAB>done`) into run, with files relative to root. It returns the number of finished suites.
func parseExUnitResults(root, data string, run *GoRun) int {
	suites := 0
	rootReal := root
	if r, err := filepath.EvalSymlinks(root); err == nil {
		rootReal = r
	}
	rel := func(f string) string {
		if f == "" {
			return ""
		}
		for _, base := range []string{root, rootReal} {
			if r, err := filepath.Rel(base, f); err == nil && !strings.HasPrefix(r, "..") {
				return filepath.ToSlash(r)
			}
		}
		if r, err := filepath.EvalSymlinks(f); err == nil {
			if x, err := filepath.Rel(rootReal, r); err == nil && !strings.HasPrefix(x, "..") {
				return filepath.ToSlash(x)
			}
		}
		return ""
	}
	sc := bufio.NewScanner(strings.NewReader(data))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), "\t", 4)
		if len(parts) < 2 {
			continue
		}
		if parts[0] == "S" {
			suites++
			continue
		}
		if len(parts) < 4 {
			continue
		}
		f := rel(parts[2])
		if f == "" {
			continue
		}
		switch parts[0] {
		case "T":
			switch parts[1] {
			case "passed":
				if run.Units[f] == "" {
					run.Units[f] = "passed"
				}
			case "failed":
				run.Units[f] = "failed"
				run.Names[f] = append(run.Names[f], parts[3])
			}
		case "M":
			if parts[1] == "failed" {
				run.Units[f] = "failed"
				run.Names[f] = append(run.Names[f], parts[3]+" (setup_all)")
			}
		}
	}
	return suites
}

// reElixirCompileError matches the compiler's error report in `mix test` output (a test file or the project does not compile).
var reElixirCompileError = regexp.MustCompile(`== Compilation error in file|\*\* \((CompileError|SyntaxError|TokenMissingError|MismatchedDelimiterError)\)`)
