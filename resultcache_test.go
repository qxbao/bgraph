package bgraph

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/audit"
	"github.com/qxbao/bgraph/internal/explain"
	"github.com/qxbao/bgraph/internal/model"
)

func TestTASTINGResultCacheHitMissAndFailClosedGuards(t *testing.T) {
	files := map[string]string{
		"go.mod":        "module example.com/demo\n\ngo 1.25\n",
		"lib/lib.go":    "package lib\n\nfunc Value() int { return 1 }\n",
		"a/a_test.go":   "package a\n\nimport (\n\t\"testing\"\n\t\"example.com/demo/lib\"\n)\n\nfunc TestA(t *testing.T) { if lib.Value() == 0 { t.Fatal() } }\n",
		"b/b_test.go":   "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
		"emb/data.txt":  "hello\n",
		"emb/e_test.go": "package emb\n\nimport (\n\t_ \"embed\"\n\t\"testing\"\n\t\"example.com/demo/lib\"\n)\n\n//go:embed data.txt\nvar data string\n\nfunc TestEmb(t *testing.T) { _ = data; _ = lib.Value() }\n",
	}
	root := testRepo(t, files)
	state := t.TempDir()
	ctx := context.Background()

	c1 := gitRun(t, root, "rev-parse", "HEAD")

	// Commit c2: modify lib/lib.go -> affects go:a (plain precise closure) and go:emb (has //go:embed EdgePattern!).
	if err := os.WriteFile(filepath.Join(root, "lib", "lib.go"), []byte("package lib\n\nfunc Value() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "lib/lib.go")
	gitRun(t, root, "commit", "-m", "v2")
	c2 := gitRun(t, root, "rev-parse", "HEAD")

	ix, err := Open(ctx, root, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// Without ReusePassed, both go:a and go:emb are selected.
	selBase, err := ix.Select(ctx, Change{Base: c1, Head: c2})
	if err != nil {
		t.Fatal(err)
	}
	if len(selBase.Tests) != 2 {
		t.Fatalf("expected 2 selected units (go:a, go:emb), got %+v", selBase.Tests)
	}

	// Record passing results for BOTH go:a and go:emb at c2.
	// go:emb MUST be refused by TASTING because it has an EdgePattern (//go:embed).
	n, err := ix.RecordPassedResults(ctx, c2, []PassedUnit{
		{Unit: "go:a", DurationMs: 35},
		{Unit: "go:emb", DurationMs: 20},
	})
	if err != nil {
		t.Fatalf("RecordPassedResults: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected exactly 1 unit recorded (go:a only, refusing //go:embed go:emb), got %d", n)
	}

	// With ReusePassed=true on c1..c2: go:a is elided into CachedPassed, while go:emb stays in Tests!
	selCached, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(selCached.Tests) != 1 || selCached.Tests[0].Unit != "go:emb" {
		t.Fatalf("expected only go:emb to remain in Tests, got %+v", selCached.Tests)
	}
	if len(selCached.CachedPassed) != 1 || selCached.CachedPassed[0].Unit != "go:a" {
		t.Fatalf("expected go:a in CachedPassed, got %+v", selCached.CachedPassed)
	}
	// Explain must transparently describe the elided unit.
	expLines := explain.Lines(selCached, "go:a")
	if !strings.Contains(strings.Join(expLines, "\n"), "elided by the result cache") {
		t.Fatalf("expected explain to describe result cache elision, got %v", expLines)
	}

	// Fail-closed: PreviouslyFailed MUST override the result cache and keep go:a!
	selPF, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true, PreviouslyFailed: []string{"go:a"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(selPF.Tests, func(s SelectedTest) bool { return s.Unit == "go:a" }) {
		t.Fatalf("PreviouslyFailed unit go:a must never be elided by result cache")
	}
	if len(selPF.CachedPassed) != 0 {
		t.Fatalf("expected 0 cached passed when go:a is PreviouslyFailed, got %+v", selPF.CachedPassed)
	}

	// Stale content miss: mutate lib/lib.go in working tree -> fingerprint changes -> go:a MUST run!
	if err := os.WriteFile(filepath.Join(root, "lib", "lib.go"), []byte("package lib\n\nfunc Value() int { return 3 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	selStale, err := ix.Select(ctx, Change{Base: c1, Worktree: true, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(selStale.Tests, func(s SelectedTest) bool { return s.Unit == "go:a" }) {
		t.Fatalf("stale closure content must miss cache and run go:a")
	}
	if len(selStale.CachedPassed) != 0 {
		t.Fatalf("expected 0 cached hits on stale content, got %+v", selStale.CachedPassed)
	}

	// Cross-iteration / revert reuse: revert lib/lib.go back to v2 in working tree -> cache HIT again!
	if err := os.WriteFile(filepath.Join(root, "lib", "lib.go"), []byte("package lib\n\nfunc Value() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	selReverted, err := ix.Select(ctx, Change{Base: c1, Worktree: true, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(selReverted.CachedPassed) != 1 || selReverted.CachedPassed[0].Unit != "go:a" {
		t.Fatalf("reverted closure matching recorded fingerprint should hit cache, got %+v", selReverted.CachedPassed)
	}
}

func TestTASTINGRefusesUnresolvedDynamicImports(t *testing.T) {
	files := map[string]string{
		"package.json":  `{"name":"dyn","scripts":{"test":"vitest run"}}`,
		"src/dyn.js":    "export function load(x) { return import(x); }\n",
		"src/a.test.js": "import { load } from './dyn.js';\n",
		"src/pure.js":   "export const x = 1;\n",
		"src/b.test.js": "import { x } from './pure.js';\n",
	}
	root := testRepo(t, files)
	state := t.TempDir()
	ctx := context.Background()
	c1 := gitRun(t, root, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(root, "src", "dyn.js"), []byte("export function load(x) { return import(x); }\n// touch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "src/dyn.js")
	gitRun(t, root, "commit", "-m", "edit dyn")
	c2 := gitRun(t, root, "rev-parse", "HEAD")

	ix, err := Open(ctx, root, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// Both src/a.test.js (direct dynamic import) and src/b.test.js (same module scope covered by unresolved dynamic import)
	// MUST be refused by TASTING fail-closed unresolved checks!
	n, err := ix.RecordPassedResults(ctx, c2, []PassedUnit{
		{Unit: "src/a.test.js", DurationMs: 10},
		{Unit: "src/b.test.js", DurationMs: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("expected 0 units recorded when unresolved dynamic import covers module scope, got %d", n)
	}

	sel, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sel.CachedPassed) != 0 {
		t.Fatalf("expected 0 cached elisions with unresolved dynamic import, got %+v", sel.CachedPassed)
	}
}

func TestTASTINGRecordAuditResultsAndFlakyPoisoning(t *testing.T) {
	files := map[string]string{
		"go.mod":      "module example.com/aud\n\ngo 1.25\n",
		"a/a.go":      "package a\n\nfunc F() int { return 1 }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { _ = F() }\n",
	}
	root := testRepo(t, files)
	state := t.TempDir()
	ctx := context.Background()
	c1 := gitRun(t, root, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(root, "a", "a.go"), []byte("package a\n\nfunc F() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "a/a.go")
	gitRun(t, root, "commit", "-m", "edit a")
	c2 := gitRun(t, root, "rev-parse", "HEAD")

	ix, err := Open(ctx, root, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1) If ANY failure is unmapped, RecordAuditResults must fail closed and record 0 passing units.
	goJSONWithUnmappedFail := `{"Action":"pass","Package":"example.com/aud/a","Test":"TestA","Elapsed":0.02}
{"Action":"pass","Package":"example.com/aud/a","Elapsed":0.02}
{"Action":"fail","Package":"example.com/unknown/pkg","Test":"TestGhost","Elapsed":0.01}
`
	resUnmapped, err := audit.ParseBytes([]byte(goJSONWithUnmappedFail), audit.FormatGoJSON)
	if err != nil {
		t.Fatal(err)
	}
	n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resUnmapped})
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("expected 0 passes recorded when an unmapped failure exists, got %d", n)
	}

	// 2) Clean passing go-json records go:a and ReusePassed elides it (dropping Scope to TierNone!).
	goJSONPass := `{"Action":"pass","Package":"example.com/aud/a","Test":"TestA","Elapsed":0.03}
{"Action":"pass","Package":"example.com/aud/a","Elapsed":0.03}
`
	resPass, err := audit.ParseBytes([]byte(goJSONPass), audit.FormatGoJSON)
	if err != nil {
		t.Fatal(err)
	}
	n, err = ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resPass})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected 1 unit recorded from clean go-json, got %d", n)
	}
	sel, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Scope != model.TierNone || len(sel.Tests) != 0 || len(sel.CachedPassed) != 1 {
		t.Fatalf("expected Scope=none with 1 elided unit, got scope=%s tests=%d cached=%d", sel.Scope, len(sel.Tests), len(sel.CachedPassed))
	}

	// 3) Later failure on exact same commit/fingerprint poisons the cache entry as flaky!
	goJSONFail := `{"Action":"fail","Package":"example.com/aud/a","Test":"TestA","Elapsed":0.01}
{"Action":"fail","Package":"example.com/aud/a","Elapsed":0.01}
`
	resFail, err := audit.ParseBytes([]byte(goJSONFail), audit.FormatGoJSON)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resFail}); err != nil {
		t.Fatal(err)
	}
	selAfterFlake, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(selAfterFlake.Tests) != 1 || selAfterFlake.Tests[0].Unit != "go:a" || len(selAfterFlake.CachedPassed) != 0 {
		t.Fatalf("poisoned flaky unit must not be reused, got tests=%+v cached=%+v", selAfterFlake.Tests, selAfterFlake.CachedPassed)
	}
}

func TestTASTINGRuleTargetsNeverElidedFailOpen(t *testing.T) {
	files := map[string]string{
		"bgraph.toml": `[[rule]]
paths = ["schema/*.sql"]
affects = ["tests/test_db.py"]
reason = "db schema migrations affect db tests"
`,
		"pyproject.toml":    "[project]\nname = \"demo\"\n",
		"schema/001.sql":    "CREATE TABLE items(id INT);\n",
		"app.py":            "def val(): return 1\n",
		"tests/test_db.py":  "import app\ndef test_db(): assert app.val() == 1\n",
		"tests/test_app.py": "import app\ndef test_app(): assert app.val() == 1\n",
	}
	root := testRepo(t, files)
	state := t.TempDir()
	ctx := context.Background()
	c1 := gitRun(t, root, "rev-parse", "HEAD")

	ix, err := Open(ctx, root, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// Recording passes at c1 MUST refuse tests/test_db.py (targeted by [[rule]]) while allowing tests/test_app.py.
	n, err := ix.RecordPassedResults(ctx, c1, []PassedUnit{
		{Unit: "tests/test_db.py", DurationMs: 25},
		{Unit: "tests/test_app.py", DurationMs: 15},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected 1 recorded unit (refusing [[rule]] target tests/test_db.py), got %d", n)
	}

	// Commit c2: edit schema/001.sql (matched by [[rule]]) -> tests/test_db.py MUST run even with ReusePassed=true!
	if err := os.WriteFile(filepath.Join(root, "schema", "001.sql"), []byte("CREATE TABLE items(id BIGINT);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "schema/001.sql")
	gitRun(t, root, "commit", "-m", "alter schema")
	c2 := gitRun(t, root, "rev-parse", "HEAD")

	selRule, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(selRule.Tests) != 1 || selRule.Tests[0].Unit != "tests/test_db.py" || len(selRule.CachedPassed) != 0 {
		t.Fatalf("Hole 1 failed open: [[rule]] target tests/test_db.py must not be elided, got tests=%+v cached=%+v", selRule.Tests, selRule.CachedPassed)
	}

	// Cross-commit revert test: commit c3 edits app.py, commit c4 reverts app.py (keeping altered schema/001.sql).
	// tests/test_db.py MUST NOT hit any stale cache entry on c3..c4 either!
	if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def val(): return 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "app.py")
	gitRun(t, root, "commit", "-m", "edit app")
	c3 := gitRun(t, root, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def val(): return 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "app.py")
	gitRun(t, root, "commit", "-m", "revert app")
	c4 := gitRun(t, root, "rev-parse", "HEAD")

	selCross, err := ix.Select(ctx, Change{Base: c3, Head: c4, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(selCross.Tests, func(s SelectedTest) bool { return s.Unit == "tests/test_db.py" }) {
		t.Fatalf("tests/test_db.py targeted by [[rule]] must stay in Tests across revert, got tests=%+v cached=%+v", selCross.Tests, selCross.CachedPassed)
	}
	if slices.ContainsFunc(selCross.CachedPassed, func(c CachedTest) bool { return c.Unit == "tests/test_db.py" }) {
		t.Fatalf("tests/test_db.py targeted by [[rule]] must never appear in CachedPassed")
	}

	// Also verify affects = "all" rule refuses all units.
	if err := os.WriteFile(filepath.Join(root, "bgraph.toml"), []byte("[[rule]]\npaths = [\"infra/**\"]\naffects = \"all\"\nreason = \"infra\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "bgraph.toml")
	gitRun(t, root, "commit", "-m", "rule all")
	c5 := gitRun(t, root, "rev-parse", "HEAD")

	nAll, err := ix.RecordPassedResults(ctx, c5, []PassedUnit{{Unit: "tests/test_app.py", DurationMs: 10}})
	if err != nil {
		t.Fatal(err)
	}
	if nAll != 0 {
		t.Fatalf("expected 0 recorded units under affects=all [[rule]], got %d", nAll)
	}
}

func TestTASTINGGlobalInputsInvalidateAcrossCommits(t *testing.T) {
	// Hole 2a: .env / .python-version / Makefile are classify.Global inputs with no ecosystem Role in headGraph.
	// If T passes at A, B breaks .env + edits app.py, and C reverts app.py (keeping broken .env),
	// Select(B -> C, ReusePassed: true) has NO global widening on B..C and MUST miss A's stale cache entry!
	files := map[string]string{
		"pyproject.toml":    "[project]\nname = \"envdemo\"\n",
		".env":              "MODE=good\n",
		"app.py":            "def val(): return 1\n",
		"tests/test_app.py": "import app\ndef test_app(): assert app.val() == 1\n",
	}
	root := testRepo(t, files)
	state := t.TempDir()
	ctx := context.Background()
	cA := gitRun(t, root, "rev-parse", "HEAD")

	ix, err := Open(ctx, root, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	n, err := ix.RecordPassedResults(ctx, cA, []PassedUnit{{Unit: "tests/test_app.py", DurationMs: 12}})
	if err != nil || n != 1 {
		t.Fatalf("RecordPassedResults at A: n=%d err=%v", n, err)
	}

	// Commit B: break .env AND edit app.py.
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("MODE=broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def val(): return 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", ".env", "app.py")
	gitRun(t, root, "commit", "-m", "B: break env and edit app")
	cB := gitRun(t, root, "rev-parse", "HEAD")

	// Commit C: revert app.py to A while keeping broken .env!
	if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def val(): return 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "app.py")
	gitRun(t, root, "commit", "-m", "C: revert app keeping broken env")
	cC := gitRun(t, root, "rev-parse", "HEAD")

	selBC, err := ix.Select(ctx, Change{Base: cB, Head: cC, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(selBC.Tests) != 1 || selBC.Tests[0].Unit != "tests/test_app.py" || len(selBC.CachedPassed) != 0 {
		t.Fatalf("Hole 2a failed open: edited .env across A->B->C must invalidate cache, got tests=%+v cached=%+v", selBC.Tests, selBC.CachedPassed)
	}

	// Adding a brand-new global toolchain pin (.python-version) while reverting .env to A MUST also miss A's cache!
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("MODE=good\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".python-version"), []byte("3.13\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def val(): return 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", ".env", ".python-version", "app.py")
	gitRun(t, root, "commit", "-m", "D: add python-version")
	cD := gitRun(t, root, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def val(): return 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "app.py")
	gitRun(t, root, "commit", "-m", "E: revert app with python-version present")
	cE := gitRun(t, root, "rev-parse", "HEAD")

	selDE, err := ix.Select(ctx, Change{Base: cD, Head: cE, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(selDE.Tests) != 1 || len(selDE.CachedPassed) != 0 {
		t.Fatalf("added .python-version must invalidate A's cache, got tests=%+v cached=%+v", selDE.Tests, selDE.CachedPassed)
	}
}

func TestTASTINGSubdirAndCrossDirConfigsInvalidateFingerprint(t *testing.T) {
	// Hole 2b: verify config/pytest.ini, gradle/libs.versions.toml, .mvn/maven.config, and cross-dir shared/tsconfig.base.json
	// are hashed into unit fingerprints so editing them invalidates cached passes across revert commits.
	t.Run("python_subdir_pytest_ini", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			"pyproject.toml":    "[project]\nname = \"pycfg\"\n",
			"config/pytest.ini": "[pytest]\naddopts = -q\n",
			"app.py":            "def x(): return 1\n",
			"tests/test_app.py": "import app\ndef test_x(): assert app.x() == 1\n",
		})
		state := t.TempDir()
		ctx := context.Background()
		cA := gitRun(t, root, "rev-parse", "HEAD")
		ix, err := Open(ctx, root, Options{StateDir: state})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()
		if n, err := ix.RecordPassedResults(ctx, cA, []PassedUnit{{Unit: "tests/test_app.py", DurationMs: 5}}); err != nil || n != 1 {
			t.Fatalf("record A: n=%d err=%v", n, err)
		}
		if err := os.WriteFile(filepath.Join(root, "config", "pytest.ini"), []byte("[pytest]\naddopts = -s\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def x(): return 2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", "config/pytest.ini", "app.py")
		gitRun(t, root, "commit", "-m", "B")
		cB := gitRun(t, root, "rev-parse", "HEAD")
		if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def x(): return 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", "app.py")
		gitRun(t, root, "commit", "-m", "C")
		cC := gitRun(t, root, "rev-parse", "HEAD")

		sel, err := ix.Select(ctx, Change{Base: cB, Head: cC, ReusePassed: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(sel.Tests) != 1 || len(sel.CachedPassed) != 0 {
			t.Fatalf("config/pytest.ini change must invalidate cache, got tests=%+v cached=%+v", sel.Tests, sel.CachedPassed)
		}
	})

	t.Run("gradle_version_catalog_and_maven_config", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			"settings.gradle":                          "include ':app'\n",
			"gradle/libs.versions.toml":                "[versions]\njunit = \"5.10.0\"\n",
			"app/build.gradle":                         "plugins { id 'java' }\n",
			"app/src/main/java/com/ex/App.java":        "package com.ex; public class App { public static int v() { return 1; } }\n",
			"app/src/test/java/com/ex/AppTest.java":    "package com.ex; public class AppTest {}\n",
			"mvnroot/pom.xml":                          "<project><modelVersion>4.0.0</modelVersion><groupId>com.ex</groupId><artifactId>root</artifactId><version>1.0</version><packaging>pom</packaging><modules><module>svc</module></modules></project>\n",
			"mvnroot/.mvn/maven.config":                "-DskipITs=false\n",
			"mvnroot/svc/pom.xml":                      "<project><modelVersion>4.0.0</modelVersion><parent><groupId>com.ex</groupId><artifactId>root</artifactId><version>1.0</version></parent><artifactId>svc</artifactId></project>\n",
			"mvnroot/svc/src/main/java/com/ex/S.java":  "package com.ex; public class S { public static int v() { return 1; } }\n",
			"mvnroot/svc/src/test/java/com/ex/ST.java": "package com.ex; public class ST {}\n",
		})
		state := t.TempDir()
		ctx := context.Background()
		cA := gitRun(t, root, "rev-parse", "HEAD")
		ix, err := Open(ctx, root, Options{StateDir: state})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()

		if n, err := ix.RecordPassedResults(ctx, cA, []PassedUnit{
			{Unit: "gradle::app", DurationMs: 50},
			{Unit: "maven:mvnroot/svc", DurationMs: 40},
		}); err != nil || n != 2 {
			t.Fatalf("record JVM A: n=%d err=%v", n, err)
		}

		// Commit B: change gradle/libs.versions.toml, mvnroot/.mvn/maven.config, and both Java sources.
		if err := os.WriteFile(filepath.Join(root, "gradle", "libs.versions.toml"), []byte("[versions]\njunit = \"5.11.0\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "mvnroot", ".mvn", "maven.config"), []byte("-DskipITs=true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "app", "src", "main", "java", "com", "ex", "App.java"), []byte("package com.ex; public class App { public static int v() { return 2; } }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "mvnroot", "svc", "src", "main", "java", "com", "ex", "S.java"), []byte("package com.ex; public class S { public static int v() { return 2; } }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", ".")
		gitRun(t, root, "commit", "-m", "B")
		cB := gitRun(t, root, "rev-parse", "HEAD")

		// Commit C: revert Java sources back to A while keeping edited gradle/libs.versions.toml and .mvn/maven.config.
		if err := os.WriteFile(filepath.Join(root, "app", "src", "main", "java", "com", "ex", "App.java"), []byte("package com.ex; public class App { public static int v() { return 1; } }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "mvnroot", "svc", "src", "main", "java", "com", "ex", "S.java"), []byte("package com.ex; public class S { public static int v() { return 1; } }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", ".")
		gitRun(t, root, "commit", "-m", "C")
		cC := gitRun(t, root, "rev-parse", "HEAD")

		sel, err := ix.Select(ctx, Change{Base: cB, Head: cC, ReusePassed: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(sel.CachedPassed) != 0 {
			t.Fatalf("gradle/libs.versions.toml and .mvn/maven.config edits must invalidate cache, got cached=%+v", sel.CachedPassed)
		}
		if !slices.ContainsFunc(sel.Tests, func(s SelectedTest) bool { return s.Unit == "gradle::app" }) ||
			!slices.ContainsFunc(sel.Tests, func(s SelectedTest) bool { return s.Unit == "maven:mvnroot/svc" }) {
			t.Fatalf("expected both gradle::app and maven:mvnroot/svc to run, got %+v", sel.Tests)
		}
	})

	t.Run("node_cross_dir_tsconfig_base", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			"shared/tsconfig.base.json":    `{"compilerOptions":{"strict":true}}`,
			"packages/app/package.json":    `{"name":"app","scripts":{"test":"vitest run"}}`,
			"packages/app/tsconfig.json":   `{"extends":"../../shared/tsconfig.base.json"}`,
			"packages/app/src/lib.ts":      "export const v = 1;\n",
			"packages/app/src/lib.test.ts": "import { v } from './lib';\nconsole.log(v);\n",
		})
		state := t.TempDir()
		ctx := context.Background()
		cA := gitRun(t, root, "rev-parse", "HEAD")
		ix, err := Open(ctx, root, Options{StateDir: state})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()

		if n, err := ix.RecordPassedResults(ctx, cA, []PassedUnit{{Unit: "packages/app/src/lib.test.ts", DurationMs: 10}}); err != nil || n != 1 {
			t.Fatalf("record Node A: n=%d err=%v", n, err)
		}
		if err := os.WriteFile(filepath.Join(root, "shared", "tsconfig.base.json"), []byte(`{"compilerOptions":{"strict":false}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "packages", "app", "src", "lib.ts"), []byte("export const v = 2;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", ".")
		gitRun(t, root, "commit", "-m", "B")
		cB := gitRun(t, root, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(root, "packages", "app", "src", "lib.ts"), []byte("export const v = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", ".")
		gitRun(t, root, "commit", "-m", "C")
		cC := gitRun(t, root, "rev-parse", "HEAD")

		sel, err := ix.Select(ctx, Change{Base: cB, Head: cC, ReusePassed: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(sel.Tests) != 1 || len(sel.CachedPassed) != 0 {
			t.Fatalf("cross-dir shared/tsconfig.base.json change must invalidate Node cache, got tests=%+v cached=%+v", sel.Tests, sel.CachedPassed)
		}
	})

	t.Run("dotnet_config_tools_json", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			".config/dotnet-tools.json":        `{"version":1,"isRoot":true,"tools":{}}`,
			"tests/App.Tests/App.Tests.csproj": `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup></Project>`,
			"tests/App.Tests/MathTests.cs":     "namespace App.Tests;\npublic class MathTests { public int V() => 1; }\n",
		})
		state := t.TempDir()
		ctx := context.Background()
		cA := gitRun(t, root, "rev-parse", "HEAD")
		ix, err := Open(ctx, root, Options{StateDir: state})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()

		if n, err := ix.RecordPassedResults(ctx, cA, []PassedUnit{{Unit: "dotnet:tests/App.Tests/App.Tests.csproj", DurationMs: 20}}); err != nil || n != 1 {
			t.Fatalf("record dotnet A: n=%d err=%v", n, err)
		}
		if err := os.WriteFile(filepath.Join(root, ".config", "dotnet-tools.json"), []byte(`{"version":1,"isRoot":true,"tools":{"dotnet-format":{"version":"5.1"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "tests", "App.Tests", "MathTests.cs"), []byte("namespace App.Tests;\npublic class MathTests { public int V() => 2; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", ".")
		gitRun(t, root, "commit", "-m", "B")
		cB := gitRun(t, root, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(root, "tests", "App.Tests", "MathTests.cs"), []byte("namespace App.Tests;\npublic class MathTests { public int V() => 1; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", ".")
		gitRun(t, root, "commit", "-m", "C")
		cC := gitRun(t, root, "rev-parse", "HEAD")

		sel, err := ix.Select(ctx, Change{Base: cB, Head: cC, ReusePassed: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(sel.Tests) != 1 || len(sel.CachedPassed) != 0 {
			t.Fatalf(".config/dotnet-tools.json edit must invalidate dotnet cache, got tests=%+v cached=%+v", sel.Tests, sel.CachedPassed)
		}
	})
}

func TestTASTINGRecordAuditResultsRejectsIntraUnitFlakyAndSkipped(t *testing.T) {
	// Hole 3a: intra-unit flaky/skipped alongside passing cases MUST refuse caching (and flaky MUST poison prior passes).
	files := map[string]string{
		"pyproject.toml":   "[project]\nname = \"aud3a\"\n",
		"app.py":           "def v(): return 1\n",
		"tests/test_a.py":  "import app\ndef test_ok(): assert app.v() == 1\ndef test_other(): assert app.v() == 1\n",
		"tests/test_b.py":  "import app\ndef test_b(): assert app.v() == 1\n",
		"web/package.json": `{"name":"web","scripts":{"test":"jest"}}`,
		"web/lib.js":       "export const x = 1;\n",
		"web/a.test.js":    "import { x } from './lib.js';\nconsole.log(x);\n",
		"web/e2e.spec.ts":  "import { x } from './lib.js';\nconsole.log(x);\n",
	}
	root := testRepo(t, files)
	state := t.TempDir()
	ctx := context.Background()
	c1 := gitRun(t, root, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def v(): return 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "app.py")
	gitRun(t, root, "commit", "-m", "c2")
	c2 := gitRun(t, root, "rev-parse", "HEAD")

	ix, err := Open(ctx, root, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1) JUnit intra-unit <skipped> alongside passing testcase in tests/test_a.py -> tests/test_a.py NOT cached (tests/test_b.py IS cached).
	junitSkipped := `<?xml version="1.0"?>
<testsuite name="pytest">
  <testcase classname="tests.test_a" name="test_ok" file="tests/test_a.py" time="0.01"/>
  <testcase classname="tests.test_a" name="test_other" file="tests/test_a.py" time="0.00"><skipped message="filtered"/></testcase>
  <testcase classname="tests.test_b" name="test_b" file="tests/test_b.py" time="0.01"/>
</testsuite>`
	resSkip, err := audit.ParseBytes([]byte(junitSkipped), audit.FormatJUnit)
	if err != nil {
		t.Fatal(err)
	}
	n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resSkip})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected only tests/test_b.py recorded (1), got %d", n)
	}
	sel, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sel.CachedPassed) != 1 || sel.CachedPassed[0].Unit != "tests/test_b.py" {
		t.Fatalf("expected only tests/test_b.py elided, got cached=%+v tests=%+v", sel.CachedPassed, sel.Tests)
	}

	// 2) JUnit intra-unit <flakyFailure> in tests/test_b.py MUST poison the previously cached pass for tests/test_b.py!
	junitFlaky := `<?xml version="1.0"?>
<testsuite name="pytest">
  <testcase classname="tests.test_b" name="test_b" file="tests/test_b.py" time="0.01"/>
  <testcase classname="tests.test_b" name="test_b_flake" file="tests/test_b.py" time="0.02"><flakyFailure message="flaked once"/></testcase>
</testsuite>`
	resFlaky, err := audit.ParseBytes([]byte(junitFlaky), audit.FormatJUnit)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resFlaky}); err != nil || n != 0 {
		t.Fatalf("flaky unit must record 0 passes, got n=%d err=%v", n, err)
	}
	selPoisoned, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(selPoisoned.CachedPassed) != 0 {
		t.Fatalf("intra-unit <flakyFailure> must poison prior cache hit, got cached=%+v", selPoisoned.CachedPassed)
	}

	// 3) Unmapped skipped or unmapped flaky case MUST fail closed and record 0 passes across ALL units!
	junitUnmappedSkip := `<?xml version="1.0"?>
<testsuite name="pytest">
  <testcase classname="tests.test_a" name="test_ok" file="tests/test_a.py" time="0.01"/>
  <testcase classname="unknown.ghost" name="test_ghost" file="tests/ghost.py" time="0.00"><skipped message="x"/></testcase>
</testsuite>`
	resUnmappedSkip, err := audit.ParseBytes([]byte(junitUnmappedSkip), audit.FormatJUnit)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resUnmappedSkip}); err != nil || n != 0 {
		t.Fatalf("unmapped skipped case must record 0 passes, got n=%d err=%v", n, err)
	}

	// 4) Jest JSON pending assertion + Playwright skipped/flaky in same file -> NOT cached!
	jestPending := `{"testResults":[{"name":"web/a.test.js","status":"passed","assertionResults":[
		{"fullName":"ok","status":"passed","duration":5},
		{"fullName":"skipped","status":"pending","duration":0}
	]}]}`
	resJest, err := audit.ParseBytes([]byte(jestPending), audit.FormatJestJSON)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resJest}); err != nil || n != 0 {
		t.Fatalf("Jest file with pending assertion must not be cached, got n=%d err=%v", n, err)
	}

	pwFlaky := `{"config":{"rootDir":"` + filepath.ToSlash(filepath.Join(root, "web")) + `"},"suites":[{"title":"e2e.spec.ts","file":"e2e.spec.ts","specs":[
		{"title":"ok","ok":true,"file":"e2e.spec.ts","tests":[{"status":"expected","results":[{"status":"passed","duration":5}]}]},
		{"title":"flake","ok":true,"file":"e2e.spec.ts","tests":[{"status":"flaky","results":[{"status":"failed"},{"status":"passed"}]}]}
	]}]}`
	resPW, err := audit.ParseBytes([]byte(pwFlaky), audit.FormatPlaywright)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resPW}); err != nil || n != 0 {
		t.Fatalf("Playwright file with flaky spec must not be cached, got n=%d err=%v", n, err)
	}
}

func TestTASTINGRecordAuditResultsRejectsPartialVirtualAndGoRuns(t *testing.T) {
	// Hole 3b: filtered partial runs (e.g. mvn test -Dtest=FooTest or go test -run TestA) MUST NOT cache whole units!
	t.Run("maven_partial_vs_complete_class_run", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			"app/pom.xml":                           "<project><modelVersion>4.0.0</modelVersion><groupId>com.ex</groupId><artifactId>app</artifactId><version>1.0</version></project>\n",
			"app/src/main/java/com/ex/Calc.java":    "package com.ex; public class Calc { public static int v() { return 1; } }\n",
			"app/src/test/java/com/ex/FooTest.java": "package com.ex; public class FooTest {}\n",
			"app/src/test/java/com/ex/BarTest.java": "package com.ex; public class BarTest {}\n",
		})
		state := t.TempDir()
		ctx := context.Background()
		c1 := gitRun(t, root, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(root, "app", "src", "main", "java", "com", "ex", "Calc.java"), []byte("package com.ex; public class Calc { public static int v() { return 2; } }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", ".")
		gitRun(t, root, "commit", "-m", "c2")
		c2 := gitRun(t, root, "rev-parse", "HEAD")

		ix, err := Open(ctx, root, Options{StateDir: state})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()

		// Partial run: only FooTest ran (BarTest absent) -> MUST NOT cache maven:app!
		partialXML := `<?xml version="1.0"?>
<testsuite name="com.ex.FooTest">
  <testcase classname="com.ex.FooTest" name="testFoo" time="0.02"/>
</testsuite>`
		resPartial, err := audit.ParseBytes([]byte(partialXML), audit.FormatJUnit)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resPartial}); err != nil || n != 0 {
			t.Fatalf("Hole 3b failed open: partial Maven run (FooTest only, BarTest missing) must record 0, got n=%d err=%v", n, err)
		}

		// Full run: BOTH FooTest and BarTest ran and passed -> maven:app IS cached and elided!
		fullXML := `<?xml version="1.0"?>
<testsuites>
  <testsuite name="com.ex.FooTest"><testcase classname="com.ex.FooTest" name="testFoo" time="0.02"/></testsuite>
  <testsuite name="com.ex.BarTest"><testcase classname="com.ex.BarTest" name="testBar" time="0.03"/></testsuite>
</testsuites>`
		resFull, err := audit.ParseBytes([]byte(fullXML), audit.FormatJUnit)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resFull}); err != nil || n != 1 {
			t.Fatalf("full Maven run with all test files passing should record 1 unit, got n=%d err=%v", n, err)
		}
		sel, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(sel.Tests) != 0 || len(sel.CachedPassed) != 1 || sel.CachedPassed[0].Unit != "maven:app" {
			t.Fatalf("expected maven:app elided after full run, got tests=%+v cached=%+v", sel.Tests, sel.CachedPassed)
		}
	})

	t.Run("go_partial_run_vs_full_pkg_with_lib_no_tests", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			"go.mod":      "module example.com/part\n\ngo 1.25\n",
			"lib/lib.go":  "package lib\n\nfunc V() int { return 1 }\n",
			"a/a_test.go": "package a\n\nimport (\n\t\"testing\"\n\t\"example.com/part/lib\"\n)\n\nfunc TestA(t *testing.T) { _ = lib.V() }\nfunc TestB(t *testing.T) { _ = lib.V() }\n",
		})
		state := t.TempDir()
		ctx := context.Background()
		c1 := gitRun(t, root, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(root, "lib", "lib.go"), []byte("package lib\n\nfunc V() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", ".")
		gitRun(t, root, "commit", "-m", "c2")
		c2 := gitRun(t, root, "rev-parse", "HEAD")

		ix, err := Open(ctx, root, Options{StateDir: state})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()

		// Filtered `go test -json -run TestA ./a`: TestB never ran -> MUST NOT cache go:a!
		partialGoJSON := `{"Action":"pass","Package":"example.com/part/a","Test":"TestA","Elapsed":0.01}
{"Action":"pass","Package":"example.com/part/a","Elapsed":0.02}
`
		resPartial, err := audit.ParseBytes([]byte(partialGoJSON), audit.FormatGoJSON)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resPartial}); err != nil || n != 0 {
			t.Fatalf("filtered Go -run TestA (missing TestB) must record 0, got n=%d err=%v", n, err)
		}

		// Intra-unit t.Skip() on TestB -> MUST NOT cache go:a!
		skippedGoJSON := `{"Action":"pass","Package":"example.com/part/a","Test":"TestA","Elapsed":0.01}
{"Action":"skip","Package":"example.com/part/a","Test":"TestB","Elapsed":0.00}
{"Action":"pass","Package":"example.com/part/a","Elapsed":0.02}
`
		resSkip, err := audit.ParseBytes([]byte(skippedGoJSON), audit.FormatGoJSON)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resSkip}); err != nil || n != 0 {
			t.Fatalf("Go package with skipped TestB must record 0, got n=%d err=%v", n, err)
		}

		// Full `go test -json ./...` where lib has [no test files] (package-level skip) and BOTH TestA & TestB pass -> go:a IS cached!
		fullGoJSON := `{"Action":"skip","Package":"example.com/part/lib","Elapsed":0}
{"Action":"pass","Package":"example.com/part/a","Test":"TestA","Elapsed":0.01}
{"Action":"pass","Package":"example.com/part/a","Test":"TestB","Elapsed":0.01}
{"Action":"pass","Package":"example.com/part/a","Elapsed":0.03}
`
		resFull, err := audit.ParseBytes([]byte(fullGoJSON), audit.FormatGoJSON)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resFull}); err != nil || n != 1 {
			t.Fatalf("full Go run with TestA+TestB passing (and lib no-test-files skip) should record 1, got n=%d err=%v", n, err)
		}
	})

	t.Run("dotnet_trx_partial_and_skipped_vs_complete", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			"tests/App.Tests/App.Tests.csproj": `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup></Project>`,
			"tests/App.Tests/MathTests.cs":     "namespace App.Tests;\npublic class MathTests { public int V() => 1; }\n",
			"tests/App.Tests/OtherTests.cs":    "namespace App.Tests;\npublic class OtherTests { public int V() => 1; }\n",
		})
		state := t.TempDir()
		ctx := context.Background()
		c1 := gitRun(t, root, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(root, "tests", "App.Tests", "MathTests.cs"), []byte("namespace App.Tests;\npublic class MathTests { public int V() => 2; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, root, "add", ".")
		gitRun(t, root, "commit", "-m", "c2")
		c2 := gitRun(t, root, "rev-parse", "HEAD")

		ix, err := Open(ctx, root, Options{StateDir: state})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()

		// 1) Partial TRX (only MathTests ran, OtherTests absent) -> NOT cached.
		trxPartial := `<?xml version="1.0"?><TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">
			<TestDefinitions><UnitTest id="1" storage="/repo/tests/App.Tests/bin/App.Tests.dll"><TestMethod className="App.Tests.MathTests" name="T1"/></UnitTest></TestDefinitions>
			<Results><UnitTestResult testId="1" testName="T1" outcome="Passed"/></Results>
			<ResultSummary outcome="Completed"><Counters total="1" executed="1" passed="1"/></ResultSummary>
		</TestRun>`
		resPart, err := audit.ParseBytes([]byte(trxPartial), audit.FormatTRX)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resPart}); err != nil || n != 0 {
			t.Fatalf("partial TRX (missing OtherTests) must record 0, got n=%d err=%v", n, err)
		}

		// 2) Intra-unit NotExecuted in TRX -> NOT cached.
		trxSkip := `<?xml version="1.0"?><TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">
			<TestDefinitions>
				<UnitTest id="1" storage="/repo/tests/App.Tests/bin/App.Tests.dll"><TestMethod className="App.Tests.MathTests" name="T1"/></UnitTest>
				<UnitTest id="2" storage="/repo/tests/App.Tests/bin/App.Tests.dll"><TestMethod className="App.Tests.OtherTests" name="T2"/></UnitTest>
			</TestDefinitions>
			<Results>
				<UnitTestResult testId="1" testName="T1" outcome="Passed"/>
				<UnitTestResult testId="2" testName="T2" outcome="NotExecuted"/>
			</Results>
			<ResultSummary outcome="Completed"><Counters total="2" executed="1" passed="1" notExecuted="1"/></ResultSummary>
		</TestRun>`
		resSkip, err := audit.ParseBytes([]byte(trxSkip), audit.FormatTRX)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resSkip}); err != nil || n != 0 {
			t.Fatalf("TRX with NotExecuted test must record 0, got n=%d err=%v", n, err)
		}

		// 3) Complete TRX (both MathTests and OtherTests Passed) -> CACHED!
		trxFull := `<?xml version="1.0"?><TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">
			<TestDefinitions>
				<UnitTest id="1" storage="/repo/tests/App.Tests/bin/App.Tests.dll"><TestMethod className="App.Tests.MathTests" name="T1"/></UnitTest>
				<UnitTest id="2" storage="/repo/tests/App.Tests/bin/App.Tests.dll"><TestMethod className="App.Tests.OtherTests" name="T2"/></UnitTest>
			</TestDefinitions>
			<Results>
				<UnitTestResult testId="1" testName="T1" outcome="Passed"/>
				<UnitTestResult testId="2" testName="T2" outcome="Passed"/>
			</Results>
			<ResultSummary outcome="Completed"><Counters total="2" executed="2" passed="2"/></ResultSummary>
		</TestRun>`
		resFull, err := audit.ParseBytes([]byte(trxFull), audit.FormatTRX)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := ix.RecordAuditResults(ctx, Change{Base: c1, Head: c2}, []AuditResult{resFull}); err != nil || n != 1 {
			t.Fatalf("complete TRX covering both test files should record 1, got n=%d err=%v", n, err)
		}
	})
}

