package bgraph_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
)

func initPolyglotRepo(t *testing.T, files map[string]string) string {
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
	runGit := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false"}, args...)...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	runGit("init", "-q", "-b", "main")
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "init")
	return root
}

func assertCleanRepo(t *testing.T, root string) {
	t.Helper()
	cmd := exec.Command("git", "status", "--porcelain")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git status: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("expected zero disk mutation, got dirty git status:\n%s", out)
	}
}

func TestImpactPreviewCatchesManifestConfigAndRuleWideningsZeroMutation(t *testing.T) {
	root := initPolyglotRepo(t, map[string]string{
		"bgraph.toml": `
[[rule]]
paths = ["schema/**"]
affects = ["go-svc"]
reason = "OpenAPI schema drives go-svc contract tests"
`,
		"schema/api.yaml": "openapi: 3.1.0\n",
		"Makefile":        "test:\n\techo ok\n",

		// Node/TypeScript project
		"web/package.json":     `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`,
		"web/tsconfig.json":    `{"compilerOptions":{"strict":true}}`,
		"web/src/core.ts":      "export const v = 1\n",
		"web/src/hub.ts":       "export { v } from './core'\n",
		"web/src/a.test.ts":    "import { v } from './hub'\nconsole.log(v)\n",
		"web/src/b.test.ts":    "import { v } from './hub'\nconsole.log(v)\n",
		"web/src/c.test.ts":    "import { v } from './hub'\nconsole.log(v)\n",
		"web/src/solo.test.ts": "console.log('solo')\n",

		// Rust crate
		"rs-lib/Cargo.toml": "[package]\nname = \"rs-lib\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"rs-lib/src/lib.rs": "pub fn add(a: i32, b: i32) -> i32 { a + b }\n#[cfg(test)]\nmod tests { #[test] fn it_works() { assert_eq!(super::add(1, 2), 3); } }\n",

		// Go module
		"go-svc/go.mod":         "module example.com/gosvc\n\ngo 1.24\n",
		"go-svc/auth/auth.go":   "package auth\nfunc Check() bool { return true }\n",
		"go-svc/auth/a_test.go": "package auth\nimport \"testing\"\nfunc TestCheck(t *testing.T) { if !Check() { t.Fatal() } }\n",
		"go-svc/util/u.go":      "package util\nfunc Ping() string { return \"pong\" }\n",
		"go-svc/util/u_test.go": "package util\nimport \"testing\"\nfunc TestPing(t *testing.T) { if Ping() == \"\" { t.Fatal() } }\n",
	})

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// Contrast with Dependents: tsconfig.json, Cargo.toml, go.mod, and schema/api.yaml are NOT file-graph nodes (0 tests in Dependents)!
	for _, target := range []struct {
		file       string
		wantScope  bgraph.Tier
		wantRisk   bgraph.ImpactRisk
		wantReason string
		minTests   int
	}{
		{"web/tsconfig.json", bgraph.TierModule, bgraph.RiskHigh, bgraph.ReasonTestConfig, 4},
		{"rs-lib/Cargo.toml", bgraph.TierModule, bgraph.RiskHigh, bgraph.ReasonManifestChanged, 1},
		{"go-svc/go.mod", bgraph.TierModule, bgraph.RiskHigh, bgraph.ReasonManifestChanged, 2},
		{"Makefile", bgraph.TierFull, bgraph.RiskUnknown, bgraph.ReasonGlobalInput, 7},
	} {
		deps, err := ix.Dependents(ctx, bgraph.DependentsQuery{Files: []string{target.file}})
		if err != nil {
			t.Fatal(err)
		}
		if len(deps.Tests) != 0 {
			t.Fatalf("Dependents(%s) unexpectedly returned %d tests", target.file, len(deps.Tests))
		}

		imp, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{target.file}})
		if err != nil {
			t.Fatalf("ImpactPreview(%s): %v", target.file, err)
		}
		if imp.Scope != target.wantScope {
			t.Errorf("ImpactPreview(%s).Scope = %s, want %s (widening=%+v)", target.file, imp.Scope, target.wantScope, imp.Widening)
		}
		if imp.Risk != target.wantRisk {
			t.Errorf("ImpactPreview(%s).Risk = %s, want %s (reason=%s)", target.file, imp.Risk, target.wantRisk, imp.RiskReason)
		}
		if imp.SelectedTotal < target.minTests {
			t.Errorf("ImpactPreview(%s).SelectedTotal = %d, want >= %d", target.file, imp.SelectedTotal, target.minTests)
		}
		hasReason := slices.ContainsFunc(imp.Widening, func(w bgraph.Widening) bool { return w.Reason == target.wantReason })
		if !hasReason {
			t.Errorf("ImpactPreview(%s).Widening = %+v, missing reason %q", target.file, imp.Widening, target.wantReason)
		}
	}

	// bgraph.toml [[rule]] target ("schema/api.yaml" -> go-svc tests, while Dependents returns 0 tests)
	ruleImp, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{"schema/api.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	if ruleImp.Scope != bgraph.TierGraph || ruleImp.SelectedTotal != 2 || len(ruleImp.Commands) == 0 {
		t.Fatalf("ImpactPreview(schema/api.yaml) = %+v", ruleImp)
	}

	// Bottleneck hub detection: editing web/src/core.ts flows through web/src/hub.ts to 3 test units.
	hubImp, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{"web/src/core.ts"}})
	if err != nil {
		t.Fatal(err)
	}
	if hubImp.Scope != bgraph.TierGraph || hubImp.SelectedTotal != 3 {
		t.Fatalf("ImpactPreview(web/src/core.ts) = %+v", hubImp)
	}
	if len(hubImp.Hubs) == 0 || hubImp.Hubs[0].Path != "web/src/hub.ts" || hubImp.Hubs[0].TestsThrough != 3 {
		t.Errorf("expected top hub web/src/hub.ts (3 tests), got %+v", hubImp.Hubs)
	}

	// Isolated 1-test precise edit in a >=15-unit repo gets RiskLow; here 1/7 = 14.3% >= 10% gets RiskMedium.
	soloImp, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{"go-svc/util/u.go"}})
	if err != nil {
		t.Fatal(err)
	}
	if soloImp.Scope != bgraph.TierGraph || soloImp.SelectedTotal != 1 || soloImp.Risk != bgraph.RiskMedium {
		t.Errorf("ImpactPreview(go-svc/util/u.go): scope=%s selected=%d total=%d risk=%s",
			soloImp.Scope, soloImp.SelectedTotal, soloImp.TotalUnits, soloImp.Risk)
	}

	// Hypothetical Status="A" on a brand-new unknown file inside web/ triggers ReasonUnknownFile widening without touching disk!
	addImp, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{"web/mystery.bin"}, Status: "A"})
	if err != nil {
		t.Fatal(err)
	}
	if addImp.Scope != bgraph.TierModule || addImp.Risk != bgraph.RiskHigh {
		t.Errorf("ImpactPreview(A web/mystery.bin) = scope:%s risk:%s widening:%+v", addImp.Scope, addImp.Risk, addImp.Widening)
	}

	assertCleanRepo(t, root)
}

