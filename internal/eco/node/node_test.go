package node

import (
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

func TestComputedRunnerConfigOrder(t *testing.T) {
	projects := []string{"packages/a", "packages/b", "packages/c", "packages/d"}
	files := map[string]string{}
	for _, p := range projects {
		files[p+"/package.json"] = `{"devDependencies":{"vitest":"1.0.0"}}`
		files[p+"/vitest.config.ts"] = `export default { resolve: { alias: getAliases() } }`
		files[p+"/index.test.ts"] = `export {}`
	}
	tr := tree.NewMapTree(files)
	sc := scancache.New()
	for range 16 {
		a, err := New(nil).Analyze(t.Context(), tr, sc)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, u := range a.Unresolved {
			if strings.HasPrefix(u.Detail, model.ReasonConfigIsCode+": ") {
				got = append(got, u.ScopeDir)
			}
		}
		if !slices.Equal(got, projects) {
			t.Fatalf("computed config project order = %v, want %v", got, projects)
		}
	}
}

func TestPreindexedMocksAndProjectTests(t *testing.T) {
	files := map[string]string{
		"package.json":                           `{"name":"root","devDependencies":{"jest":"29.0.0"}}`,
		"__mocks__/fs-extra.ts":                  `export default {}`,
		"packages/a/package.json":                `{"name":"a","dependencies":{"axios":"1.0.0","@scope/pkg":"1.0.0"},"devDependencies":{"jest":"29.0.0"}}`,
		"packages/a/jest.config.json":            `{"roots":["<rootDir>/src"]}`,
		"packages/a/__mocks__/axios.ts":          `export default {}`,
		"packages/a/src/__mocks__/@scope/pkg.ts": `export default {}`,
		"packages/a/src/sub/__mocks__/helper.ts": `export const h = 1`,
		"packages/a/src/a.test.ts":               `import axios from "axios"; import p from "@scope/pkg"; export { axios, p }`,
		"packages/b/package.json":                `{"name":"b","devDependencies":{"vitest":"1.0.0"}}`,
		"packages/b/b.test.ts":                   `export {}`,
	}
	a, err := New(nil).Analyze(t.Context(), tree.NewMapTree(files), scancache.New())
	if err != nil {
		t.Fatal(err)
	}
	hasEdge := func(from, to string, kind model.EdgeKind) bool {
		for _, e := range a.Edges {
			if e.From == from && e.To == to && e.Kind == kind {
				return true
			}
		}
		return false
	}
	// Jest root mocks resolved from both <project>/__mocks__ and <roots>/__mocks__.
	if !hasEdge("packages/a/src/a.test.ts", "packages/a/__mocks__/axios.ts", model.EdgeMock) {
		t.Fatalf("missing jest root mock edge for axios: %+v", a.Edges)
	}
	if !hasEdge("packages/a/src/a.test.ts", "packages/a/src/__mocks__/@scope/pkg.ts", model.EdgeMock) {
		t.Fatalf("missing jest roots mock edge for @scope/pkg: %+v", a.Edges)
	}
	// Adjacent __mocks__ attached as implicit dependency of tests in packages/a, not packages/b.
	if !hasEdge("packages/a/src/a.test.ts", "packages/a/src/sub/__mocks__/helper.ts", model.EdgeImplicit) {
		t.Fatalf("missing implicit __mocks__ edge in packages/a")
	}
	if hasEdge("packages/b/b.test.ts", "packages/a/src/sub/__mocks__/helper.ts", model.EdgeImplicit) {
		t.Fatalf("unexpected cross-project __mocks__ edge into packages/b")
	}
	// Root __mocks__ attaches to every test in the repo (dir == ".").
	if !hasEdge("packages/b/b.test.ts", "__mocks__/fs-extra.ts", model.EdgeImplicit) {
		t.Fatalf("missing root __mocks__ edge for packages/b/b.test.ts")
	}
}

func TestMultiRunnerVitestJestAndPlaywrightCoexistence(t *testing.T) {
	files := map[string]string{
		"package.json": `{"name":"app","devDependencies":{"vitest":"^2.0.0","@playwright/test":"^1.49.0"}}`,
		"vitest.config.ts": `import { defineConfig } from "vitest/config";
export default defineConfig({ test: { globals: true, exclude: ["node_modules", "e2e/**"] } });`,
		"playwright.config.ts": `import { defineConfig } from "@playwright/test";
export default defineConfig({ testDir: "./e2e" });`,
		"src/api.ts":                        `export const endpoint = "/v1/orders";`,
		"src/math.test.ts":                  `import { endpoint } from "./api"; describe("math", () => { it("ok", () => expect(endpoint).toBeTruthy()); });`,
		"src/direct.test.ts":                `import { describe, it, expect } from "vitest"; describe("d", () => it("x", () => expect(1).toBe(1)));`,
		"e2e/fixtures.ts":                   `import { test as base } from "@playwright/test"; export const test = base.extend({});`,
		"e2e/checkout.spec.ts":              `import { test } from "./fixtures"; import { endpoint } from "../src/api"; test("checkout", async () => { void endpoint; });`,
		"e2e/smoke.spec.ts":                 `import { test, expect } from "@playwright/test"; test("smoke", async ({ page }) => { await expect(page).toBeTruthy(); });`,
		"packages/j/package.json":           `{"name":"j","devDependencies":{"jest":"^29.0.0","@playwright/test":"^1.49.0"}}`,
		"packages/j/jest.config.js":         `module.exports = { testPathIgnorePatterns: ["/node_modules/", "/tests-e2e/"] };`,
		"packages/j/src/u.test.ts":          `test("u", () => expect(1).toBe(1));`,
		"packages/j/tests-e2e/flow.spec.ts": `export {};`,
	}
	a, err := New(nil).Analyze(t.Context(), tree.NewMapTree(files), scancache.New())
	if err != nil {
		t.Fatal(err)
	}
	runners := map[string]string{}
	for _, u := range a.Tests {
		runners[u.ID] = u.Runner
	}
	want := map[string]string{
		"src/math.test.ts":                  "vitest",
		"src/direct.test.ts":                "vitest",
		"e2e/checkout.spec.ts":              "playwright",
		"e2e/smoke.spec.ts":                 "playwright",
		"packages/j/src/u.test.ts":          "jest",
		"packages/j/tests-e2e/flow.spec.ts": "playwright",
	}
	for id, wantRunner := range want {
		if got := runners[id]; got != wantRunner {
			t.Errorf("unit %s: got runner %q, want %q (all=%v)", id, got, wantRunner, runners)
		}
	}
	if role := a.Roles["e2e/fixtures.ts"]; role != model.RoleSource {
		t.Errorf("e2e/fixtures.ts role = %q, want %q", role, model.RoleSource)
	}
	// Playwright's testDir must not create an implicit pattern edge from unit tests to e2e/**.
	for _, ed := range a.Edges {
		if ed.From == "src/math.test.ts" && strings.HasPrefix(ed.To, "e2e") {
			t.Errorf("unexpected edge from unit test into e2e testDir: %+v", ed)
		}
	}
}

func TestBunRunnerDetectionAndBuiltins(t *testing.T) {
	t.Run("bun_test_import_and_builtins", func(t *testing.T) {
		files := map[string]string{
			"package.json":      `{"name":"bun-svc","devDependencies":{"@types/bun":"latest"}}`,
			"src/db.ts":         `import { Database } from "bun:sqlite"; import { serve } from "bun"; export { Database, serve };`,
			"src/db.test.ts":    `import { describe, expect, test } from "bun:test"; import { Database } from "./db"; test("db", () => expect(Database).toBeDefined());`,
			"src/extra_spec.ts": `import { test, expect } from "bun:test"; test("spec", () => expect(1).toBe(1));`,
		}
		a, err := New(nil).Analyze(t.Context(), tree.NewMapTree(files), scancache.New())
		if err != nil {
			t.Fatal(err)
		}
		if len(a.Unresolved) != 0 {
			t.Fatalf("expected 0 unresolved imports for bun:* builtins, got %+v", a.Unresolved)
		}
		got := map[string]string{}
		for _, u := range a.Tests {
			got[u.ID] = u.Runner
		}
		if got["src/db.test.ts"] != "bun" || got["src/extra_spec.ts"] != "bun" {
			t.Fatalf("unexpected runners: %v", got)
		}
	})

	t.Run("bunfig_and_script_with_playwright", func(t *testing.T) {
		files := map[string]string{
			"package.json":         `{"name":"fullstack-bun","scripts":{"test":"NODE_ENV=test bun test"},"devDependencies":{"@playwright/test":"^1.49.0"}}`,
			"bunfig.toml":          "[test]\npreload = [\"./setup/happydom.ts\", \"./test-setup.ts\"]\n",
			"setup/happydom.ts":    `export const dom = true;`,
			"test-setup.ts":        `export const ready = true;`,
			"playwright.config.ts": `export default { testDir: "./e2e" };`,
			"src/app.test.ts":      `test("global bun test", () => {});`,
			"e2e/home.spec.ts":     `import { test } from "@playwright/test"; test("home", async () => {});`,
		}
		a, err := New(nil).Analyze(t.Context(), tree.NewMapTree(files), scancache.New())
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, u := range a.Tests {
			got[u.ID] = u.Runner
		}
		if got["src/app.test.ts"] != "bun" || got["e2e/home.spec.ts"] != "playwright" {
			t.Fatalf("expected bun + playwright coexistence, got %v", got)
		}
		for _, wantPreload := range []string{"setup/happydom.ts", "test-setup.ts"} {
			found := false
			for _, ed := range a.Edges {
				if ed.From == "src/app.test.ts" && ed.To == wantPreload && ed.Kind == model.EdgeImplicit {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected implicit edge from src/app.test.ts to bunfig preload %s: %+v", wantPreload, a.Edges)
			}
		}
	})

	t.Run("bunfig_classify_toplevel_extensionless_and_failclosed_preload", func(t *testing.T) {
		baseTree := tree.NewMapTree(map[string]string{
			"packages/b/package.json": `{"name":"b"}`,
			"packages/b/bunfig.toml":  "preload = [\"./top-setup\"]\n[test]\npreload = [\"./dir-setup\"]\n",
		})
		headWithoutBunfig := tree.NewMapTree(map[string]string{
			"packages/b/package.json":       `{"name":"b"}`,
			"packages/b/top-setup.ts":       `export const top = 1;`,
			"packages/b/dir-setup/index.ts": `export const dir = 2;`,
			"packages/b/src/a.test.ts":      `import { test } from "bun:test"; test("a", () => {});`,
		})
		e := New(nil)
		aHead, err := e.Analyze(t.Context(), headWithoutBunfig, scancache.New())
		if err != nil {
			t.Fatal(err)
		}
		// Deleting bunfig.toml (absent from head tc.files) must still classify as test_config_changed scoped to packages/b.
		ws, ok := e.ClassifyChange("packages/b/bunfig.toml", baseTree, headWithoutBunfig, aHead)
		if !ok || len(ws) != 1 || ws[0].Reason != model.ReasonTestConfig || ws[0].Tier != model.TierModule || ws[0].Scope != "packages/b" {
			t.Fatalf("ClassifyChange(deleted bunfig.toml) = (%+v, %v), want TierModule test_config_changed@packages/b", ws, ok)
		}

		// Top-level preload + extensionless & index preload resolution.
		withPreloads := tree.NewMapTree(map[string]string{
			"package.json":       `{"name":"b","devDependencies":{"happy-dom":"^15.0.0"}}`,
			"bunfig.toml":        "preload = [\"./top-setup\", \"happy-dom\"]\n[test]\npreload = [\"./dir-setup\"]\n",
			"top-setup.ts":       `export const top = 1;`,
			"dir-setup/index.ts": `export const dir = 2;`,
			"src/a.test.ts":      `test("a", () => {});`,
		})
		aPre, err := e.Analyze(t.Context(), withPreloads, scancache.New())
		if err != nil {
			t.Fatal(err)
		}
		if len(aPre.Unresolved) != 0 {
			t.Fatalf("expected 0 unresolved for resolved preloads, got %+v", aPre.Unresolved)
		}
		for _, wantPre := range []string{"top-setup.ts", "dir-setup/index.ts"} {
			found := false
			for _, ed := range aPre.Edges {
				if ed.From == "src/a.test.ts" && ed.To == wantPre && ed.Kind == model.EdgeImplicit {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("missing implicit edge to %s: %+v", wantPre, aPre.Edges)
			}
		}

		// Unresolvable relative preload fails closed via config_is_code widening.
		missingPreload := tree.NewMapTree(map[string]string{
			"package.json":  `{"name":"b"}`,
			"bunfig.toml":   "[test]\npreload = [\"./does-not-exist\"]\n",
			"src/a.test.ts": `test("a", () => {});`,
		})
		aMiss, err := e.Analyze(t.Context(), missingPreload, scancache.New())
		if err != nil {
			t.Fatal(err)
		}
		sawOpaque := false
		for _, u := range aMiss.Unresolved {
			if strings.Contains(u.Detail, model.ReasonConfigIsCode+": bunfig.toml: preload") && u.ScopeTier == model.TierModule {
				sawOpaque = true
			}
		}
		if !sawOpaque {
			t.Fatalf("expected fail-closed config_is_code unresolved for missing preload, got %+v", aMiss.Unresolved)
		}
	})
}
