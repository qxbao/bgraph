package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
)

func TestWaterFillFairness(t *testing.T) {
	// High-fan-out bucket [150] must NOT starve small buckets [4, 3] under cap=20 -> [13, 4, 3].
	got := WaterFill([]int{150, 4, 3}, 20)
	want := []int{13, 4, 3}
	if !slices.Equal(got, want) {
		t.Fatalf("WaterFill([150,4,3], 20) = %v, want %v", got, want)
	}

	// Cap larger than sum returns exact counts.
	if got2 := WaterFill([]int{5, 2}, 100); !slices.Equal(got2, []int{5, 2}) {
		t.Fatalf("WaterFill([5,2], 100) = %v", got2)
	}

	// Deterministic remainder distribution across equal buckets: [10, 10, 10] at cap=8 -> [3, 3, 2].
	if got3 := WaterFill([]int{10, 10, 10}, 8); !slices.Equal(got3, []int{3, 3, 2}) {
		t.Fatalf("WaterFill([10,10,10], 8) = %v, want [3 3 2]", got3)
	}
}

func TestForgivingInputCoercionAndTypes(t *testing.T) {
	var sl StringList
	if err := json.Unmarshal([]byte(`"src/a.go, src/b.go , "`), &sl); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal([]string(sl), []string{"src/a.go", "src/b.go"}) {
		t.Fatalf("StringList = %v", sl)
	}

	var fi FlexInt
	if err := json.Unmarshal([]byte(`"42"`), &fi); err != nil || int(fi) != 42 {
		t.Fatalf("FlexInt = %v, err=%v", fi, err)
	}

	root := initTestRepo(t, map[string]string{
		"package.json":  `{"name":"coerce","devDependencies":{"vitest":"^1.0.0"}}`,
		"src/a.ts":      "export const a = 1\n",
		"src/b.ts":      "export const b = 1\n",
		"src/a.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/b.test.ts": "import { b } from './b'\nconsole.log(b)\n",
	})
	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	tools := NewTools(ix)

	// String-encoded files list, limit, compact, and text_only all coerce cleanly in Tools.Call!
	res, err := tools.Call(ctx, ToolDependents, json.RawMessage(`{"files":"src/a.ts, src/b.ts","limit":"10","compact":"true","text_only":"true"}`))
	if err != nil {
		t.Fatalf("coerced Dependents Call failed: %v", err)
	}
	if !res.TextOnly {
		t.Errorf("expected res.TextOnly=true")
	}
	out := res.Structured.(DependentsOutput)
	if out.DependentsTotal != 2 || !out.Compact || out.Limit != 10 {
		t.Fatalf("unexpected coerced DependentsOutput: %+v", out)
	}

	// Unknown fields are STILL rejected!
	if _, err := tools.Call(ctx, ToolDependents, json.RawMessage(`{"files":"src/a.ts","not_a_field":1}`)); err == nil {
		t.Errorf("expected unknown field to be rejected")
	}
}