func TestImpactPreviewFailClosedLowAndUnknownRisk(t *testing.T) {
	files := map[string]string{
		"package.json": `{"name":"big","devDependencies":{"vitest":"^1.0.0"}}`,
		"src/leaf.ts":  "export const leaf = 1\n",
	}
	for i := 0; i < 20; i++ {
		src := fmt.Sprintf("src/m%02d.ts", i)
		tst := fmt.Sprintf("src/m%02d.test.ts", i)
		files[src] = fmt.Sprintf("export const m%d = %d\n", i, i)
		if i == 0 {
			files[tst] = "import { leaf } from './leaf'\nconsole.log(leaf)\n"
		} else {
			files[tst] = fmt.Sprintf("import { m%d } from './m%02d'\nconsole.log(m%d)\n", i, i, i)
		}
	}
	root := initPolyglotRepo(t, files)
	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1/20 = 5% blast share, 0 widenings, 0 unresolved -> strictly RiskLow!
	low, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{"src/leaf.ts"}})
	if err != nil {
		t.Fatal(err)
	}
	if low.Risk != bgraph.RiskLow || low.SelectedTotal != 1 || low.TotalUnits != 20 {
		t.Fatalf("expected RiskLow (1/20), got risk=%s (%s) selected=%d/%d", low.Risk, low.RiskReason, low.SelectedTotal, low.TotalUnits)
	}

	// Add a dynamic import in scope -> Risk MUST become UNKNOWN (never LOW!).
	if err := os.WriteFile(filepath.Join(root, "src", "loader.ts"), []byte("export const load = (p: string) => import(p)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unk, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{"src/leaf.ts"}})
	if err != nil {
		t.Fatal(err)
	}
	if unk.Risk != bgraph.RiskUnknown || len(unk.Unresolved) == 0 {
		t.Fatalf("expected RiskUnknown when dynamic import is in scope, got risk=%s unresolved=%+v", unk.Risk, unk.Unresolved)
	}
}

func TestFailFastOrderingTiersRTPAddAndExactSetEquality(t *testing.T) {
	files := map[string]string{
		"package.json": `{"name":"prio","devDependencies":{"vitest":"^1.0.0"}}`,
		// 3 edited source files: a.ts (5 direct 1-hop tests), b.ts (1 direct 1-hop test), c.ts (1 direct 1-hop test)
		"src/a.ts": "export const a = 1\n",
		"src/b.ts": "export const b = 1\n",
		"src/c.ts": "export const c = 1\n",
		// 2-hop and 3-hop chain off a.ts
		"src/mid1.ts": "import { a } from './a'\nexport const m1 = a\n",
		"src/mid2.ts": "import { m1 } from './mid1'\nexport const m2 = m1\n",

		// Tier-1 tests: alphabetically a_01..a_05 come BEFORE m_b and n_c, so alpha runs all 5 a-tests before b or c!
		"src/a_01.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/a_02.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/a_03.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/a_04.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/a_05.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/m_b.test.ts":  "import { b } from './b'\nconsole.log(b)\n",
		"src/n_c.test.ts":  "import { c } from './c'\nconsole.log(c)\n",

		// Tier-2 tests (2-hop and 3-hop, named with '0_' prefix so alpha puts them FIRST, whereas fail-fast puts them AFTER Tier 1!)
		"src/0_hop2.test.ts": "import { m1 } from './mid1'\nconsole.log(m1)\n",
		"src/0_hop3.test.ts": "import { m2 } from './mid2'\nconsole.log(m2)\n",

		// Directly edited test & previously_failed test (named with 'z_' prefix so alpha puts them LAST, whereas fail-fast puts them FIRST in Tier 0!)
		"src/z_edited.test.ts": "console.log('edited test v1')\n",
		"src/z_failed.test.ts": "console.log('previously failed')\n",

		// Separate subproject whose manifest changes -> widened Tier 3 tests (named '00_widened.test.ts' so alpha puts it very first!)
		"sub/package.json":       `{"name":"sub","dependencies":{"left-pad":"1.0.0"},"devDependencies":{"vitest":"^1.0.0"}}`,
		"sub/00_widened.test.ts": "console.log('widened')\n",
	}
	root := initPolyglotRepo(t, files)

	// Apply edits in working tree.
	for rel, content := range map[string]string{
		"src/a.ts":             "export const a = 2\n",
		"src/b.ts":             "export const b = 2\n",
		"src/c.ts":             "export const c = 2\n",
		"src/z_edited.test.ts": "console.log('edited test v2')\n",
		"sub/package.json":     `{"name":"sub","dependencies":{"left-pad":"2.0.0"},"devDependencies":{"vitest":"^1.0.0"}}`,
	} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	alphaSel, err := ix.Select(ctx, bgraph.Change{
		Base:             "HEAD",
		Worktree:         true,
		PreviouslyFailed: []string{"src/z_failed.test.ts"},
		Order:            bgraph.OrderAlpha,
	})
	if err != nil {
		t.Fatal(err)
	}

	ffSel, err := ix.Select(ctx, bgraph.Change{
		Base:             "HEAD",
		Worktree:         true,
		PreviouslyFailed: []string{"src/z_failed.test.ts"},
		Order:            bgraph.OrderFailFast,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Hard invariant 1: EXACT test set equality (zero tests dropped or duplicated!).
	alphaIDs := make([]string, len(alphaSel.Tests))
	ffIDs := make([]string, len(ffSel.Tests))
	for i := range alphaSel.Tests {
		alphaIDs[i] = alphaSel.Tests[i].Unit
	}
	for i := range ffSel.Tests {
		ffIDs[i] = ffSel.Tests[i].Unit
	}
	ffSorted := slices.Clone(ffIDs)
	slices.Sort(ffSorted)
	if !slices.Equal(alphaIDs, ffSorted) {
		t.Fatalf("fail-fast changed selected test set!\nalpha: %v\nff:    %v", alphaIDs, ffIDs)
	}

	indexOf := func(id string) int {
		idx := slices.Index(ffIDs, id)
		if idx < 0 {
			t.Fatalf("missing %s in %v", id, ffIDs)
		}
		return idx
	}

	// Tier 0: previously_failed (rank 0) -> edited test (rank 1).
	if ffIDs[0] != "src/z_failed.test.ts" || ffIDs[1] != "src/z_edited.test.ts" {
		t.Fatalf("Tier 0 mismatch: got first two %v", ffIDs[:2])
	}

	// Tier 1 RTP_add diversity: the first 3 Tier-1 tests (indices 2, 3, 4) MUST cover all 3 edited files (a.ts, b.ts, c.ts)
	// rather than running all 5 a_*.test.ts tests before m_b.test.ts and n_c.test.ts!
	firstThreeTier1 := ffIDs[2:5]
	if !slices.Contains(firstThreeTier1, "src/a_01.test.ts") ||
		!slices.Contains(firstThreeTier1, "src/m_b.test.ts") ||
		!slices.Contains(firstThreeTier1, "src/n_c.test.ts") {
		t.Fatalf("RTP_add failed to diversify across a.ts, b.ts, c.ts in first 3 Tier-1 slots: got %v (full=%v)", firstThreeTier1, ffIDs)
	}

	// Tier 2: 2-hop strictly after all Tier-1 1-hop tests, and 2-hop strictly before 3-hop!
	lastTier1 := max(indexOf("src/a_05.test.ts"), max(indexOf("src/m_b.test.ts"), indexOf("src/n_c.test.ts")))
	hop2Idx := indexOf("src/0_hop2.test.ts")
	hop3Idx := indexOf("src/0_hop3.test.ts")
	widenedIdx := indexOf("sub/00_widened.test.ts")
	if !(lastTier1 < hop2Idx && hop2Idx < hop3Idx && hop3Idx < widenedIdx) {
		t.Fatalf("tier ordering violated: lastTier1=%d hop2=%d hop3=%d widened=%d (order=%v)",
			lastTier1, hop2Idx, hop3Idx, widenedIdx, ffIDs)
	}

	// Runner commands also honor fail-fast order: root project's precise command runs BEFORE sub/'s widened command,
	// and inside root's vitest command z_failed.test.ts appears BEFORE 0_hop3.test.ts!
	plan, err := bgraph.Commands(ffSel, bgraph.CommandOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Commands) != 2 || plan.Commands[0].Project != "." || plan.Commands[1].Project != "sub" {
		t.Fatalf("expected root precise command before widened sub command, got %+v", plan.Commands)
	}
	sh := plan.Commands[0].Shell
	if strings.Index(sh, "src/z_failed.test.ts") > strings.Index(sh, "src/0_hop3.test.ts") {
		t.Errorf("command operand order did not preserve fail-fast priority: %s", sh)
	}

	// Deserialized alpha Selection passed directly to Commands(..., Order: OrderFailFast) must still place previously_failed
	// (`src/z_failed.test.ts`) strictly BEFORE an alphabetically-earlier edited test!
	if err := os.WriteFile(filepath.Join(root, "src", "00_edited.test.ts"), []byte("console.log('edited early test')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	alphaWithEarlyEdit, err := ix.Select(ctx, bgraph.Change{
		Base:             "HEAD",
		Worktree:         true,
		PreviouslyFailed: []string{"src/z_failed.test.ts"},
		Order:            bgraph.OrderAlpha,
	})
	if err != nil {
		t.Fatal(err)
	}
	alphaWithEarlyEdit.Order = ""
	planFromAlpha, err := bgraph.Commands(alphaWithEarlyEdit, bgraph.CommandOptions{Order: bgraph.OrderFailFast})
	if err != nil {
		t.Fatal(err)
	}
	shAlpha := planFromAlpha.Commands[0].Shell
	if strings.Index(shAlpha, "src/z_failed.test.ts") > strings.Index(shAlpha, "src/00_edited.test.ts") {
		t.Fatalf("OrderSelectedFailFast did not rank previously_failed ahead of edited test: %s", shAlpha)
	}
}

func TestImpactPreviewFullThresholdAndOutsideRepoPaths(t *testing.T) {
	root := initPolyglotRepo(t, map[string]string{
		"package.json":  `{"name":"thresh","devDependencies":{"vitest":"^1.0.0"}}`,
		"src/a.ts":      "export const a = 1\n",
		"src/a.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/b.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/c.test.ts": "console.log('c')\n",
	})

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1. Inside-repo absolute path succeeds.
	inRepoAbs := filepath.Join(root, "src", "a.ts")
	resIn, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{inRepoAbs}})
	if err != nil || resIn.Scope != bgraph.TierGraph || resIn.SelectedTotal != 2 {
		t.Fatalf("inside-repo absolute path failed: res=%+v err=%v", resIn, err)
	}

	// 2. Outside-repo absolute paths (Unix and Windows drive paths) and parent traversal must error out.
	outsideUnix := filepath.Join(t.TempDir(), "outside.ts")
	for _, bad := range []string{outsideUnix, "/etc/passwd", `C:\outside\foo.go`, "../outside.ts"} {
		if _, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{bad}}); err == nil {
			t.Errorf("expected error for outside-repo path %q, got nil", bad)
		}
	}

	// 3. FullThreshold fallback in Commands promotes ImpactPreview to fail-closed TierFull / RiskUnknown / BlastShare=1.0!
	resFull, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{
		Files:          []string{"src/a.ts"},
		CommandOptions: bgraph.CommandOptions{FullThreshold: 0.5}, // 2/3 = 66.7% > 50%
	})
	if err != nil {
		t.Fatal(err)
	}
	if resFull.Scope != bgraph.TierFull || resFull.Risk != bgraph.RiskUnknown ||
		resFull.BlastShare != 1.0 || resFull.SelectedTotal != 3 || resFull.PreciseTotal != 0 || len(resFull.Commands) != 0 {
		t.Fatalf("FullThreshold fallback did not promote ImpactPreview to fail-closed TierFull: %+v", resFull)
	}
}