func TestResultCacheSkipsKnownFlakyUnit(t *testing.T) {
	files := map[string]string{
		"go.mod":      "module example.com/flaky\n\ngo 1.25\n",
		"lib/lib.go":  "package lib\n\nfunc Value() int { return 1 }\n",
		"a/a_test.go": "package a\n\nimport (\n\t\"testing\"\n\t\"example.com/flaky/lib\"\n)\n\nfunc TestA(t *testing.T) { if lib.Value() == 0 { t.Fatal() } }\n",
	}
	root := testRepo(t, files)
	state := t.TempDir()
	ctx := context.Background()
	c1 := gitRun(t, root, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(root, "lib", "lib.go"), []byte("package lib\n\nfunc Value() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "lib/lib.go")
	gitRun(t, root, "commit", "-m", "v2")
	c2 := gitRun(t, root, "rev-parse", "HEAD")

	ix, err := Open(ctx, root, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// Record a clean pass in TASTING result cache at c2.
	if n, err := ix.RecordPassedResults(ctx, c2, []PassedUnit{{Unit: "go:a", DurationMs: 25}}); err != nil || n != 1 {
		t.Fatalf("RecordPassedResults = (%d, %v), want (1, nil)", n, err)
	}
	// Sanity: before flaky history is recorded, ReusePassed elides go:a.
	sel1, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sel1.CachedPassed) != 1 || sel1.CachedPassed[0].Unit != "go:a" {
		t.Fatalf("expected initial cache hit for go:a, got %+v", sel1.CachedPassed)
	}

	// Now record BOTH a pass and a fail on the identical git tree c2 in durable audit history (without --record-results).
	passJSON := "{\"Action\":\"pass\",\"Package\":\"example.com/flaky/a\",\"Test\":\"TestA\",\"Elapsed\":0.01}\n" +
		"{\"Action\":\"pass\",\"Package\":\"example.com/flaky/a\",\"Elapsed\":0.02}\n"
	failJSON := "{\"Action\":\"fail\",\"Package\":\"example.com/flaky/a\",\"Test\":\"TestA\",\"Elapsed\":0.01}\n" +
		"{\"Action\":\"fail\",\"Package\":\"example.com/flaky/a\",\"Elapsed\":0.02}\n"
	resPass, err := audit.ParseBytes([]byte(passJSON), audit.FormatGoJSON)
	if err != nil {
		t.Fatal(err)
	}
	resFail, err := audit.ParseBytes([]byte(failJSON), audit.FormatGoJSON)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Audit(ctx, Change{Base: c1, Head: c2}, []AuditResult{resPass}); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Audit(ctx, Change{Base: c1, Head: c2}, []AuditResult{resFail}); err != nil {
		t.Fatal(err)
	}

	// Fail-closed V9+V11 seam: once durable audit history knows go:a is flaky, ReusePassed MUST NOT elide it!
	sel2, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sel2.CachedPassed) != 0 {
		t.Fatalf("known-flaky unit go:a must never be elided by result cache, got CachedPassed=%+v", sel2.CachedPassed)
	}
	if len(sel2.Tests) != 1 || sel2.Tests[0].Unit != "go:a" || !sel2.Tests[0].Flaky {
		t.Fatalf("expected go:a kept in Tests with Flaky=true, got %+v", sel2.Tests)
	}
}

func TestResultCacheInvalidatedByNextestConfig(t *testing.T) {
	files := map[string]string{
		"Cargo.toml":           "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		".config/nextest.toml": "[profile.default]\nretries = 0\n",
		"src/lib.rs":           "pub fn val() -> i32 { 1 }\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn it_works() { assert_eq!(super::val(), 1); }\n}\n",
		"bgraph.toml":          "[options]\nrust_runner = \"auto\"\n",
	}
	root := testRepo(t, files)
	state := t.TempDir()
	ctx := context.Background()
	c1 := gitRun(t, root, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(root, "src", "lib.rs"), []byte("pub fn val() -> i32 { 2 }\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn it_works() { assert_eq!(super::val(), 2); }\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "src/lib.rs")
	gitRun(t, root, "commit", "-m", "v2")
	c2 := gitRun(t, root, "rev-parse", "HEAD")

	ix, err := Open(ctx, root, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	selBase, err := ix.Select(ctx, Change{Base: c1, Head: c2})
	if err != nil {
		t.Fatal(err)
	}
	var libUnit string
	for _, u := range selBase.Tests {
		if strings.HasSuffix(u.Unit, "::lib") {
			libUnit = u.Unit
			break
		}
	}
	if libUnit == "" {
		t.Fatalf("expected Rust lib unit, got %+v", selBase.Tests)
	}

	if n, err := ix.RecordPassedResults(ctx, c2, []PassedUnit{{Unit: libUnit, DurationMs: 40}}); err != nil || n != 1 {
		t.Fatalf("RecordPassedResults(%s) = (%d, %v), want (1, nil)", libUnit, n, err)
	}
	// Sanity: cache hit at c2.
	selHit, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(selHit.CachedPassed) != 1 || selHit.CachedPassed[0].Unit != libUnit {
		t.Fatalf("expected cache hit for %s, got %+v", libUnit, selHit.CachedPassed)
	}

	// Mutating .config/nextest.toml in c3, then editing src/lib.rs back to v2 bytes in c4 (a clean non-widened diff c3..c4):
	// the fingerprint MUST still miss the c2 cache because .config/nextest.toml is hashed into the Rust unit fingerprint!
	if err := os.WriteFile(filepath.Join(root, ".config", "nextest.toml"), []byte("[profile.default]\nretries = 2\nfail-fast = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "lib.rs"), []byte("pub fn val() -> i32 { 3 }\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn it_works() { assert_eq!(super::val(), 3); }\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", ".config/nextest.toml", "src/lib.rs")
	gitRun(t, root, "commit", "-m", "nextest config tweak")
	c3 := gitRun(t, root, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(root, "src", "lib.rs"), []byte("pub fn val() -> i32 { 2 }\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn it_works() { assert_eq!(super::val(), 2); }\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "src/lib.rs")
	gitRun(t, root, "commit", "-m", "revert lib.rs to v2 under new nextest config")
	c4 := gitRun(t, root, "rev-parse", "HEAD")

	selMiss, err := ix.Select(ctx, Change{Base: c3, Head: c4, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(selMiss.Widening) != 0 {
		t.Fatalf("expected non-widened diff c3..c4, got widening=%+v", selMiss.Widening)
	}
	if len(selMiss.CachedPassed) != 0 {
		t.Fatalf("modified .config/nextest.toml must change Rust fingerprint and miss c2 cache, got CachedPassed=%+v", selMiss.CachedPassed)
	}
	if !slices.ContainsFunc(selMiss.Tests, func(s SelectedTest) bool { return s.Unit == libUnit }) {
		t.Fatalf("expected %s to run on cache miss, got %+v", libUnit, selMiss.Tests)
	}
}

func TestResultCacheRefusesContractCoupledUnit(t *testing.T) {
	// Fail-closed V11+V12 seam: any unit with an EdgeContract dependency (MICROSCOPE) must be refused by
	// RecordPassedResults and never elided by ReusePassed.
	files := map[string]string{
		"proto/order.proto": "syntax = \"proto3\";\npackage acme;\nmessage OrderRecord { string id = 1; }\n",
		"go.mod":            "module example.com/ct\n\ngo 1.25\n",
		"orders/o.go":       "package orders\ntype OrderRecord struct{ ID string }\nfunc Value() int { return 1 }\n",
		"orders/o_test.go":  "package orders\nimport \"testing\"\nfunc TestO(t *testing.T) { _ = OrderRecord{}; _ = Value() }\n",
		"plain/p.go":        "package plain\nfunc Val() int { return 1 }\n",
		"plain/p_test.go":   "package plain\nimport \"testing\"\nfunc TestP(t *testing.T) { _ = Val() }\n",
	}
	root := testRepo(t, files)
	state := t.TempDir()
	ctx := context.Background()
	c1 := gitRun(t, root, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(root, "orders", "o.go"), []byte("package orders\ntype OrderRecord struct{ ID string }\nfunc Value() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "plain", "p.go"), []byte("package plain\nfunc Val() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", ".")
	gitRun(t, root, "commit", "-m", "v2")
	c2 := gitRun(t, root, "rev-parse", "HEAD")

	ix, err := Open(ctx, root, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// Recording both go:orders (contract-coupled) and go:plain (pure Go) must record ONLY go:plain.
	n, err := ix.RecordPassedResults(ctx, c2, []PassedUnit{
		{Unit: "go:orders", DurationMs: 15},
		{Unit: "go:plain", DurationMs: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected exactly 1 recorded unit (go:plain only, refusing EdgeContract go:orders), got %d", n)
	}

	sel, err := ix.Select(ctx, Change{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sel.CachedPassed) != 1 || sel.CachedPassed[0].Unit != "go:plain" {
		t.Fatalf("expected only go:plain cached, got CachedPassed=%+v", sel.CachedPassed)
	}
	if len(sel.Tests) != 1 || sel.Tests[0].Unit != "go:orders" {
		t.Fatalf("expected go:orders to remain in Tests (never elided), got Tests=%+v", sel.Tests)
	}
}