func TestBudgetTokensWaterFillNeverCutsFailClosedSections(t *testing.T) {
	files := map[string]string{
		"package.json": `{"name":"budget","devDependencies":{"vitest":"^1.0.0"}}`,
		"src/hot.ts":   "export const hot = 1\n",
		"src/rare1.ts": "export const r1 = 1\n",
		"src/rare2.ts": "export const r2 = 1\n",
		"src/dyn.ts":   "export const dyn = (p: string) => import(p)\n",
	}
	for i := 0; i < 40; i++ {
		files[fmt.Sprintf("src/hot_%02d.test.ts", i)] = "import { hot } from './hot'\nconsole.log(hot)\n"
	}
	files["src/z_rare1.test.ts"] = "import { r1 } from './rare1'\nconsole.log(r1)\n"
	files["src/z_rare2.test.ts"] = "import { r2 } from './rare2'\nconsole.log(r2)\n"

	root := initTestRepo(t, files)
	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	tools := NewTools(ix)

	// Multi-file dependents_of with tight budget_tokens: waterFill must preserve rare1 and rare2 dependents AND keep Unresolved intact!
	deps, err := tools.Dependents(ctx, DependentsInput{
		Files:        []string{"src/hot.ts", "src/rare1.ts", "src/rare2.ts"},
		Compact:      true,
		TextOnly:     true,
		BudgetTokens: 220,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !deps.Truncated || deps.DependentsTotal != 42 {
		t.Fatalf("expected truncated DependentsTotal=42, got %+v", deps)
	}
	if len(deps.Unresolved) != 1 || deps.Risk != bgraph.RiskUnknown {
		t.Fatalf("fail-closed Unresolved/Risk must NEVER be truncated: risk=%s unresolved=%+v", deps.Risk, deps.Unresolved)
	}
	hasRare1 := slices.ContainsFunc(deps.Dependents, func(d Dependent) bool { return d.File == "src/z_rare1.test.ts" })
	hasRare2 := slices.ContainsFunc(deps.Dependents, func(d Dependent) bool { return d.File == "src/z_rare2.test.ts" })
	if !hasRare1 || !hasRare2 {
		t.Fatalf("waterFill starved small queried files! kept dependents=%+v", deps.Dependents)
	}

	// Even an extreme budget_tokens=1 on ImpactPreview NEVER truncates Scope, Risk, Widening, Unresolved, or Commands!
	imp, err := tools.ImpactPreview(ctx, ImpactPreviewInput{
		Files:        []string{"package.json"},
		Compact:      true,
		TextOnly:     true,
		BudgetTokens: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(imp.Widening) == 0 || len(imp.Unresolved) == 0 || len(imp.Commands) == 0 || imp.Risk != bgraph.RiskUnknown {
		t.Fatalf("extreme budget_tokens truncated fail-closed fields: %+v", imp)
	}
	for _, line := range []string{"risk: UNKNOWN", "complete: false", "next:"} {
		if !strings.Contains(imp.Text(), line) {
			t.Errorf("ImpactPreview.Text() missing %q:\n%s", line, imp.Text())
		}
	}
}

func TestWaterFillFairnessWhenBucketExceedsLimitWithBudgetTokens(t *testing.T) {
	files := map[string]string{
		"pkgs/a/package.json": `{"name":"pkg-a","devDependencies":{"vitest":"^1.0.0"}}`,
		"pkgs/a/src/hot.ts":   "export const hot = 1\n",
		"pkgs/z/package.json": `{"name":"pkg-z","devDependencies":{"vitest":"^1.0.0"}}`,
		"pkgs/z/src/rare.ts":  "export const rare = 1\n",
	}
	for i := 0; i < 25; i++ {
		files[fmt.Sprintf("pkgs/a/src/hot_%02d.test.ts", i)] = "import { hot } from './hot'\nconsole.log(hot)\n"
	}
	files["pkgs/z/src/z_01.test.ts"] = "import { rare } from './rare'\nconsole.log(rare)\n"
	files["pkgs/z/src/z_02.test.ts"] = "import { rare } from './rare'\nconsole.log(rare)\n"

	root := initTestRepo(t, files)
	if err := os.WriteFile(filepath.Join(root, "pkgs/a/src/hot.ts"), []byte("export const hot = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkgs/z/src/rare.ts"), []byte("export const rare = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	tools := NewTools(ix)

	// Bucket 0 (`pkgs/a`, `pkgs/a/src/hot.ts`) has 25 items > Limit=12, while bucket 1 (`pkgs/z`, `pkgs/z/src/rare.ts`) has 2 items.
	// With BOTH Limit=12 and BudgetTokens=180 set, waterFill must preserve `pkgs/z` items in Dependents, Affected, and ImpactPreview!
	deps, err := tools.Dependents(ctx, DependentsInput{
		Files:        []string{"pkgs/a/src/hot.ts", "pkgs/z/src/rare.ts"},
		Limit:        12,
		BudgetTokens: 180,
		Compact:      true,
		TextOnly:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(deps.Dependents, func(d Dependent) bool { return strings.HasPrefix(d.File, "pkgs/z/") }) {
		t.Fatalf("Dependents starved small bucket when bucket 0 > limit: %+v", deps.Dependents)
	}
	if !slices.ContainsFunc(deps.Tests, func(st SelectedTest) bool { return st.Project == "pkgs/z" }) {
		t.Fatalf("Dependents.Tests starved small project bucket when bucket 0 > limit: %+v", deps.Tests)
	}

	aff, err := tools.Affected(ctx, AffectedInput{
		Base:         "HEAD",
		Limit:        12,
		BudgetTokens: 180,
		Compact:      true,
		TextOnly:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(aff.Tests, func(st SelectedTest) bool { return st.Project == "pkgs/z" }) {
		t.Fatalf("Affected starved small project bucket when bucket 0 > limit: %+v", aff.Tests)
	}

	impUnbudgeted, err := tools.ImpactPreview(ctx, ImpactPreviewInput{
		Rev:     "HEAD",
		Files:   []string{"pkgs/a/src/hot.ts", "pkgs/z/src/rare.ts"},
		Limit:   12,
		Compact: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(impUnbudgeted.Tests, func(st SelectedTest) bool { return st.Project == "pkgs/z" }) {
		t.Fatalf("ImpactPreview(limit=12) starved small project bucket when bucket 0 > limit: %+v", impUnbudgeted.Tests)
	}
	impZero := impUnbudgeted
	impZero.Tests = []SelectedTest{}
	midBudget := (estimateResultTokens(impZero, false) + estimateResultTokens(impUnbudgeted, false)) / 2

	imp, err := tools.ImpactPreview(ctx, ImpactPreviewInput{
		Rev:          "HEAD",
		Files:        []string{"pkgs/a/src/hot.ts", "pkgs/z/src/rare.ts"},
		Limit:        12,
		BudgetTokens: midBudget,
		Compact:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(imp.Tests) == 0 || len(imp.Tests) >= 12 {
		t.Fatalf("expected budget_tokens=%d to trim ImpactPreview.Tests below limit=12 while keeping >0 items, got %d", midBudget, len(imp.Tests))
	}
	if !slices.ContainsFunc(imp.Tests, func(st SelectedTest) bool { return st.Project == "pkgs/z" }) {
		t.Fatalf("ImpactPreview(limit=12, budget_tokens=%d) starved small project bucket: %+v", midBudget, imp.Tests)
	}
}

func TestAffectedBudgetTrimsCachedPassed(t *testing.T) {
	cached := make([]bgraph.CachedTest, 50)
	for i := range cached {
		cached[i] = bgraph.CachedTest{
			Unit:        fmt.Sprintf("go:pkg/unit_%02d", i),
			Fingerprint: "abcdef0123456789abcdef0123456789",
			Reason:      "verified passing verifying-trace cache hit (4 closure files)",
		}
	}
	out := AffectedOutput{
		Scope:             bgraph.TierNone,
		Risk:              bgraph.RiskLow,
		Changed:           []string{"lib/a.go"},
		ChangedTotal:      1,
		Tests:             []SelectedTest{},
		TestsTotal:        0,
		Widening:          []bgraph.Widening{},
		Warnings:          []bgraph.Widening{},
		AlwaysRun:         []string{},
		Narrowed:          []bgraph.NarrowedTest{},
		CachedPassed:      slices.Clone(cached),
		CachedPassedTotal: len(cached),
		Notes:             []string{},
		Limit:             DefaultLimit,
	}
	fitAffectedBudget(&out, out.Changed, nil, nil, cached, false, 200, false)
	if !out.Truncated {
		t.Fatalf("expected Truncated=true when CachedPassed trimmed to budget")
	}
	if out.CachedPassedTotal != 50 {
		t.Fatalf("expected CachedPassedTotal=50 preserved, got %d", out.CachedPassedTotal)
	}
	if len(out.CachedPassed) >= 50 {
		t.Fatalf("expected CachedPassed trimmed below 50, got %d", len(out.CachedPassed))
	}
}
