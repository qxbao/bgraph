package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/runner"
)

func gitEnvFor(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "gitconfig")
	os.WriteFile(empty, nil, 0o644)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	for _, k := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+k+"_NAME", "t")
		t.Setenv("GIT_"+k+"_EMAIL", "t@example.com")
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCLIAffectedAndCommand(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "package.json", `{"name":"p","devDependencies":{"vitest":"^1.0.0"}}`)
	write(t, root, "src/a.ts", "export const a = 1\n")
	write(t, root, "src/a.test.ts", "import { a } from './a'\nconsole.log(a)\n")
	write(t, root, "src/b.test.ts", "console.log('b')\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "init")
	write(t, root, "src/a.ts", "export const a = 2\n")

	var out, errb bytes.Buffer
	if code := run([]string{"affected", "--root", root, "--base", "HEAD", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("affected: %d %s", code, errb.String())
	}
	var sel model.Selection
	if err := json.Unmarshal(out.Bytes(), &sel); err != nil {
		t.Fatalf("json: %v\n%s", err, out.String())
	}
	var units []string
	for _, x := range sel.Tests {
		units = append(units, x.Unit)
	}
	has := func(u string) bool {
		for _, x := range units {
			if x == u {
				return true
			}
		}
		return false
	}
	if !has("src/a.test.ts") || has("src/b.test.ts") {
		t.Fatalf("wrong selection: scope=%s units=%v widening=%v", sel.Scope, units, sel.Widening)
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"command", "--root", root, "--base", "HEAD"}, &out, &errb); code != 0 {
		t.Fatalf("command: %d %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "npx vitest run src/a.test.ts") || strings.Contains(out.String(), "b.test.ts") {
		t.Fatalf("command output: %s", out.String())
	}

	out.Reset()
	if code := run([]string{"explain", "--root", root, "--base", "HEAD", "src/a.test.ts"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "src/a.test.ts") {
		t.Fatalf("explain: %d %s", code, out.String())
	}
	out.Reset()
	if code := run([]string{"index", "--root", root}, &out, &errb); code != 0 {
		t.Fatalf("index: %d %s", code, errb.String())
	}
	if code := run([]string{"unresolved", "--root", root}, &out, &errb); code != 0 {
		t.Fatalf("unresolved: %d %s", code, errb.String())
	}
}

func TestCLIUsage(t *testing.T) {
	var o, e bytes.Buffer
	if run(nil, &o, &e) != 2 || run([]string{"bogus"}, &o, &e) != 2 || run([]string{"audit"}, &o, &e) != 2 ||
		run([]string{"unresolved", "--class", "x"}, &o, &e) != 2 || run([]string{"version"}, &o, &e) != 0 {
		t.Fatal("wrong exit code")
	}
}

func TestCLIDynamicUsage(t *testing.T) {
	for _, args := range [][]string{{"dynamic"}, {"dynamic", "bogus"}, {"dynamic", "import"}, {"dynamic", "status", "x"},
		{"affected", "--dynamic=maybe"}, {"record", "extra"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2 (%s)", args, code, errb.String())
		}
	}
	for _, args := range [][]string{{"record", "--help"}, {"dynamic", "status", "--help"}, {"affected", "--help"}, {"audit", "--help"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 0 {
			t.Errorf("%v: exit %d (%s)", args, code, errb.String())
		}
		if !strings.Contains(errb.String(), "-dart ") || !strings.Contains(errb.String(), "-flutter ") {
			t.Errorf("%v: help missing -dart/-flutter flags:\n%s", args, errb.String())
		}
	}
}

func TestCLIVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version"} {
		var o, e bytes.Buffer
		if code := run([]string{arg}, &o, &e); code != 0 || !strings.HasPrefix(o.String(), "bgraph ") || strings.TrimSpace(o.String()) == "bgraph" {
			t.Errorf("%s: exit %d, output %q", arg, code, o.String())
		}
	}
}

func TestCLIRustDynamicStatus(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	isolateUserCache(t)
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "Cargo.toml", "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
	write(t, root, "src/lib.rs", "pub fn add(a: i32, b: i32) -> i32 { a + b }\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "init")

	var out, errb bytes.Buffer
	if code := run([]string{"dynamic", "status", "--root", root, "--eco", "rust", "--cargo", "no-such-cargo-bgraph", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("dynamic status --eco rust: exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), `"eco": "rust"`) || !strings.Contains(out.String(), `"env_error"`) {
		t.Fatalf("unexpected dynamic status JSON: %s", out.String())
	}
}

func TestCLIExplainCommandIndexUnresolvedDependentsParity(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	isolateUserCache(t)

	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "package.json", `{"name":"p","devDependencies":{"vitest":"^1.0.0"}}`)
	write(t, root, "src/a.ts", "export const a = 1\n")
	write(t, root, "src/b.ts", "export const b = 1\n")
	write(t, root, "src/a.test.ts", "import { a } from './a'\nconsole.log(a)\n")
	write(t, root, "src/b.test.ts", "import { b } from './b'\nconsole.log(b)\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "c1")
	c1 := gitRev(t, root, "HEAD")

	// Commit c2 changes only src/a.ts.
	write(t, root, "src/a.ts", "export const a = 2\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "c2")
	c2 := gitRev(t, root, "HEAD")

	// Commit c3 changes only src/b.ts; working tree adds an unresolved dynamic import in src/dyn.ts.
	write(t, root, "src/b.ts", "export const b = 2\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "c3")
	write(t, root, "src/dyn.ts", "export const load = (x: string) => import(x)\n")

	// 1. explain --base c1 --head c2 --json (ignores c3 and working tree).
	code, out, errs := runCLI("explain", "--root", root, "--base", c1, "--head", c2, "--json", "src/a.test.ts")
	if code != 0 {
		t.Fatalf("explain --head --json: exit %d\n%s", code, errs)
	}
	var exp explainJSON
	if err := json.Unmarshal([]byte(out), &exp); err != nil {
		t.Fatalf("explain json: %v\n%s", err, out)
	}
	if exp.Scope != model.TierGraph || exp.Base != c1 || exp.Head != c2 || len(exp.Lines) == 0 || !strings.Contains(exp.Lines[0], "src/a.test.ts is selected because") {
		t.Errorf("explain json = %+v", exp)
	}

	// explain --failed selects and explains previously_failed unit.
	code, out, errs = runCLI("explain", "--root", root, "--base", c1, "--head", c2, "--failed", "src/b.test.ts", "src/b.test.ts")
	if code != 0 || !strings.Contains(out, "previously_failed") {
		t.Fatalf("explain --failed: exit %d\nout: %s\nerr: %s", code, out, errs)
	}

	// 2. command --base c1 --head c2 and --failed and --full-threshold.
	code, out, errs = runCLI("command", "--root", root, "--base", c1, "--head", c2)
	if code != 0 || !strings.Contains(out, "src/a.test.ts") || strings.Contains(out, "src/b.test.ts") {
		t.Fatalf("command --head: exit %d\nout: %s\nerr: %s", code, out, errs)
	}
	code, out, errs = runCLI("command", "--root", root, "--base", c1, "--head", c2, "--failed", "src/b.test.ts")
	if code != 0 || !strings.Contains(out, "src/a.test.ts") || !strings.Contains(out, "src/b.test.ts") {
		t.Fatalf("command --failed: exit %d\nout: %s\nerr: %s", code, out, errs)
	}
	code, out, errs = runCLI("command", "--root", root, "--base", c1, "--head", c2, "--full-threshold", "0.25", "--json")
	if code != 0 {
		t.Fatalf("command --full-threshold: exit %d\n%s", code, errs)
	}
	var plan runner.Plan
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatalf("plan json: %v", err)
	}
	if plan.Scope != model.TierFull || len(plan.Commands) != 0 || !strings.Contains(strings.Join(plan.Notes, "\n"), "exceeding threshold 0.25") {
		t.Errorf("threshold plan = %+v", plan)
	}
	if c, _, _ := runCLI("command", "--root", root, "--full-threshold", "1.5"); c != 2 {
		t.Errorf("bad --full-threshold should exit 2, got %d", c)
	}

	// 3. index --rev and --json.
	code, out, errs = runCLI("index", "--root", root, "--rev", c1, "--json")
	if code != 0 {
		t.Fatalf("index --rev --json: exit %d\n%s", code, errs)
	}
	var idx indexJSON
	if err := json.Unmarshal([]byte(out), &idx); err != nil {
		t.Fatalf("index json: %v", err)
	}
	if idx.Rev != c1 || idx.Files != 5 || idx.TestUnits != 2 || idx.Unresolved != 0 {
		t.Errorf("index at c1 = %+v", idx)
	}

	// 4. unresolved --json on worktree vs --rev HEAD.
	code, out, errs = runCLI("unresolved", "--root", root, "--json")
	if code != 0 {
		t.Fatalf("unresolved --json: exit %d\n%s", code, errs)
	}
	var unresWT []unresolvedJSON
	if err := json.Unmarshal([]byte(out), &unresWT); err != nil {
		t.Fatalf("unresolved wt json: %v", err)
	}
	if len(unresWT) != 1 || unresWT[0].File != "src/dyn.ts" || unresWT[0].Suggest == "" {
		t.Errorf("unresolved wt = %+v", unresWT)
	}
	code, out, errs = runCLI("unresolved", "--root", root, "--rev", "HEAD", "--json")
	if code != 0 {
		t.Fatalf("unresolved --rev HEAD --json: exit %d\n%s", code, errs)
	}
	var unresHead []unresolvedJSON
	if err := json.Unmarshal([]byte(out), &unresHead); err != nil || len(unresHead) != 0 {
		t.Errorf("unresolved HEAD = %+v (%v)", unresHead, err)
	}

	// 5. dependents (text, --json, --rev, and missing args).
	code, out, errs = runCLI("dependents", "--root", root, "src/a.ts", "src/missing.ts")
	if code != 0 {
		t.Fatalf("dependents text: exit %d\n%s", code, errs)
	}
	for _, want := range []string{"queried: src/a.ts, src/missing.ts", "not in graph: src/missing.ts", "[test] src/a.test.ts", "unresolved imports in scope: 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("dependents text missing %q:\n%s", want, out)
		}
	}
	code, out, errs = runCLI("dependents", "--root", root, "--rev", c1, "--json", "src/a.ts")
	if code != 0 {
		t.Fatalf("dependents --rev --json: exit %d\n%s", code, errs)
	}
	var depRes bgraph.DependentsResult
	if err := json.Unmarshal([]byte(out), &depRes); err != nil {
		t.Fatalf("dependents json: %v", err)
	}
	if len(depRes.Tests) != 1 || depRes.Tests[0].Unit != "src/a.test.ts" || len(depRes.Unresolved) != 0 {
		t.Errorf("dependents at c1 = %+v", depRes)
	}
	if c, _, _ := runCLI("dependents", "--root", root); c != 2 {
		t.Errorf("dependents with 0 args should exit 2, got %d", c)
	}

	// 6. explain on TierFull selection (Dockerfile added in working tree).
	write(t, root, "Dockerfile", "FROM scratch\n")
	code, out, errs = runCLI("explain", "--root", root, "--base", "HEAD", "src/a.test.ts")
	if code != 0 {
		t.Fatalf("explain full: exit %d\n%s", code, errs)
	}
	if !strings.Contains(out, "scope is full") || !strings.Contains(out, "global_input  Dockerfile") || strings.Contains(out, "no selected test is related") {
		t.Errorf("explain full output:\n%s", out)
	}
}

func gitRev(t *testing.T, dir, rev string) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", rev)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse %s: %v\n%s", rev, err, out)
	}
	return strings.TrimSpace(string(out))
}

// From a subdirectory of the repository, `dependents` takes relative paths from the current directory, as git does.
func TestCLIDependentsRelativeToCwd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	isolateUserCache(t)
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "package.json", `{"name":"p","devDependencies":{"vitest":"^1.0.0"}}`)
	write(t, root, "src/a.ts", "export const a = 1\n")
	write(t, root, "src/a.test.ts", "import { a } from './a'\nconsole.log(a)\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "init")

	t.Chdir(filepath.Join(root, "src"))
	code, out, errs := runCLI("dependents", "--json", "a.ts")
	if code != 0 {
		t.Fatalf("dependents: exit %d\n%s", code, errs)
	}
	var res bgraph.DependentsResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	if len(res.Missing) != 0 || !slices.Equal(res.Files, []string{"src/a.ts"}) || len(res.Tests) != 1 {
		t.Errorf("dependents a.ts from src/ = files %v, missing %v, tests %v", res.Files, res.Missing, res.Tests)
	}
}