func TestImpactPreviewIgnoresSemanticNoop(t *testing.T) {
	// Even when bgraph.toml enables [precision] semantic_noop = true (V5), ImpactPreview (V8) simulates a real
	// hypothetical edit on 'M' files (where BaseTree and HeadTree have identical bytes) and must NOT skip them as no-ops!
	root := initPolyglotRepo(t, map[string]string{
		"bgraph.toml":   "[precision]\nsemantic_noop = true\n",
		"package.json":  `{"name":"noop-impact","devDependencies":{"vitest":"^1.0.0"}}`,
		"src/a.ts":      "export const a = 1\n",
		"src/a.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/b.test.ts": "console.log('b')\n",
	})

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	res, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{"src/a.ts"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Scope != bgraph.TierGraph || res.SelectedTotal != 1 || len(res.Tests) != 1 || res.Tests[0].Unit != "src/a.test.ts" {
		t.Fatalf("ImpactPreview was falsely suppressed by semantic_noop=true: %+v", res)
	}
}

func TestImpactPreviewContractSpecDoesNotEarlyCutoff(t *testing.T) {
	// Previewing a hypothetical 'M' edit on a polyglot .proto contract spec (V8+V12) must NOT trigger
	// MICROSCOPE's identical-bytes early cutoff; it must report all cross-language consumers.
	root := initPolyglotRepo(t, map[string]string{
		"proto/order.proto":         "syntax = \"proto3\";\npackage acme;\nmessage OrderItem { string id = 1; }\n",
		"go-svc/go.mod":             "module example.com/orders\n\ngo 1.25\n",
		"go-svc/orders/o.go":        "package orders\ntype OrderItem struct{ ID string }\n",
		"go-svc/orders/o_test.go":   "package orders\nimport \"testing\"\nfunc TestOrder(t *testing.T) { _ = OrderItem{} }\n",
		"web/package.json":          `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`,
		"web/src/checkout.ts":       "export interface OrderItem { id: string }\nexport const ok = (o: OrderItem) => o.id;\n",
		"web/src/checkout.test.ts":  "import { ok } from './checkout';\nconsole.log(ok({ id: '1' }));\n",
		"web/src/unrelated.test.ts": "console.log('unrelated');\n",
	})

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	res, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{Files: []string{"proto/order.proto"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Scope != bgraph.TierGraph || res.SelectedTotal != 2 {
		t.Fatalf("ImpactPreview(proto/order.proto) = scope:%s selected:%d tests:%+v widening:%+v",
			res.Scope, res.SelectedTotal, res.Tests, res.Widening)
	}
	units := []string{res.Tests[0].Unit, res.Tests[1].Unit}
	if !slices.Contains(units, "go:go-svc/orders") || !slices.Contains(units, "web/src/checkout.test.ts") {
		t.Fatalf("expected Go + TS contract consumers, got %v", units)
	}
}
