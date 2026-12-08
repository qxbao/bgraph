package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/rules"
)

func TestCLIModernRunnersEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	isolateUserCache(t)

	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")

	// 1. Vitest + Playwright coexistence in one package.json.
	write(t, root, "web/package.json", `{"name":"web","devDependencies":{"vitest":"^2.0.0","@playwright/test":"^1.49.0"}}`)
	write(t, root, "web/vitest.config.ts", `export default { test: { globals: true, exclude: ["e2e/**"] } };`)
	write(t, root, "web/playwright.config.ts", `export default { testDir: "./e2e" };`)
	write(t, root, "web/src/shared.ts", "export const v = 1;\n")
	write(t, root, "web/src/unit.test.ts", "import { v } from './shared';\ndescribe('u', () => { it('x', () => void v); });\n")
	write(t, root, "web/e2e/checkout.spec.ts", "import { test } from '@playwright/test';\nimport { v } from '../src/shared';\ntest('e2e', async () => { void v; });\n")

	// 2. Bun package with regex metacharacters in Next.js-style route path.
	write(t, root, "bunapp/package.json", `{"name":"bunapp","scripts":{"test":"bun test"}}`)
	write(t, root, "bunapp/src/route.ts", "export const id = 42;\n")
	write(t, root, "bunapp/routes/[id]/page.test.ts", "import { expect, test } from 'bun:test';\nimport { id } from '../../src/route';\ntest('id', () => expect(id).toBe(42));\n")

	// 3. Rust crate with .config/nextest.toml and both lib + doctest targets.
	write(t, root, ".config/nextest.toml", "[profile.default]\nretries = 0\n")
	write(t, root, "crate/Cargo.toml", "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
	write(t, root, "crate/src/lib.rs", "/// ```\n/// assert_eq!(demo::add(1, 2), 3);\n/// ```\npub fn add(a: i32, b: i32) -> i32 { a + b }\n#[cfg(test)]\nmod tests { #[test] fn works() { assert_eq!(super::add(1, 1), 2); } }\n")

	// 4. Python stdlib unittest project with uv launcher in bgraph.toml.
	write(t, root, "pyapp/pyproject.toml", "[project]\nname = \"pyapp\"\nversion = \"0.1.0\"\n")
	write(t, root, "pyapp/calc.py", "def mul(a, b):\n    return a * b\n")
	write(t, root, "pyapp/tests/test_calc.py", "import unittest\nfrom calc import mul\n\nclass CalcTests(unittest.TestCase):\n    def test_mul(self):\n        self.assertEqual(mul(2, 3), 6)\n")

	write(t, root, "bgraph.toml", "[runner_launcher]\n\"unittest@pyapp\" = \"uv\"\n")

	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "init")

	// Edit only the Playwright spec: only Playwright should run (zero Vitest cross-trigger).
	write(t, root, "web/e2e/checkout.spec.ts", "import { test } from '@playwright/test';\nimport { v } from '../src/shared';\ntest('e2e updated', async () => { void v; });\n")
	code, out, errs := runCLI("command", "--root", root, "--json")
	if code != 0 {
		t.Fatalf("command e2e-only failed (%d): %s\n%s", code, errs, out)
	}
	var e2ePlan bgraph.Plan
	if err := json.Unmarshal([]byte(out), &e2ePlan); err != nil {
		t.Fatal(err)
	}
	if len(e2ePlan.Commands) != 1 || e2ePlan.Commands[0].Runner != "playwright" {
		t.Fatalf("expected only playwright command on e2e edit, got %+v", e2ePlan.Commands)
	}

	// Now edit shared TS, Bun route source, Rust lib.rs, and Python calc.py together with --rust-runner auto.
	write(t, root, "web/src/shared.ts", "export const v = 2;\n")
	write(t, root, "bunapp/src/route.ts", "export const id = 99;\n")
	write(t, root, "crate/src/lib.rs", "/// ```\n/// assert_eq!(demo::add(2, 2), 4);\n/// ```\npub fn add(a: i32, b: i32) -> i32 { a + b }\n#[cfg(test)]\nmod tests { #[test] fn works() { assert_eq!(super::add(2, 2), 4); } }\n")
	write(t, root, "pyapp/calc.py", "def mul(a, b):\n    return a * b + 0\n")

	code, out, errs = runCLI("command", "--root", root, "--rust-runner", "auto", "--json")
	if code != 0 {
		t.Fatalf("command all failed (%d): %s\n%s", code, errs, out)
	}
	var plan bgraph.Plan
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	shells := make([]string, 0, len(plan.Commands))
	byRunnerProj := map[string]bgraph.Command{}
	for _, c := range plan.Commands {
		shells = append(shells, c.Shell)
		byRunnerProj[c.Runner+"@"+c.Project] = c
	}

	// Verify Vitest + Playwright both emit commands for project "web".
	pwCmd, okPW := byRunnerProj["playwright@web"]
	vtCmd, okVT := byRunnerProj["vitest@web"]
	if !okPW || !okVT {
		t.Fatalf("missing playwright@web or vitest@web in commands: %+v", plan.Commands)
	}
	if !slices.Equal(pwCmd.Argv, []string{"npx", "playwright", "test", `e2e[\\/]checkout\.spec\.ts`}) {
		t.Errorf("playwright argv = %v", pwCmd.Argv)
	}
	if !slices.Equal(vtCmd.Argv, []string{"npx", "vitest", "run", "src/unit.test.ts"}) {
		t.Errorf("vitest argv = %v", vtCmd.Argv)
	}

	// Verify Bun regex-escaped route path.
	bunCmd, okBun := byRunnerProj["bun@bunapp"]
	if !okBun || !slices.Equal(bunCmd.Argv, []string{"bun", "test", `routes[\\/]\[id\][\\/]page\.test\.ts`}) {
		t.Errorf("bun command = %+v (ok=%v)", bunCmd, okBun)
	}

	// Verify Nextest + fail-closed cargo test --doc split.
	nxCmd, okNX := byRunnerProj["nextest@crate"]
	docCmd, okDoc := byRunnerProj["cargo@crate"]
	if !okNX || !slices.Equal(nxCmd.Argv, []string{"cargo", "nextest", "run", "-p", "demo", "--lib"}) {
		t.Errorf("nextest command = %+v (ok=%v)", nxCmd, okNX)
	}
	if !okDoc || !slices.Equal(docCmd.Argv, []string{"cargo", "test", "-p", "demo", "--doc"}) {
		t.Errorf("cargo --doc command = %+v (ok=%v)", docCmd, okDoc)
	}

	// Verify Python unittest + uv run launcher prefix.
	pyCmd, okPy := byRunnerProj["unittest@pyapp"]
	if !okPy || !slices.Equal(pyCmd.Argv, []string{"uv", "run", "python", "-m", "unittest", "tests.test_calc"}) {
		t.Errorf("python unittest command = %+v (ok=%v); shells=%v", pyCmd, okPy, shells)
	}

	// Invalid --rust-runner returns usage exit code 2.
	if badCode, _, _ := runCLI("command", "--root", root, "--rust-runner", "invalid"); badCode != 2 {
		t.Errorf("expected exit 2 for invalid --rust-runner, got %d", badCode)
	}
}