// `index` and `doctor` report the same unit and unresolved counts: a stale [[dynamic]] declaration is not an unresolved
// import for either.
func TestCLIIndexDoctorCountsAgree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	isolateUserCache(t)
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "package.json", `{"name":"p","devDependencies":{"vitest":"^1.0.0"}}`)
	write(t, root, "src/a.test.ts", "console.log(1)\n")
	write(t, root, "pyproject.toml", "[tool.pytest.ini_options]\n")
	write(t, root, "tests/test_ok.py", "def test_ok(): pass\n")
	write(t, root, "bgraph.toml", "[[dynamic]]\nfile = \"gone.py\"\nnone = true\nreason = \"removed\"\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "init")

	code, out, errs := runCLI("index", "--root", root, "--json")
	if code != 0 {
		t.Fatalf("index: exit %d\n%s", code, errs)
	}
	var idx indexJSON
	if err := json.Unmarshal([]byte(out), &idx); err != nil {
		t.Fatalf("index json: %v\n%s", err, out)
	}
	code, out, errs = runCLI("doctor", "--root", root, "--json")
	if code != 0 {
		t.Fatalf("doctor: exit %d\n%s", code, errs)
	}
	var rep bgraph.DoctorReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("doctor json: %v\n%s", err, out)
	}
	if rep.Index == nil || idx.TestUnits != rep.Index.TestUnits || idx.Unresolved != rep.Index.Unresolved || idx.Unresolved != 0 {
		t.Errorf("index test_units=%d unresolved=%d, doctor index %+v", idx.TestUnits, idx.Unresolved, rep.Index)
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "gone.py") {
		t.Errorf("doctor should still warn about the stale declaration: %v", rep.Warnings)
	}
}

