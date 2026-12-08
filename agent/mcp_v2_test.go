package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
)

func initGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	for _, k := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+k+"_NAME", "t")
		t.Setenv("GIT_"+k+"_EMAIL", "t@example.com")
	}
	root := t.TempDir()
	runGit(t, root, "init", "-q", "-b", "main")
	for rel, c := range files {
		write(t, root, rel, c)
	}
	if len(files) > 0 {
		runGit(t, root, "add", "-A")
		runGit(t, root, "commit", "-q", "-m", "init")
	}
	return root
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestCompactModePayloadReduction(t *testing.T) {
	files := map[string]string{
		"package.json":        `{"name":"compact-bench","devDependencies":{"vitest":"^1.0.0"}}`,
		"src/core/config.ts":  "export const version = 1\n",
		"src/domain/model.ts": "import { version } from '../core/config'\nexport const modelVersion = version\n",
		"src/svc/handler.ts":  "import { modelVersion } from '../domain/model'\nexport const handle = () => modelVersion\n",
		"src/api/router.ts":   "import { handle } from '../svc/handler'\nexport const route = () => handle()\n",
		"src/dyn/loader.ts":   "export async function loadPlugin(name: string) { return import(name) }\n",
	}
	const numTests = 60
	for i := 0; i < numTests; i++ {
		files[fmt.Sprintf("src/api/endpoint_%02d.test.ts", i)] = "import { route } from './router'\nconsole.log(route())\n"
	}
	root := initGitRepo(t, files)
	write(t, root, "src/core/config.ts", "export const version = 2\n")

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	tools := NewTools(ix)

	// 1. affected_tests: full vs compact
	fullAffRes, err := tools.Call(ctx, ToolAffected, json.RawMessage(`{"base":"HEAD"}`))
	if err != nil {
		t.Fatal(err)
	}
	compactAffRes, err := tools.Call(ctx, ToolAffected, json.RawMessage(`{"base":"HEAD","compact":true}`))
	if err != nil {
		t.Fatal(err)
	}
	fullAffJSON, err := json.Marshal(fullAffRes.Structured)
	if err != nil {
		t.Fatal(err)
	}
	compactAffJSON, err := json.Marshal(compactAffRes.Structured)
	if err != nil {
		t.Fatal(err)
	}
	affSavingPct := 100.0 * (1.0 - float64(len(compactAffJSON))/float64(len(fullAffJSON)))
	affTextSavingPct := 100.0 * (1.0 - float64(len(compactAffRes.Text))/float64(len(fullAffRes.Text)))
	t.Logf("affected_tests (60 tests, 4-hop chain): full JSON=%d B, compact JSON=%d B (%.1f%% reduction); full Text=%d B, compact Text=%d B (%.1f%% reduction)",
		len(fullAffJSON), len(compactAffJSON), affSavingPct, len(fullAffRes.Text), len(compactAffRes.Text), affTextSavingPct)

	if affSavingPct < 55.0 {
		t.Errorf("affected_tests compact JSON reduction = %.1f%% (%d -> %d B), want >= 55%%", affSavingPct, len(fullAffJSON), len(compactAffJSON))
	}
	if !strings.Contains(string(fullAffJSON), `"reasons"`) || !strings.Contains(string(fullAffJSON), `"files"`) {
		t.Fatalf("full affected_tests missing reasons/files: %s", fullAffJSON)
	}
	// compact keeps the keys (the output schema requires them) but nulls them.
	if strings.Contains(string(compactAffJSON), `"reasons":[`) || strings.Contains(string(compactAffJSON), `"files":[`) {
		t.Fatalf("compact affected_tests still contains reasons/files: %s", compactAffJSON)
	}
	fullAff := fullAffRes.Structured.(AffectedOutput)
	compactAff := compactAffRes.Structured.(AffectedOutput)
	if compactAff.Scope != fullAff.Scope || compactAff.TestsTotal != numTests || compactAff.WideningTotal != fullAff.WideningTotal ||
		len(compactAff.Widening) != len(fullAff.Widening) || len(compactAff.Tests) != numTests {
		t.Fatalf("compact affected_tests altered counts/widening: full=%+v compact=%+v", fullAff, compactAff)
	}
	if !strings.Contains(compactAffRes.Text, "... 45 more in the structured result") {
		t.Errorf("compact AffectedOutput.Text() did not cap preview at %d lines:\n%s", compactTextLines, compactAffRes.Text)
	}

	// 2. dependents_of: full vs compact (including fail-closed unresolved import in scope)
	fullDepRes, err := tools.Call(ctx, ToolDependents, json.RawMessage(`{"files":["src/core/config.ts"]}`))
	if err != nil {
		t.Fatal(err)
	}
	compactDepRes, err := tools.Call(ctx, ToolDependents, json.RawMessage(`{"files":["src/core/config.ts"],"compact":true}`))
	if err != nil {
		t.Fatal(err)
	}
	fullDepJSON, err := json.Marshal(fullDepRes.Structured)
	if err != nil {
		t.Fatal(err)
	}
	compactDepJSON, err := json.Marshal(compactDepRes.Structured)
	if err != nil {
		t.Fatal(err)
	}
	depSavingPct := 100.0 * (1.0 - float64(len(compactDepJSON))/float64(len(fullDepJSON)))
	depTextSavingPct := 100.0 * (1.0 - float64(len(compactDepRes.Text))/float64(len(fullDepRes.Text)))
	t.Logf("dependents_of (63 dependents, 60 tests, 1 unresolved): full JSON=%d B, compact JSON=%d B (%.1f%% reduction); full Text=%d B, compact Text=%d B (%.1f%% reduction)",
		len(fullDepJSON), len(compactDepJSON), depSavingPct, len(fullDepRes.Text), len(compactDepRes.Text), depTextSavingPct)

	if depSavingPct < 65.0 {
		t.Errorf("dependents_of compact JSON reduction = %.1f%% (%d -> %d B), want >= 65%%", depSavingPct, len(fullDepJSON), len(compactDepJSON))
	}
	if !strings.Contains(string(fullDepJSON), `"chain"`) || !strings.Contains(string(fullDepJSON), `"reasons"`) {
		t.Fatalf("full dependents_of missing chain/reasons: %s", fullDepJSON)
	}
	if strings.Contains(string(compactDepJSON), `"chain":[`) || strings.Contains(string(compactDepJSON), `"reasons":[`) {
		t.Fatalf("compact dependents_of still contains chain/reasons: %s", compactDepJSON)
	}
	fullDep := fullDepRes.Structured.(DependentsOutput)
	compactDep := compactDepRes.Structured.(DependentsOutput)
	if compactDep.DependentsTotal != fullDep.DependentsTotal || compactDep.TestsTotal != fullDep.TestsTotal ||
		compactDep.UnresolvedTotal != 1 || len(compactDep.Unresolved) != 1 {
		t.Fatalf("compact dependents_of lost fail-closed unresolved/counts: full=%+v compact=%+v", fullDep, compactDep)
	}
}