func TestCLIInitZeroPlaceholderWriteForceAndAgent(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	isolateUserCache(t)

	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")

	// Multi-project repo with pnpm lockfile, nextest config, artifact dirs, and unresolved hotspots.
	write(t, root, "pnpm-lock.yaml", "lockfileVersion: '9.0'\n")
	write(t, root, ".config/nextest.toml", "[profile.default]\n")
	write(t, root, "packages/web/package.json", `{"name":"@demo/web","devDependencies":{"vitest":"^2.0.0"}}`)
	write(t, root, "packages/web/vitest.config.ts", "export default { resolve: { alias: computeAliases() } };\n")
	write(t, root, "packages/web/src/app.ts", "export const fixtures = import.meta.glob('../../../coverage/*.json');\nexport const ok = true;\n")
	write(t, root, "build/Dockerfile", "FROM scratch\n")
	write(t, root, "coverage/sample.json", "{\"ok\":true}\n")
	write(t, root, "packages/web/src/app.test.ts", "import { ok } from './app';\nconsole.log(ok);\n")
	write(t, root, "packages/web/src/b.test.ts", "import { ok } from './app';\nconsole.log(ok);\n")

	write(t, root, "packages/api/package.json", `{"name":"@demo/api","devDependencies":{"vitest":"^2.0.0"}}`)
	write(t, root, "packages/api/routes/[id]/[...slug]/dyn.ts", "export const load = (p: string) => import(p);\n")
	write(t, root, "packages/api/src/api.test.ts", "import { load } from '../routes/[id]/[...slug]/dyn';\nvoid load;\n")

	write(t, root, "services/py/pyproject.toml", "[project]\nname = \"pysvc\"\nversion = \"0.1.0\"\n[dependency-groups]\ndev = [\"pytest>=8.0\"]\n")
	write(t, root, "services/py/loader.py", "import importlib\n\ndef plug(name):\n    return importlib.import_module(name)\n")
	write(t, root, "services/py/tests/test_loader.py", "from loader import plug\n\ndef test_plug():\n    assert plug is not None\n")

	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "initial monorepo")

	// Create generated build/artifact directories on disk after commit (simulating local build outputs).
	if err := os.MkdirAll(filepath.Join(root, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "packages", "web", ".next"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run preview: prints valid zero-placeholder TOML without touching disk.
	code, previewTOML, errs := runCLI("init", "--root", root)
	if code != 0 {
		t.Fatalf("init preview failed (%d): %s\n%s", code, errs, previewTOML)
	}
	if _, err := os.Stat(filepath.Join(root, "bgraph.toml")); err == nil {
		t.Fatal("dry-run bgraph init must not write bgraph.toml")
	}
	if strings.ContainsAny(previewTOML, "<>") {
		t.Fatalf("synthesized bgraph.toml contains angle-bracket placeholders:\n%s", previewTOML)
	}
	parsedPreview, err := rules.Parse("bgraph.toml", []byte(previewTOML))
	if err != nil {
		t.Fatalf("preview bgraph.toml failed rules.Parse: %v\n%s", err, previewTOML)
	}
	if parsedPreview.NestedGlobal() != rules.NestedGlobalSubtree {
		t.Errorf("NestedGlobal = %q, want subtree", parsedPreview.NestedGlobal())
	}
	if parsedPreview.LockLevel() != rules.LockL2 {
		t.Errorf("LockLevel = %q, want L2", parsedPreview.LockLevel())
	}
	if parsedPreview.RustRunner() != rules.RustRunnerAuto {
		t.Errorf("RustRunner = %q, want auto", parsedPreview.RustRunner())
	}
	if !slices.Contains(parsedPreview.Index.RawExclude, "dist/**") || !slices.Contains(parsedPreview.Index.RawExclude, "packages/web/.next/**") {
		t.Errorf("Index.RawExclude = %v, want dist/** and packages/web/.next/**", parsedPreview.Index.RawExclude)
	}
	if slices.Contains(parsedPreview.Index.RawExclude, "build/**") {
		t.Errorf("Index.RawExclude must not exclude build/** containing tracked global input Dockerfile: %v", parsedPreview.Index.RawExclude)
	}
	if slices.Contains(parsedPreview.Index.RawExclude, "coverage/**") {
		t.Errorf("Index.RawExclude must not exclude EdgePattern-referenced coverage/** directory: %v", parsedPreview.Index.RawExclude)
	}

	// 2. Write + Agent + JSON mode, then verify via rules.Parse and Index.Doctor.
	code, jsonOut, errs := runCLI("init", "--root", root, "--write", "--agent", "--json")
	if code != 0 {
		t.Fatalf("init --write --agent --json failed (%d): %s\n%s", code, errs, jsonOut)
	}
	var rep initJSON
	if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
		t.Fatalf("unmarshal initJSON: %v\n%s", err, jsonOut)
	}
	if !rep.Written || rep.Overwritten || !rep.Doctor.OK || !rep.Doctor.Config.Present || !rep.Doctor.Config.Valid {
		t.Fatalf("unexpected init report: written=%v doctor.ok=%v config=%+v", rep.Written, rep.Doctor.OK, rep.Doctor.Config)
	}
	if len(rep.AgentChanges) == 0 {
		t.Errorf("expected agent files installed with --agent, got 0 changes")
	}
	if len(rep.Hotspots) < 3 {
		t.Fatalf("expected >= 3 ranked hotspots, got %+v", rep.Hotspots)
	}
	// Ranked descending by blast radius.
	for i := 1; i < len(rep.Hotspots); i++ {
		if rep.Hotspots[i].BlastUnits > rep.Hotspots[i-1].BlastUnits {
			t.Errorf("hotspots not sorted descending by blast radius: %+v", rep.Hotspots)
		}
	}

	// Verify uncommenting EVERY hotspot snippet in the generated bgraph.toml still passes rules.Parse AND Index.Doctor!
	var uncommented strings.Builder
	uncommented.WriteString(rep.TOML)
	for _, h := range rep.Hotspots {
		if strings.ContainsAny(h.Snippet, "<>") {
			t.Fatalf("hotspot snippet contains placeholder: %s", h.Snippet)
		}
		uncommented.WriteString("\n" + h.Snippet + "\n")
	}
	uncommentedRules, err := rules.Parse("bgraph.toml", []byte(uncommented.String()))
	if err != nil {
		t.Fatalf("uncommented hotspots failed rules.Parse: %v\n%s", err, uncommented.String())
	}
	// Bracket route `[id]/[...slug]` must be escaped in [[rule]].paths so Match hits the literal route file.
	if len(uncommentedRules.Match("packages/api/routes/[id]/[...slug]/dyn.ts")) == 0 {
		t.Fatalf("uncommented [[rule]] failed to match literal route path packages/api/routes/[id]/[...slug]/dyn.ts:\n%s", uncommented.String())
	}
	if err := os.WriteFile(filepath.Join(root, "bgraph.toml"), []byte(uncommented.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	ix, err := bgraph.Open(context.Background(), root, bgraph.Options{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	docRep, err := ix.Doctor(context.Background())
	ix.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !docRep.OK || !docRep.Config.Valid || len(docRep.Issues) != 0 {
		t.Fatalf("Index.Doctor rejected uncommented zero-placeholder bgraph.toml: ok=%v issues=%v warnings=%v",
			docRep.OK, docRep.Issues, docRep.Warnings)
	}

	// 3. Refuses to overwrite existing bgraph.toml unless --force is passed.
	code, _, errs = runCLI("init", "--root", root, "--write")
	if code != 1 || !strings.Contains(errs, "already exists") {
		t.Fatalf("expected exit 1 refusing overwrite, got code=%d errs=%q", code, errs)
	}
	code, forceOut, errs := runCLI("init", "--root", root, "--write", "--force")
	if code != 0 || !strings.Contains(forceOut, "updated") {
		t.Fatalf("init --write --force failed (%d): out=%q errs=%q", code, forceOut, errs)
	}
}
