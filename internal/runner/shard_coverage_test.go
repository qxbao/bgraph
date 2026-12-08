package runner

import (
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
)

func TestParseShardSpec(t *testing.T) {
	for _, okSpec := range []struct {
		in       string
		idx, tot int
	}{
		{"1/1", 1, 1},
		{"1/4", 1, 4},
		{"4/4", 4, 4},
		{" 3 / 12 ", 3, 12},
	} {
		idx, tot, err := ParseShardSpec(okSpec.in)
		if err != nil || idx != okSpec.idx || tot != okSpec.tot {
			t.Errorf("ParseShardSpec(%q) = (%d, %d, %v), want (%d, %d, nil)", okSpec.in, idx, tot, err, okSpec.idx, okSpec.tot)
		}
	}
	for _, bad := range []string{"", "1", "0/4", "5/4", "1/0", "-1/3", "1/-3", "a/b", "1/2/3"} {
		if _, _, err := ParseShardSpec(bad); err == nil {
			t.Errorf("ParseShardSpec(%q) succeeded, want error", bad)
		}
	}
}

func TestPartitionTestsDisjointUnionAndLPTBalance(t *testing.T) {
	var units []model.SelectedTest
	for i := 0; i < 19; i++ {
		proj := fmt.Sprintf("packages/p%02d", i%5)
		units = append(units, model.SelectedTest{
			Unit:    fmt.Sprintf("%s/src/t%02d.test.ts", proj, i),
			Project: proj,
			Runner:  "vitest",
			Files:   []string{fmt.Sprintf("%s/src/t%02d.test.ts", proj, i)},
		})
	}
	// Include two Whole units in the same project+runner to ensure they stay co-located.
	units = append(units,
		model.SelectedTest{Unit: "legacy/a.test.js", Project: "legacy", Runner: "mocha", Whole: true},
		model.SelectedTest{Unit: "legacy/b.test.js", Project: "legacy", Runner: "mocha", Whole: true},
	)

	wantAll := make([]string, len(units))
	for i, u := range units {
		wantAll[i] = u.Unit
	}
	slices.Sort(wantAll)

	for k := 1; k <= 25; k++ {
		parts, loads := PartitionTests(units, k, nil)
		if len(parts) != k || len(loads) != k {
			t.Fatalf("k=%d: got %d parts / %d loads", k, len(parts), len(loads))
		}
		var gotAll []string
		seen := map[string]int{}
		wholeShard := -1
		for sIdx, part := range parts {
			for _, u := range part {
				seen[u.Unit]++
				if seen[u.Unit] > 1 {
					t.Fatalf("k=%d: duplicate unit %s across shards", k, u.Unit)
				}
				gotAll = append(gotAll, u.Unit)
				if u.Whole && u.Project == "legacy" {
					if wholeShard != -1 && wholeShard != sIdx {
						t.Fatalf("k=%d: Whole units of same project+runner split across shards %d and %d", k, wholeShard, sIdx)
					}
					wholeShard = sIdx
				}
			}
		}
		slices.Sort(gotAll)
		if !reflect.DeepEqual(gotAll, wantAll) {
			t.Fatalf("k=%d: union mismatch:\ngot:  %v\nwant: %v", k, gotAll, wantAll)
		}
	}

	// Timing-aware LPT balance: one 30s integration suite + four 7.5s suites across 2 shards -> [30s] vs [30s].
	timed := []model.SelectedTest{
		{Unit: "go:e2e", Project: ".", Runner: "go", Package: "example.com/m/e2e"},
		{Unit: "go:a", Project: ".", Runner: "go", Package: "example.com/m/a"},
		{Unit: "go:b", Project: ".", Runner: "go", Package: "example.com/m/b"},
		{Unit: "go:c", Project: ".", Runner: "go", Package: "example.com/m/c"},
		{Unit: "go:d", Project: ".", Runner: "go", Package: "example.com/m/d"},
	}
	durs := map[string]float64{
		"go:e2e": 30.0,
		"go:a":   7.5,
		"go:b":   7.5,
		"go:c":   7.5,
		"go:d":   7.5,
	}
	parts, loads := PartitionTests(timed, 2, durs)
	if math.Abs(loads[0]-30.0) > 0.01 || math.Abs(loads[1]-30.0) > 0.01 {
		t.Fatalf("expected LPT loads [30, 30], got %v (parts=%+v)", loads, parts)
	}
}