func TestCLICommandRunnerArgsAndNoRunnerArgs(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	isolateUserCache(t)
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "pyproject.toml", "[tool.pytest.ini_options]\n")
	write(t, root, "src/core.py", "V = 1\n")
	write(t, root, "tests/test_core.py", "from src.core import V\ndef test_c(): assert V == 1\n")
	write(t, root, "services/api/pyproject.toml", "[tool.pytest.ini_options]\n")
	write(t, root, "services/api/handler.py", "H = 1\n")
	write(t, root, "services/api/test_handler.py", "from handler import H\ndef test_h(): assert H == 1\n")
	write(t, root, "bgraph.toml", `[runner_args]
pytest = ["-q"]
"pytest@services/api" = ["-m", "not slow"]

[runner_env]
"pytest@services/api" = ["API_MODE=test '1'"]
`)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "init")
	write(t, root, "src/core.py", "V = 2\n")
	write(t, root, "services/api/handler.py", "H = 2\n")

	var out, errb bytes.Buffer
	if code := run([]string{"command", "--root", root, "--base", "HEAD"}, &out, &errb); code != 0 {
		t.Fatalf("command: %d %s", code, errb.String())
	}
	got := out.String()
	wantRoot := "python -m pytest --rootdir . -c pyproject.toml tests/test_core.py -q"
	wantAPI := `(cd services/api && API_MODE='test '\''1'\''' python -m pytest --rootdir . -c pyproject.toml test_handler.py -m 'not slow')`
	if !strings.Contains(got, wantRoot+"\n") || !strings.Contains(got, wantAPI+"\n") {
		t.Fatalf("unexpected CLI command output:\n%s\nwant %q and %q", got, wantRoot, wantAPI)
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"command", "--root", root, "--base", "HEAD", "--no-runner-args"}, &out, &errb); code != 0 {
		t.Fatalf("command --no-runner-args: %d %s", code, errb.String())
	}
	raw := out.String()
	if strings.Contains(raw, "API_MODE=") || strings.Contains(raw, "not slow") || strings.Contains(raw, " -q") {
		t.Fatalf("--no-runner-args did not omit runner setup:\n%s", raw)
	}
}