func TestUnresolvedTool(t *testing.T) {
	files := map[string]string{
		"pyproject.toml":       "[tool.pytest.ini_options]\n",
		"pkg/loader.py":        "import importlib\ndef load(x):\n    return importlib.import_module(x)\n",
		"pkg/test_loader.py":   "from pkg.loader import load\ndef test_ok():\n    assert load is not None\n",
		"web/package.json":     `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`,
		"web/vitest.config.ts": "import { defineConfig } from 'vitest/config'\nconst dynAlias = process.env.X ? {'@':'/a'} : {'@':'/b'}\nexport default defineConfig({ resolve: { alias: dynAlias } })\n",
		"web/src/lazy.ts":      "export const load = (p: string) => import(p)\n",
		"web/src/a.test.ts":    "import { load } from './lazy'\nconsole.log(load)\n",
		"web2/package.json":    `{"name":"web2","devDependencies":{"vitest":"^1.0.0"}}`,
		"web2/src/other.ts":    "export const load2 = (p: string) => import(p)\n",
		"web2/src/b.test.ts":   "import { load2 } from './other'\nconsole.log(load2)\n",
		"bgraph.toml":          "[[dynamic]]\nfile = \"pkg/test_loader.py\"\nnone = true\nreason = \"stale declaration for test\"\n",
	}
	root := initGitRepo(t, files)

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	tools := NewTools(ix)

	// Unfiltered working-tree query
	out, err := tools.Unresolved(ctx, UnresolvedInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Rev != "" || out.UnresolvedTotal < 4 {
		t.Fatalf("Unresolved() = %+v", out)
	}
	var sawPyDyn, sawConfig, sawTSRule, sawStaleEmptySuggest bool
	for _, u := range out.Unresolved {
		switch {
		case u.File == "pkg/loader.py" && strings.HasPrefix(u.Suggest, "[[dynamic]]\n"):
			sawPyDyn = true
		case strings.Contains(u.Detail, "config_is_code:") && strings.HasPrefix(u.Suggest, "[[config]]\n"):
			sawConfig = true
		case u.File == "web/src/lazy.ts" && strings.HasPrefix(u.Suggest, "[[rule]]\n"):
			sawTSRule = true
		case u.File == "bgraph.toml" && u.Suggest == "":
			sawStaleEmptySuggest = true
		}
	}
	if !sawPyDyn || !sawConfig || !sawTSRule || !sawStaleEmptySuggest {
		t.Fatalf("expected all suggestion types: pyDyn=%v config=%v tsRule=%v staleEmpty=%v\nitems=%+v",
			sawPyDyn, sawConfig, sawTSRule, sawStaleEmptySuggest, out.Unresolved)
	}
	txt := out.Text()
	if !strings.Contains(txt, "unresolved imports:") || !strings.Contains(txt, "bgraph.toml suggestion:") {
		t.Errorf("UnresolvedOutput.Text() =\n%s", txt)
	}

	// Filter by class + path_prefix (both relative and absolute inside repo) + rev + limit
	pyOnly, err := tools.Unresolved(ctx, UnresolvedInput{Class: "dynamic", PathPrefix: "pkg/", Rev: "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	if pyOnly.Rev == "" || pyOnly.UnresolvedTotal != 1 || pyOnly.Unresolved[0].File != "pkg/loader.py" {
		t.Fatalf("filtered Unresolved = %+v", pyOnly)
	}
	absPrefix, err := tools.Unresolved(ctx, UnresolvedInput{PathPrefix: filepath.Join(root, "web")})
	if err != nil || absPrefix.UnresolvedTotal == 0 {
		t.Fatalf("abs PathPrefix = %+v, err=%v", absPrefix, err)
	}
	for _, u := range absPrefix.Unresolved {
		if !strings.HasPrefix(u.File, "web/") {
			t.Errorf("unexpected file outside web/: %+v", u)
		}
	}

	capped, err := tools.Unresolved(ctx, UnresolvedInput{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !capped.Truncated || len(capped.Unresolved) != 1 || capped.UnresolvedTotal != out.UnresolvedTotal ||
		!strings.Contains(capped.Text(), "TRUNCATED") {
		t.Fatalf("capped Unresolved = %+v", capped)
	}

	// Validation errors
	if _, err := tools.Unresolved(ctx, UnresolvedInput{Class: "bogus"}); err == nil {
		t.Error("invalid class accepted")
	}
	if _, err := tools.Unresolved(ctx, UnresolvedInput{PathPrefix: "../outside"}); err == nil {
		t.Error("escaping path_prefix accepted")
	}
	if _, err := tools.Unresolved(ctx, UnresolvedInput{PathPrefix: filepath.Dir(root)}); err == nil {
		t.Error("outside absolute path_prefix accepted")
	}
}

func TestRepoStatusTool(t *testing.T) {
	ctx := context.Background()

	t.Run("healthy_polyglot_and_eco_filter", func(t *testing.T) {
		root := initGitRepo(t, map[string]string{
			"package.json":   `{"name":"app","devDependencies":{"vitest":"^1.0.0"}}`,
			"src/a.ts":       "export const a = 1\n",
			"src/a.test.ts":  "import { a } from './a'\nconsole.log(a)\n",
			"pyproject.toml": "[tool.pytest.ini_options]\n",
			"py/lib.py":      "X = 1\n",
			"py/test_lib.py": "from py.lib import X\ndef test_x():\n    assert X == 1\n",
			"bgraph.toml":    "[[rule]]\npaths = [\"docs/**\"]\naffects = \"none\"\nreason = \"docs only\"\n\n[dynamic_layer]\necosystems = [\"node\"]\n",
		})
		stateDir := t.TempDir()
		ix, err := bgraph.Open(ctx, root, bgraph.Options{StateDir: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()
		tools := NewTools(ix)

		st, err := tools.RepoStatus(ctx, RepoStatusInput{})
		if err != nil {
			t.Fatal(err)
		}
		if st.Unborn || st.Head == "" || st.DefaultBase == "" || st.StateDir != stateDir {
			t.Fatalf("unexpected repo status header: %+v", st)
		}
		if !st.Config.Present || st.Config.Source != "tracked" || !st.Config.Valid || st.Config.Rules != 1 ||
			!slices.Equal(st.Config.DynamicEcosystems, []string{"node"}) {
			t.Fatalf("unexpected config status: %+v", st.Config)
		}
		if st.Stats.Units != 2 || st.Stats.Files < 6 {
			t.Fatalf("unexpected stats: %+v", st.Stats)
		}
		var ecoNames []string
		for _, e := range st.Ecosystems {
			ecoNames = append(ecoNames, e.Eco)
		}
		if !slices.Contains(ecoNames, "node") || !slices.Contains(ecoNames, "python") {
			t.Fatalf("expected node and python ecosystems, got %v", st.Ecosystems)
		}
		if len(st.Dynamic) < 2 {
			t.Fatalf("expected dynamic status for node and python, got %+v", st.Dynamic)
		}
		text := st.Text()
		if !strings.Contains(text, "bgraph.toml: valid (tracked, rules=1") || !strings.Contains(text, "ecosystems:") || !strings.Contains(text, "dynamic layer:") {
			t.Errorf("RepoStatusOutput.Text() =\n%s", text)
		}

		// Filter to one ecosystem (including a static-only ecosystem with 0 units)
		nodeOnly, err := tools.RepoStatus(ctx, RepoStatusInput{Eco: "node"})
		if err != nil {
			t.Fatal(err)
		}
		if len(nodeOnly.Ecosystems) != 1 || nodeOnly.Ecosystems[0].Eco != "node" || len(nodeOnly.Dynamic) != 1 || nodeOnly.Dynamic[0].Eco != "node" {
			t.Fatalf("node filter = %+v", nodeOnly)
		}
		// A static-only ecosystem (no dynamic layer) has no dynamic entry.
		swiftOnly, err := tools.RepoStatus(ctx, RepoStatusInput{Eco: "swift"})
		if err != nil {
			t.Fatal(err)
		}
		if len(swiftOnly.Ecosystems) != 1 || swiftOnly.Ecosystems[0].Eco != "swift" || len(swiftOnly.Dynamic) != 0 {
			t.Fatalf("swift filter = %+v", swiftOnly)
		}
		// Rust has a dynamic layer: an entry even with no unit.
		rustOnly, err := tools.RepoStatus(ctx, RepoStatusInput{Eco: "rust"})
		if err != nil {
			t.Fatal(err)
		}
		if len(rustOnly.Ecosystems) != 1 || rustOnly.Ecosystems[0].Eco != "rust" || len(rustOnly.Dynamic) != 1 || rustOnly.Dynamic[0].Eco != "rust" {
			t.Fatalf("rust filter = %+v", rustOnly)
		}
		// Elixir has a dynamic layer: an entry even with no unit.
		elixirOnly, err := tools.RepoStatus(ctx, RepoStatusInput{Eco: "elixir"})
		if err != nil {
			t.Fatal(err)
		}
		if len(elixirOnly.Ecosystems) != 1 || elixirOnly.Ecosystems[0].Eco != "elixir" || len(elixirOnly.Dynamic) != 1 || elixirOnly.Dynamic[0].Eco != "elixir" {
			t.Fatalf("elixir filter = %+v", elixirOnly)
		}
		if _, err := tools.RepoStatus(ctx, RepoStatusInput{Eco: "cobol"}); err == nil {
			t.Error("unknown ecosystem accepted")
		}
	})

	t.Run("broken_bgraph_toml_still_reports_index", func(t *testing.T) {
		root := initGitRepo(t, map[string]string{
			"package.json":  `{"name":"broken-cfg","devDependencies":{"vitest":"^1.0.0"}}`,
			"src/a.test.ts": "console.log(1)\n",
			"bgraph.toml":   "unknown_top_key = 123\n",
		})
		ix, err := bgraph.Open(ctx, root, bgraph.Options{StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()
		st, err := NewTools(ix).RepoStatus(ctx, RepoStatusInput{})
		if err != nil {
			t.Fatalf("RepoStatus should not fail on invalid bgraph.toml: %v", err)
		}
		if !st.Config.Present || st.Config.Valid || st.Config.Error == "" {
			t.Fatalf("expected invalid config diagnostic, got %+v", st.Config)
		}
		if st.Stats.Units != 1 || len(st.Ecosystems) != 1 || st.Ecosystems[0].Eco != "node" {
			t.Fatalf("expected fallback index stats despite invalid bgraph.toml, got stats=%+v ecos=%+v", st.Stats, st.Ecosystems)
		}
		if !strings.Contains(st.Text(), "bgraph.toml: INVALID") {
			t.Errorf("Text() should highlight invalid bgraph.toml:\n%s", st.Text())
		}
	})

	t.Run("unborn_head", func(t *testing.T) {
		root := initGitRepo(t, nil)
		write(t, root, "bgraph.toml", "[[rule]]\npaths = [\"*.md\"]\naffects = \"none\"\n")
		ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()
		st, err := NewTools(ix).RepoStatus(ctx, RepoStatusInput{})
		if err != nil {
			t.Fatalf("RepoStatus on unborn HEAD: %v", err)
		}
		if !st.Unborn || !st.Config.Present || st.Config.Source != "local" || !st.Config.Valid || st.Config.Rules != 1 {
			t.Fatalf("unborn status = %+v", st)
		}
		if !strings.Contains(st.Text(), "head: (unborn)") {
			t.Errorf("unborn Text() =\n%s", st.Text())
		}
	})
}

func TestParityOptionsAndStoreWarnings(t *testing.T) {
	root := initGitRepo(t, map[string]string{
		"pyproject.toml":         "[tool.pytest.ini_options]\n",
		"sub/pyproject.toml":     "[tool.pytest.ini_options]\n",
		"sub/app.py":             "X = 1\n",
		"sub/test_one.py":        "from sub.app import X\ndef test_one():\n    assert X == 1\n",
		"sub/test_two.py":        "def test_two():\n    assert True\n",
		"sub/test_long_alpha.py": "from sub.app import X\ndef test_a():\n    assert X == 1\n",
	})
	// Edit sub/app.py and add an untracked agent state file inside sub/.
	write(t, root, "sub/app.py", "X = 2\n")
	write(t, root, "sub/.agent-state/session.json", `{"turn":1}`)

	// Corrupt scan.sqlite in stateDir so scancache.Open records a store warning in ix.Warnings().
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateDir, "scan.sqlite"), []byte("not a sqlite database"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	tools := NewTools(ix)

	if len(ix.Warnings()) == 0 {
		t.Fatalf("expected corrupt scan.sqlite to produce an Index warning")
	}

	// Without exclude, sub/.agent-state/session.json is an unknown/unreferenced file in sub/; with exclude, only sub/app.py counts.
	affExcluded, err := tools.Affected(ctx, AffectedInput{
		Base:    "HEAD",
		Exclude: []string{"sub/.agent-state/**"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if affExcluded.Scope != bgraph.TierGraph || affExcluded.ChangedTotal != 1 || affExcluded.TestsTotal != 2 {
		t.Fatalf("Affected with exclude = %+v", affExcluded)
	}
	if len(affExcluded.Notes) == 0 {
		t.Errorf("expected ix.Warnings() in AffectedOutput.Notes")
	}

	// Explain with PreviouslyFailed + Exclude
	exp, err := tools.Explain(ctx, ExplainInput{
		Target:           "sub/test_two.py",
		Base:             "HEAD",
		PreviouslyFailed: []string{"sub/test_two.py"},
		Exclude:          []string{"sub/.agent-state/**"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(exp.Lines, "\n"), "previously_failed") || len(exp.Notes) == 0 {
		t.Fatalf("Explain with PreviouslyFailed = %+v", exp)
	}

	// TestCommands with FullThreshold triggering full suite (2/3 = 0.67 > 0.50)
	tcFull, err := tools.TestCommands(ctx, TestCommandsInput{
		Base:          "HEAD",
		Exclude:       []string{"sub/.agent-state/**"},
		FullThreshold: 0.50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tcFull.Scope != bgraph.TierFull || len(tcFull.Commands) != 0 {
		t.Fatalf("TestCommands with FullThreshold=0.50 = %+v", tcFull)
	}

	// TestCommands with invalid FullThreshold
	for _, bad := range []float64{-0.1, 1.01, math.NaN()} {
		if _, err := tools.TestCommands(ctx, TestCommandsInput{Base: "HEAD", FullThreshold: bad}); err == nil {
			t.Errorf("FullThreshold %v should fail validation", bad)
		}
	}

	// TestCommands with relative ListDir when CWD differs from repo root: create enough test files to exceed 8000 chars, or check resolution.
	for i := 0; i < 260; i++ {
		write(t, root, fmt.Sprintf("sub/test_generated_long_module_name_%03d.py", i), "from sub.app import X\n")
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	otherWD := t.TempDir()
	if err := os.Chdir(otherWD); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(origWD)

	tcList, err := tools.TestCommands(ctx, TestCommandsInput{
		Base:    "HEAD",
		Exclude: []string{"sub/.agent-state/**"},
		ListDir: ".bgraph-lists",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tcList.Commands) != 1 || tcList.Commands[0].ListFile == "" {
		t.Fatalf("expected single @argfile pytest command with ListDir, got %+v", tcList)
	}
	// A relative list_dir goes under the state directory, never into the working tree (nor the CWD): list files there would
	// be untracked changes of the next selection.
	wantPrefix := filepath.Join(stateDir, "lists", ".bgraph-lists")
	if !strings.HasPrefix(tcList.Commands[0].ListFile, wantPrefix) {
		t.Errorf("ListFile = %q, want under the state dir %q (not the repo %q nor CWD %q)", tcList.Commands[0].ListFile, wantPrefix, root, otherWD)
	}
	if _, err := os.Stat(tcList.Commands[0].ListFile); err != nil {
		t.Errorf("ListFile not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".bgraph-lists")); err == nil {
		t.Errorf("list files were written into the working tree")
	}
	again, err := tools.TestCommands(ctx, TestCommandsInput{Base: "HEAD", Exclude: []string{"sub/.agent-state/**"}, ListDir: ".bgraph-lists"})
	if err != nil {
		t.Fatal(err)
	}
	if again.ChangedTotal != tcList.ChangedTotal || again.Scope != tcList.Scope {
		t.Errorf("second call changed: %d %s, first: %d %s (list files must not become changes)", again.ChangedTotal, again.Scope, tcList.ChangedTotal, tcList.Scope)
	}
	// A list_dir inside the repository, or a relative one leaving the list directory, is refused.
	for _, bad := range []string{filepath.Join(root, "lists"), root, filepath.Join("..", "escape")} {
		if _, err := tools.TestCommands(ctx, TestCommandsInput{Base: "HEAD", ListDir: bad}); err == nil {
			t.Errorf("list_dir %q should be refused", bad)
		}
	}

	// A memory-only index has no state directory: a relative list_dir goes under a per-repository temporary directory.
	mem, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if got, err := NewTools(mem).resolveListDir("l"); err != nil || !strings.HasPrefix(got, os.TempDir()) || insideDir(root, got) {
		t.Errorf("memory-only resolveListDir = %q, %v; want under %s", got, err, os.TempDir())
	}

	// Dependents surfaces store warnings in Notes too.
	depOut, err := tools.Dependents(ctx, DependentsInput{Files: []string{"sub/app.py"}, Compact: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(depOut.Notes) == 0 {
		t.Errorf("expected store warning in DependentsOutput.Notes")
	}
}

func BenchmarkAffectedCompact(b *testing.B) {
	sel := bgraph.Selection{
		Scope:   bgraph.TierGraph,
		Base:    "0123456789abcdef0123456789abcdef01234567",
		Changed: []string{"src/core/config.ts"},
	}
	for i := 0; i < 100; i++ {
		u := fmt.Sprintf("src/api/endpoint_%03d.test.ts", i)
		sel.Tests = append(sel.Tests, bgraph.SelectedTest{
			Unit:    u,
			Project: ".",
			Runner:  "vitest",
			Files:   []string{u},
			Reasons: []string{"src/core/config.ts ; src/domain/model.ts --import-> src/core/config.ts ; src/svc/handler.ts --import-> src/domain/model.ts ; " + u + " --import-> src/svc/handler.ts"},
		})
	}
	b.Run("full", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out := affectedOutput(sel, nil, DefaultLimit, false)
			raw, err := json.Marshal(out)
			if err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(raw)))
		}
	})
	b.Run("compact", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out := affectedOutput(sel, nil, DefaultLimit, true)
			raw, err := json.Marshal(out)
			if err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(raw)))
		}
	})
}

// TestCompactKeepsRunnerFieldsAndShape: compact nulls only files/reasons/chain; runner_paths and test_modules (what a runner
// needs to target the selected tests) are kept, and the files/reasons/chain keys are always present, as in bgraph's own types.
func TestCompactKeepsRunnerFieldsAndShape(t *testing.T) {
	in := []bgraph.SelectedTest{{Unit: "php:.", RunnerPaths: []string{"tests/A.php"}, TestModules: []string{"CoreTests"}, Reasons: []string{"r"}}}
	for _, compact := range []bool{false, true} {
		st := toSelectedTests(in, compact)[0]
		if !slices.Equal(st.RunnerPaths, in[0].RunnerPaths) || !slices.Equal(st.TestModules, in[0].TestModules) {
			t.Errorf("compact=%v dropped runner fields: %+v", compact, st)
		}
		b, _ := json.Marshal(st)
		if !strings.Contains(string(b), `"files":`) || !strings.Contains(string(b), `"reasons":`) {
			t.Errorf("compact=%v: files/reasons keys missing: %s", compact, b)
		}
		d, _ := json.Marshal(toDependents([]bgraph.Dependent{{File: "a"}}, compact)[0])
		if !strings.Contains(string(d), `"chain":`) {
			t.Errorf("compact=%v: chain key missing: %s", compact, d)
		}
	}
	_, out, err := schemas[AffectedInput, AffectedOutput]()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), `"required":["unit","files","reasons"]`) {
		t.Errorf("SelectedTest schema must require unit, files and reasons: %s", b)
	}
}

// TestNormalizePrefixRootedRelative: a rooted but not absolute path_prefix (`\src`, and `/src` on Windows) names the
// repository's src directory; it used to become "/src", which matches no repo-relative file.
func TestNormalizePrefixRootedRelative(t *testing.T) {
	for in, want := range map[string]string{`\src`: "src", `\src\`: "src/", `\.\src`: "src", "/src": "src", "/./src/": "src/"} {
		if filepath.IsAbs(in) {
			continue // e.g. "/src" on Linux: an absolute path, checked against the repository root
		}
		if got, err := (&Tools{}).normalizePrefix(in); err != nil || got != want {
			t.Errorf("normalizePrefix(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