func TestBuildMatrixEmptyShardCollapsingAndExcessShardPlan(t *testing.T) {
	// 1. TierNone -> 0 shards.
	mNone, err := BuildMatrix(model.Selection{Scope: model.TierNone}, MatrixOptions{MaxShards: 8})
	if err != nil || mNone.ShardCount != 0 || mNone.Full || len(mNone.Include) != 0 {
		t.Fatalf("TierNone matrix: %+v, %v", mNone, err)
	}

	// 2. TierFull -> 0 shards, Full=true.
	mFull, err := BuildMatrix(model.Selection{
		Scope:    model.TierFull,
		Widening: []model.Widening{{Reason: model.ReasonGlobalInput, Tier: model.TierFull, Path: "Makefile"}},
	}, MatrixOptions{MaxShards: 8})
	if err != nil || mFull.ShardCount != 0 || !mFull.Full || len(mFull.Include) != 0 || len(mFull.Widening) != 1 {
		t.Fatalf("TierFull matrix: %+v, %v", mFull, err)
	}

	// 3. 2 selected units with MaxShards=8 collapses to 2 active shards ("1/2", "2/2").
	twoSel := model.Selection{
		Scope: model.TierGraph,
		Tests: []model.SelectedTest{
			{Unit: "a.test.ts", Project: "p1", Runner: "vitest", Files: []string{"p1/a.test.ts"}},
			{Unit: "b.test.ts", Project: "p2", Runner: "vitest", Files: []string{"p2/b.test.ts"}},
		},
	}
	mTwo, err := BuildMatrix(twoSel, MatrixOptions{MaxShards: 8, MinUnitsPerShard: 1})
	if err != nil || mTwo.ShardCount != 2 || len(mTwo.Include) != 2 || mTwo.Include[0].Shard != "1/2" || mTwo.Include[1].Shard != "2/2" {
		t.Fatalf("2-unit matrix collapse: %+v, %v", mTwo, err)
	}

	// 4. MinUnitsPerShard=3 collapses 5 units to ceil(5/3) = 2 shards.
	fiveSel := model.Selection{Scope: model.TierGraph}
	for i := 0; i < 5; i++ {
		f := fmt.Sprintf("src/t%d.test.ts", i)
		fiveSel.Tests = append(fiveSel.Tests, model.SelectedTest{Unit: f, Project: ".", Runner: "vitest", Files: []string{f}})
	}
	mFive, err := BuildMatrix(fiveSel, MatrixOptions{MaxShards: 8, MinUnitsPerShard: 3})
	if err != nil || mFive.ShardCount != 2 || mFive.Include[0].Units+mFive.Include[1].Units != 5 {
		t.Fatalf("5-unit minUnits=3 matrix: %+v, %v", mFive, err)
	}

	// 5. Direct `--shard 4/4` on 2 selected units produces an empty command plan (NOT TierFull!).
	pExcess, err := Commands(twoSel, Options{ShardIndex: 4, ShardTotal: 4})
	if err != nil {
		t.Fatal(err)
	}
	if pExcess.Scope != model.TierGraph || len(pExcess.Commands) != 0 || pExcess.Shard == nil || pExcess.Shard.Units != 0 {
		t.Fatalf("excess shard 4/4 unexpectedly widened or emitted commands: %+v", pExcess)
	}
}