func TestCLISkipNoop(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	isolateUserCache(t)
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "go.mod", "module example.com/demo\n\ngo 1.22\n")
	write(t, root, "pkg/a.go", "package pkg\n\n// comment v1\nfunc V() int { return 1 }\n")
	write(t, root, "pkg/a_test.go", "package pkg\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) { _ = V() }\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "init")

	write(t, root, "pkg/a.go", "package pkg\n\n// comment v2\nfunc V() int { return 1 }\n")

	// Default: selects go:pkg.
	var out, errb bytes.Buffer
	if code := run([]string{"affected", "--root", root, "--base", "HEAD"}, &out, &errb); code != 0 {
		t.Fatalf("affected default: exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "go:pkg") {
		t.Fatalf("default affected should select go:pkg, got:\n%s", out.String())
	}

	// --skip-noop: skips go:pkg and surfaces noop_files in JSON + text.
	out.Reset()
	errb.Reset()
	if code := run([]string{"affected", "--root", root, "--base", "HEAD", "--skip-noop", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("affected --skip-noop --json: exit %d stderr=%s", code, errb.String())
	}
	if strings.Contains(out.String(), "go:pkg") || !strings.Contains(out.String(), `"noop_files"`) || !strings.Contains(out.String(), `"pkg/a.go"`) {
		t.Fatalf("unexpected affected --skip-noop JSON:\n%s", out.String())
	}

	// explain --skip-noop: explains why pkg/a.go was skipped.
	out.Reset()
	errb.Reset()
	if code := run([]string{"explain", "--root", root, "--base", "HEAD", "--skip-noop", "pkg/a.go"}, &out, &errb); code != 0 {
		t.Fatalf("explain --skip-noop: exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "semantic no-op") {
		t.Fatalf("unexpected explain --skip-noop output:\n%s", out.String())
	}
}