func TestStripCoverageNarrowedOnlyNeverOnFull(t *testing.T) {
	narrowSel := model.Selection{
		Scope:      model.TierGraph,
		IndexStats: map[string]int{"units": 10},
		Tests: []model.SelectedTest{
			{
				Unit:       "tests/test_api.py",
				Project:    "py",
				Runner:     "pytest",
				Files:      []string{"py/tests/test_api.py"},
				RunnerArgs: []string{"-q", "--cov=app", "--cov-fail-under=85", "--cov-fail-under", "90"},
			},
			{
				Unit:       "web/src/a.test.ts",
				Project:    "web",
				Runner:     "vitest",
				Files:      []string{"web/src/a.test.ts"},
				RunnerArgs: []string{"--coverage", "--coverage.thresholds.lines=85", "--bail=1"},
			},
			{
				Unit:       "app/src/b.test.js",
				Project:    "app",
				Runner:     "jest",
				Files:      []string{"app/src/b.test.js"},
				RunnerArgs: []string{"--coverage=true", "--coverageThreshold", `{"global":{"lines":90}}`},
			},
			{
				Unit:       "go:pkg/auth",
				Project:    "go",
				Runner:     "go",
				Dir:        "go/pkg/auth",
				RunnerArgs: []string{"-tags=integration", "-cover", "-coverprofile=cov.out", "-args", "-custom"},
			},
		},
	}

	plan, err := Commands(narrowSel, Options{StripCoverage: true})
	if err != nil || plan.Scope != model.TierGraph || len(plan.Commands) != 4 {
		t.Fatalf("narrowed strip-coverage plan: %+v, %v", plan, err)
	}
	byRunner := map[string]Command{}
	for _, c := range plan.Commands {
		byRunner[c.Runner] = c
	}
	if got := strings.Join(byRunner["pytest"].Argv, " "); !strings.Contains(got, "--no-cov") || strings.Contains(got, "--cov-fail-under") {
		t.Errorf("pytest argv not stripped: %v", byRunner["pytest"].Argv)
	}
	if got := strings.Join(byRunner["vitest"].Argv, " "); !strings.Contains(got, "--coverage=false") || strings.Contains(got, "thresholds") {
		t.Errorf("vitest argv not stripped: %v", byRunner["vitest"].Argv)
	}
	if got := strings.Join(byRunner["jest"].Argv, " "); !strings.Contains(got, "--coverage=false") || strings.Contains(got, "coverageThreshold") {
		t.Errorf("jest argv not stripped: %v", byRunner["jest"].Argv)
	}
	if got := strings.Join(byRunner["go"].Argv, " "); strings.Contains(got, "-cover") || !strings.Contains(got, "-tags=integration") || !strings.Contains(got, "-custom") {
		t.Errorf("go argv unexpected: %v", byRunner["go"].Argv)
	}

	// ConfigStripCoverage honored by default and overridden by NoStripCoverage (--strip-coverage=false).
	cfgSel := narrowSel
	cfgSel.ConfigStripCoverage = true
	pCfg, err := Commands(cfgSel, Options{NoStripCoverage: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range pCfg.Commands {
		if c.Runner == "pytest" && slices.Contains(c.Argv, "--no-cov") {
			t.Errorf("NoStripCoverage failed to override ConfigStripCoverage: %v", c.Argv)
		}
	}

	// Strictly inactive on TierFull AND when FullThreshold widens TierGraph -> TierFull.
	fullSel := model.Selection{Scope: model.TierFull}
	pFull, err := Commands(fullSel, Options{StripCoverage: true})
	if err != nil || pFull.Scope != model.TierFull || len(pFull.Commands) != 0 {
		t.Fatalf("TierFull plan: %+v, %v", pFull, err)
	}
	for _, n := range pFull.Notes {
		if strings.Contains(n, "strip-coverage") {
			t.Errorf("strip-coverage must be inactive on TierFull, got notes %v", pFull.Notes)
		}
	}
	pThresh, err := Commands(narrowSel, Options{StripCoverage: true, FullThreshold: 0.2})
	if err != nil || pThresh.Scope != model.TierFull || len(pThresh.Commands) != 0 {
		t.Fatalf("FullThreshold -> TierFull plan: %+v, %v", pThresh, err)
	}
	for _, n := range pThresh.Notes {
		if strings.Contains(n, "strip-coverage") {
			t.Errorf("strip-coverage must be inactive when FullThreshold widens to TierFull, got notes %v", pThresh.Notes)
		}
	}

	// Unsupported runner fallback to TierFull must also purge any preliminary strip-coverage notes.
	mixedUnsupported := model.Selection{
		Scope: model.TierGraph,
		Tests: []model.SelectedTest{
			narrowSel.Tests[0],
			{Unit: "x.custom", Project: ".", Runner: "unknown-runner", Files: []string{"x.custom"}},
		},
	}
	pUnsup, err := Commands(mixedUnsupported, Options{StripCoverage: true})
	if err != nil || pUnsup.Scope != model.TierFull || len(pUnsup.Commands) != 0 {
		t.Fatalf("unsupported runner fallback plan: %+v, %v", pUnsup, err)
	}
	for _, n := range pUnsup.Notes {
		if strings.Contains(n, "strip-coverage") {
			t.Errorf("strip-coverage note leaked onto unsupported-runner TierFull fallback: %v", pUnsup.Notes)
		}
	}

	// "--" end-of-options separator: --no-cov / --coverage=false must be inserted BEFORE "--".
	ddSel := model.Selection{
		Scope: model.TierGraph,
		Tests: []model.SelectedTest{
			{Unit: "t.py", Project: ".", Runner: "pytest", Files: []string{"t.py"}, RunnerArgs: []string{"-q", "--", "--custom"}},
			{Unit: "a.test.ts", Project: ".", Runner: "vitest", Files: []string{"a.test.ts"}, RunnerArgs: []string{"--coverage", "--", "--extra"}},
		},
	}
	pDD, err := Commands(ddSel, Options{StripCoverage: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range pDD.Commands {
		ddIdx := slices.Index(c.Argv, "--")
		flagName := "--no-cov"
		if c.Runner == "vitest" {
			flagName = "--coverage=false"
		}
		flagIdx := slices.Index(c.Argv, flagName)
		if ddIdx < 0 || flagIdx < 0 || flagIdx > ddIdx {
			t.Errorf("%s: expected %s before --, got %v", c.Runner, flagName, c.Argv)
		}
	}
}

func TestPermutationInvarianceMatrixAgreementAndShardedListFiles(t *testing.T) {
	sel := model.Selection{
		Scope: model.TierGraph,
		Tests: []model.SelectedTest{
			{Unit: "legacy/w1.test.js", Project: "legacy", Runner: "mocha", Whole: true},
			{Unit: "legacy/f1.test.js", Project: "legacy", Runner: "mocha", Files: []string{"legacy/f1.test.js"}},
			{Unit: "web/a.spec.ts", Project: "web", Runner: "playwright", Files: []string{"web/a.spec.ts"}},
			{Unit: "web/b.spec.ts", Project: "web", Runner: "playwright", Files: []string{"web/b.spec.ts"}},
		},
	}
	durs := map[string]float64{"web/a.spec.ts": 8.1, "web/b.spec.ts": 3.3}

	// Reversed slice order must produce identical shards and loads.
	rev := slices.Clone(sel.Tests)
	slices.Reverse(rev)
	p1, l1 := PartitionTests(sel.Tests, 3, durs)
	p2, l2 := PartitionTests(rev, 3, durs)
	if !reflect.DeepEqual(p1, p2) || !reflect.DeepEqual(l1, l2) {
		t.Fatalf("PartitionTests not permutation-invariant:\np1=%+v l1=%v\np2=%+v l2=%v", p1, l1, p2, l2)
	}

	// BuildMatrix with MaxShards=4 collapses co-located Whole+non-Whole (1 bundle) + 2 playwright files = 3 active shards,
	// and every emitted MatrixShard matches Commands --shard I/K exactly.
	mat, err := BuildMatrix(sel, MatrixOptions{MaxShards: 4, MinUnitsPerShard: 1, UnitDurations: durs})
	if err != nil || mat.ShardCount != 3 || len(mat.Include) != 3 {
		t.Fatalf("unexpected collapsed matrix: %+v, %v", mat, err)
	}
	for _, ms := range mat.Include {
		plan, err := Commands(sel, Options{ShardIndex: ms.Index, ShardTotal: ms.Total, UnitDurations: durs})
		if err != nil {
			t.Fatal(err)
		}
		if plan.Shard == nil || plan.Shard.Units != ms.Units || math.Abs(plan.Shard.EstSeconds-ms.EstSeconds) > 1e-6 {
			t.Fatalf("matrix shard %+v disagrees with Commands shard %+v", ms, plan.Shard)
		}
	}

	// Concurrent local shards sharing ListDir must receive distinct list filenames.
	listDir := t.TempDir()
	pwSel := model.Selection{
		Scope: model.TierGraph,
		Tests: []model.SelectedTest{
			{Unit: "e2e/one.spec.ts", Project: ".", Runner: "playwright", Files: []string{"e2e/one.spec.ts"}},
			{Unit: "e2e/two.spec.ts", Project: ".", Runner: "playwright", Files: []string{"e2e/two.spec.ts"}},
		},
	}
	s1, err1 := Commands(pwSel, Options{ListDir: listDir, MaxArgChars: 5, ShardIndex: 1, ShardTotal: 2})
	s2, err2 := Commands(pwSel, Options{ListDir: listDir, MaxArgChars: 5, ShardIndex: 2, ShardTotal: 2})
	if err1 != nil || err2 != nil || len(s1.Commands) != 1 || len(s2.Commands) != 1 {
		t.Fatalf("sharded playwright ListDir failed: %v / %v", err1, err2)
	}
	if s1.Commands[0].ListFile == "" || s2.Commands[0].ListFile == "" || s1.Commands[0].ListFile == s2.Commands[0].ListFile {
		t.Fatalf("expected distinct sharded ListFiles, got %q and %q", s1.Commands[0].ListFile, s2.Commands[0].ListFile)
	}
	if filepath.Base(s1.Commands[0].ListFile) != "playwright-_-shard-1-of-2.txt" {
		t.Errorf("unexpected sharded ListFile basename: %s", filepath.Base(s1.Commands[0].ListFile))
	}
}

func TestShardedAndMatrixUnrepresentableRunnersFailClosedAcrossAllShards(t *testing.T) {
	// 1. Mixed [vitest, unknown-runner]: BuildMatrix AND every shard 1/2..2/2 must return TierFull (0 silent drops).
	mixedUnknown := model.Selection{
		Scope: model.TierGraph,
		Tests: []model.SelectedTest{
			{Unit: "web/a.test.ts", Project: "web", Runner: "vitest", Files: []string{"web/a.test.ts"}},
			{Unit: "custom/t.custom", Project: "custom", Runner: "unknown-runner", Files: []string{"custom/t.custom"}},
		},
	}
	matUnk, err := BuildMatrix(mixedUnknown, MatrixOptions{MaxShards: 4})
	if err != nil || matUnk.Scope != model.TierFull || !matUnk.Full || matUnk.ShardCount != 0 || len(matUnk.Include) != 0 {
		t.Fatalf("expected TierFull matrix for mixed unknown runner, got %+v (err=%v)", matUnk, err)
	}
	for shardIdx := 1; shardIdx <= 2; shardIdx++ {
		p, err := Commands(mixedUnknown, Options{ShardIndex: shardIdx, ShardTotal: 2, StripCoverage: true})
		if err != nil || p.Scope != model.TierFull || len(p.Commands) != 0 {
			t.Fatalf("shard %d/2 failed to widen to TierFull on mixed unknown runner: %+v (err=%v)", shardIdx, p, err)
		}
	}

	// 2. Mixed [vitest, unrepresentable phpunit (Whole: true)]: BuildMatrix AND every shard 1/2..2/2 must return TierFull.
	mixedPHP := model.Selection{
		Scope: model.TierGraph,
		Tests: []model.SelectedTest{
			{Unit: "web/a.test.ts", Project: "web", Runner: "vitest", Files: []string{"web/a.test.ts"}},
			{Unit: "phpunit:api", Project: "api", Runner: "phpunit", Whole: true},
		},
	}
	matPHP, err := BuildMatrix(mixedPHP, MatrixOptions{MaxShards: 4})
	if err != nil || matPHP.Scope != model.TierFull || !matPHP.Full || matPHP.ShardCount != 0 || len(matPHP.Include) != 0 {
		t.Fatalf("expected TierFull matrix for unrepresentable PHP unit, got %+v (err=%v)", matPHP, err)
	}
	for shardIdx := 1; shardIdx <= 2; shardIdx++ {
		p, err := Commands(mixedPHP, Options{ShardIndex: shardIdx, ShardTotal: 2})
		if err != nil || p.Scope != model.TierFull || len(p.Commands) != 0 {
			t.Fatalf("shard %d/2 failed to widen to TierFull on unrepresentable PHP unit: %+v (err=%v)", shardIdx, p, err)
		}
	}
}
