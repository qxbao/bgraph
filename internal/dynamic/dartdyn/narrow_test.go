package dartdyn

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

const mathDart = `int add(int a, int b) {
  return a + b;
}

int mul(int a, int b) {
  return a * b;
}
`

const unusedDart = `int other() {
  return 7;
}
`

func baseFilesMap() map[string]string {
	return map[string]string{
		"pubspec.yaml":        "name: app\n",
		"lib/math.dart":       mathDart,
		"lib/unused.dart":     unusedDart,
		"test/add_test.dart":  "import 'package:app/math.dart';\nvoid main() {}\n",
		"test/mul_test.dart":  "import 'package:app/math.dart';\nvoid main() {}\n",
		"test/wide_test.dart": "void main() {}\n",
		"README.md":           "# App\n",
	}
}

func makeTree(overrides map[string]string) tree.Tree {
	m := baseFilesMap()
	for k, v := range overrides {
		m[k] = v
	}
	return tree.NewMapTree(m)
}

func makeRecords(bt tree.Tree, env string) []dynamic.Record {
	now := time.Unix(1000, 0).UTC()
	return []dynamic.Record{
		{
			Eco: Eco, Unit: "test/add_test.dart", Collector: CollectorID, Env: env, Complete: true, Pass: true, Recorded: now,
			Deps:    map[string]string{"test/add_test.dart": bt.Key("test/add_test.dart"), "lib/math.dart": bt.Key("lib/math.dart")},
			LineCov: map[string]string{"test/add_test.dart": "2|", "lib/math.dart": "1-2|5-6"},
		},
		{
			Eco: Eco, Unit: "test/mul_test.dart", Collector: CollectorID, Env: env, Complete: true, Pass: true, Recorded: now,
			Deps:    map[string]string{"test/mul_test.dart": bt.Key("test/mul_test.dart"), "lib/math.dart": bt.Key("lib/math.dart")},
			LineCov: map[string]string{"test/mul_test.dart": "2|", "lib/math.dart": "5-6|1-2"},
		},
		{
			Eco: Eco, Unit: "test/wide_test.dart", Collector: CollectorID, Env: env, Complete: true, Pass: true, Recorded: now,
			Deps:    map[string]string{"test/wide_test.dart": bt.Key("test/wide_test.dart")},
			LineCov: map[string]string{"test/wide_test.dart": "1|"},
		},
	}
}

var allUnits = []string{"test/add_test.dart", "test/mul_test.dart", "test/wide_test.dart"}

func makeSel(changed ...string) model.Selection {
	return model.Selection{
		Scope:   model.TierGraph,
		Changed: changed,
		Tests: []model.SelectedTest{
			{Unit: "test/add_test.dart", Project: ".", Runner: RunnerDart, Files: []string{"test/add_test.dart"}},
			{Unit: "test/mul_test.dart", Project: ".", Runner: RunnerDart, Files: []string{"test/mul_test.dart"}},
			{Unit: "test/wide_test.dart", Project: ".", Runner: RunnerDart, Files: []string{"test/wide_test.dart"}, Widened: true},
		},
	}
}

func unitEcoMap() map[string]string {
	m := map[string]string{}
	for _, u := range allUnits {
		m[u] = Eco
	}
	return m
}

func modChange(p string, role model.Role) dynamic.Change {
	return dynamic.Change{Path: p, Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: role, HeadRole: role}
}

func expectSelection(t *testing.T, s model.Selection, wantKept, wantNarrowed []string) {
	t.Helper()
	var kept, narr []string
	for _, x := range s.Tests {
		kept = append(kept, x.Unit)
	}
	for _, x := range s.Narrowed {
		narr = append(narr, x.Unit)
	}
	slices.Sort(kept)
	slices.Sort(narr)
	slices.Sort(wantKept)
	slices.Sort(wantNarrowed)
	if !slices.Equal(kept, wantKept) || !slices.Equal(narr, wantNarrowed) {
		t.Fatalf("kept=%v (want %v) narrowed=%v (want %v)", kept, wantKept, narr, wantNarrowed)
	}
}

func TestGuardFaultInjection(t *testing.T) {
	base := makeTree(nil)
	head := makeTree(map[string]string{"lib/math.dart": strings.Replace(mathDart, "a * b", "a * b + 1", 1)})

	cases := []struct {
		name string
		sel  model.Selection
		ch   []dynamic.Change
		head tree.Tree
		want string
	}{
		{"full scope", model.Selection{Scope: model.TierFull, Changed: []string{"lib/math.dart"}}, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, head, "full"},
		{"global widening", model.Selection{Scope: model.TierModule, Changed: []string{"lib/math.dart"}, Widening: []model.Widening{{Reason: model.ReasonGlobalInput, Path: "Dockerfile"}}}, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, head, "global"},
		{"manifest widening", model.Selection{Scope: model.TierModule, Changed: []string{"lib/math.dart"}, Widening: []model.Widening{{Eco: Eco, Reason: model.ReasonManifestChanged, Path: "pubspec.yaml"}}}, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, head, "manifest"},
		{"lockfile widening", model.Selection{Scope: model.TierModule, Changed: []string{"lib/math.dart"}, Widening: []model.Widening{{Eco: Eco, Reason: model.ReasonLockChanged, Path: "pubspec.lock"}}}, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, head, "lockfile"},
		{"config_is_code widening", model.Selection{Scope: model.TierModule, Changed: []string{"lib/math.dart"}, Widening: []model.Widening{{Eco: Eco, Reason: model.ReasonConfigIsCode, Path: "dart_test.yaml"}}}, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, head, "configuration"},
		{"addition", makeSel("lib/new.dart"), []dynamic.Change{{Path: "lib/new.dart", Status: 'A', NewMode: "100644", HeadRole: model.RoleSource}}, head, "status A"},
		{"deletion", makeSel("lib/math.dart"), []dynamic.Change{{Path: "lib/math.dart", Status: 'D', OldMode: "100644", BaseRole: model.RoleSource}}, head, "status D"},
		{"mode change", makeSel("lib/math.dart"), []dynamic.Change{{Path: "lib/math.dart", Status: 'M', OldMode: "100644", NewMode: "100755", BaseRole: model.RoleSource, HeadRole: model.RoleSource}}, head, "mode changed"},
		{"symlink mode", makeSel("lib/math.dart"), []dynamic.Change{{Path: "lib/math.dart", Status: 'M', OldMode: "120000", NewMode: "120000", BaseRole: model.RoleSource, HeadRole: model.RoleSource}}, head, "regular file"},
		{"read through symlink", makeSel("lib/math.dart"), []dynamic.Change{{Path: "lib/math.dart", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleSource, HeadRole: model.RoleSource, Linked: true}}, head, "symbolic link"},
		{"claimed manifest", makeSel("pubspec.yaml"), []dynamic.Change{{Path: "pubspec.yaml", Status: 'M', OldMode: "100644", NewMode: "100644", Claimed: true}}, head, "claimed"},
		{"declared config", makeSel("lib/math.dart"), []dynamic.Change{{Path: "lib/math.dart", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleSource, HeadRole: model.RoleSource, Declared: true}}, head, "[[config]]"},
		{"user rule", makeSel("lib/math.dart"), []dynamic.Change{{Path: "lib/math.dart", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleSource, HeadRole: model.RoleSource, Rule: true}}, head, "[[rule]]"},
		{"asset/data file", makeSel("assets/logo.png"), []dynamic.Change{modChange("assets/logo.png", "")}, head, "not a Dart source"},
		{"generated .g.dart", makeSel("lib/user.g.dart"), []dynamic.Change{modChange("lib/user.g.dart", model.RoleSource)}, head, "generated"},
		{"hook/build.dart", makeSel("hook/build.dart"), []dynamic.Change{modChange("hook/build.dart", model.RoleSource)}, head, "hook"},
		{"flutter_test_config.dart", makeSel("test/flutter_test_config.dart"), []dynamic.Change{modChange("test/flutter_test_config.dart", model.RoleSource)}, head, "flutter_test_config"},
		{"part file", makeSel("lib/math.dart"), []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, makeTree(map[string]string{"lib/math.dart": "part of 'pkg.dart';\n" + mathDart}), "part"},
		{"declaration change", makeSel("lib/math.dart"), []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, makeTree(map[string]string{"lib/math.dart": "const k = 1;\n" + mathDart}), "outside function/method"},
		{"unparsable head", makeSel("lib/math.dart"), []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, makeTree(map[string]string{"lib/math.dart": "int add(int a, int b) {\n  return 'unterminated;\n}\n"}), "lexer"},
		{"unimported Dart file under test/", makeSel("test/fixtures/input.dart"), []dynamic.Change{modChange("test/fixtures/input.dart", model.RoleSource)}, head, "no file imports"},
		{"unimported Dart file under pkg test/", makeSel("pkgs/a/test/data/x.dart"), []dynamic.Change{modChange("pkgs/a/test/data/x.dart", model.RoleSource)}, head, "no file imports"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, why := Guard(tc.sel, tc.ch, base, tc.head)
			if why == "" || !strings.Contains(why, tc.want) {
				t.Fatalf("Guard() why = %q, want substring %q", why, tc.want)
			}
		})
	}
}

func TestNarrowFunctionBodyWidenedAndLineShift(t *testing.T) {
	base := makeTree(nil)
	recs := makeRecords(base, "env1")
	envFn := func(model.SelectedTest) (string, string) { return "env1", "" }

	t.Run("same-line edit inside mul() narrows add_test and wide_test", func(t *testing.T) {
		head := makeTree(map[string]string{"lib/math.dart": strings.Replace(mathDart, "a * b", "a * b + 0", 1)})
		sel := makeSel("lib/math.dart")
		ch, why := Guard(sel, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, base, head)
		if why != "" {
			t.Fatal(why)
		}
		out := Narrow(sel, Params{Env: envFn, Records: recs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, []string{"test/mul_test.dart"}, []string{"test/add_test.dart", "test/wide_test.dart"})
	})

	t.Run("line shift inside add() keeps mul_test below it, still drops wide_test", func(t *testing.T) {
		head := makeTree(map[string]string{"lib/math.dart": strings.Replace(mathDart, "  return a + b;\n", "  final s = a + b;\n  return s;\n", 1)})
		sel := makeSel("lib/math.dart")
		ch, why := Guard(sel, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, base, head)
		if why != "" {
			t.Fatal(why)
		}
		out := Narrow(sel, Params{Env: envFn, Records: recs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, []string{"test/add_test.dart", "test/mul_test.dart"}, []string{"test/wide_test.dart"})
	})

	t.Run("line shift inside mul() keeps mul_test only, drops add_test above it", func(t *testing.T) {
		head := makeTree(map[string]string{"lib/math.dart": strings.Replace(mathDart, "  return a * b;\n", "  final p = a * b;\n  return p;\n", 1)})
		sel := makeSel("lib/math.dart")
		ch, why := Guard(sel, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, base, head)
		if why != "" {
			t.Fatal(why)
		}
		out := Narrow(sel, Params{Env: envFn, Records: recs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, []string{"test/mul_test.dart"}, []string{"test/add_test.dart", "test/wide_test.dart"})
	})

	t.Run("shifting comment at top of lib/math.dart keeps both add_test and mul_test", func(t *testing.T) {
		head := makeTree(map[string]string{"lib/math.dart": "// header\n" + mathDart})
		sel := makeSel("lib/math.dart")
		ch, why := Guard(sel, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, base, head)
		if why != "" {
			t.Fatal(why)
		}
		out := Narrow(sel, Params{Env: envFn, Records: recs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, []string{"test/add_test.dart", "test/mul_test.dart"}, []string{"test/wide_test.dart"})
	})

	t.Run("widened unreferenced library edit drops all unaffected tests -> TierNone", func(t *testing.T) {
		head := makeTree(map[string]string{"lib/unused.dart": strings.Replace(unusedDart, "7", "8", 1)})
		sel := makeSel("lib/unused.dart")
		ch, why := Guard(sel, []dynamic.Change{modChange("lib/unused.dart", model.RoleSource)}, base, head)
		if why != "" {
			t.Fatal(why)
		}
		out := Narrow(sel, Params{Env: envFn, Records: recs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, nil, allUnits)
		if out.Scope != model.TierNone {
			t.Fatalf("scope = %s, want none", out.Scope)
		}
	})

	t.Run("modified test file keeps itself, drops unaffected widened tests", func(t *testing.T) {
		head := makeTree(map[string]string{"test/add_test.dart": "import 'package:app/math.dart';\nvoid main() { /* edit */ }\n"})
		sel := makeSel("test/add_test.dart")
		ch, why := Guard(sel, []dynamic.Change{modChange("test/add_test.dart", model.RoleTest)}, base, head)
		if why != "" {
			t.Fatal(why)
		}
		out := Narrow(sel, Params{Env: envFn, Records: recs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, []string{"test/add_test.dart"}, []string{"test/mul_test.dart", "test/wide_test.dart"})
	})

	t.Run("per-unit fault injection never narrows", func(t *testing.T) {
		head := makeTree(map[string]string{"lib/math.dart": strings.Replace(mathDart, "a * b", "a * b + 1", 1)})
		sel := makeSel("lib/math.dart")
		ch, _ := Guard(sel, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, base, head)

		// 1. Env mismatch.
		out := Narrow(sel, Params{Env: func(model.SelectedTest) (string, string) { return "other-env", "" }, Records: recs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, allUnits, nil)

		// 2. Collector mismatch.
		rs := slices.Clone(recs)
		rs[0].Collector = "dart-vm-cov-0"
		out = Narrow(sel, Params{Env: envFn, Records: rs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, []string{"test/add_test.dart", "test/mul_test.dart"}, []string{"test/wide_test.dart"})

		// 3. Failed record & incomplete record.
		rs = makeRecords(base, "env1")
		rs[0].Pass = false
		rs[2].Complete, rs[2].Incomplete = false, "uses dart:io"
		out = Narrow(sel, Params{Env: envFn, Records: rs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, allUnits, nil)

		// 4. Stale dependency OID.
		rs = makeRecords(base, "env1")
		rs[0].Deps["lib/math.dart"] = "stale-oid"
		out = Narrow(sel, Params{Env: envFn, Records: rs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, []string{"test/add_test.dart", "test/mul_test.dart"}, []string{"test/wide_test.dart"})

		// 5. Missing LineCov entry (e.g. static helper omitted by LCOV).
		rs = makeRecords(base, "env1")
		delete(rs[0].LineCov, "lib/math.dart")
		out = Narrow(sel, Params{Env: envFn, Records: rs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, []string{"test/add_test.dart", "test/mul_test.dart"}, []string{"test/wide_test.dart"})

		// 6. No instrumented line in changed span.
		rs = makeRecords(base, "env1")
		rs[0].LineCov["lib/math.dart"] = "1-2|"
		out = Narrow(sel, Params{Env: envFn, Records: rs, Base: base, UnitEco: unitEcoMap(), Changed: ch})
		expectSelection(t, out, []string{"test/add_test.dart", "test/mul_test.dart"}, []string{"test/wide_test.dart"})

		// 7. AlwaysRun, Whole unit, Flutter integration_test never narrowed.
		s2 := sel
		s2.AlwaysRun = []string{"test/add_test.dart"}
		s2.Tests = append(slices.Clone(s2.Tests),
			model.SelectedTest{Unit: dart.WholeUnitID("."), Project: ".", Runner: RunnerDart, Whole: true},
			model.SelectedTest{Unit: "integration_test/app_test.dart", Project: ".", Runner: RunnerFlutter},
		)
		ue := unitEcoMap()
		ue[dart.WholeUnitID(".")] = Eco
		ue["integration_test/app_test.dart"] = Eco
		out = Narrow(s2, Params{Env: envFn, Records: recs, Base: base, UnitEco: ue, Changed: ch})
		expectSelection(t, out, []string{dart.WholeUnitID("."), "integration_test/app_test.dart", "test/add_test.dart", "test/mul_test.dart"}, []string{"test/wide_test.dart"})
	})
}

func TestCompileCheck(t *testing.T) {
	root := t.TempDir()
	libPath := filepath.Join(root, "lib", "math.dart")
	if err := os.MkdirAll(filepath.Dir(libPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "int add(int a, int b) {\n  return a + b;\n}\n"
	if err := os.WriteFile(libPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	ht := tree.NewMapTree(map[string]string{"pubspec.yaml": "name: app\n", "lib/math.dart": content})
	ch := []Changed{{Path: "lib/math.dart", Kind: KindLines}}

	// Empty dartExe refuses fail-closed.
	if why := CompileCheck(context.Background(), "", nil, root, ht, ch); !strings.Contains(why, "not available") {
		t.Fatalf("empty dartExe why = %q", why)
	}
	// Disk mismatch against headTree refuses fail-closed without running dart.
	staleHead := tree.NewMapTree(map[string]string{"pubspec.yaml": "name: app\n", "lib/math.dart": "int add(int a, int b) {\n  return a;\n}\n"})
	if why := CompileCheck(context.Background(), "unused-dart", nil, root, staleHead, ch); !strings.Contains(why, "differs from head tree") {
		t.Fatalf("disk mismatch why = %q", why)
	}
	// firstAnalyzeError parsing.
	if got := firstAnalyzeError("ERROR|COMPILE_TIME_ERROR|UNDEFINED_IDENTIFIER|"+libPath+"|2|10|3|Undefined name 'foo'.\n", "", root); !strings.Contains(got, "lib/math.dart:2: does not compile") {
		t.Fatalf("firstAnalyzeError = %q", got)
	}
	if got := firstAnalyzeError("WARNING|STATIC_WARNING|DEAD_CODE|"+libPath+"|2|1|1|Dead code.\n", "", root); got != "" {
		t.Fatalf("warning must not fail compile check: %q", got)
	}
}

func TestArgvDoubleDashAndConflictingFlags(t *testing.T) {
	uDart := Unit{ID: "packages/core/test/a_test.dart", Project: "packages/core", Runner: RunnerDart}
	_, argv, _, err := Argv(uDart, RunOptions{Dart: "dart", Args: []string{"--enable-asserts", "--", "--foo", "bar"}}, "/tmp/cov")
	if err != nil {
		t.Fatal(err)
	}
	wantDart := []string{"test", "--coverage=/tmp/cov", "--reporter", "json", "--enable-asserts", "test/a_test.dart", "--", "--foo", "bar"}
	if !slices.Equal(argv, wantDart) {
		t.Fatalf("dart argv = %v, want %v", argv, wantDart)
	}

	uFl := Unit{ID: "test/w_test.dart", Project: ".", Runner: RunnerFlutter}
	_, argv, _, err = Argv(uFl, RunOptions{Flutter: "flutter", Args: []string{"--dart-define=X=1", "--", "--extra"}}, "/tmp/lcov.info")
	if err != nil {
		t.Fatal(err)
	}
	wantFl := []string{"test", "--coverage", "--coverage-path=/tmp/lcov.info", "--coverage-package=.*", "--reporter", "json", "--dart-define=X=1", "test/w_test.dart", "--", "--extra"}
	if !slices.Equal(argv, wantFl) {
		t.Fatalf("flutter argv = %v, want %v", argv, wantFl)
	}

	for _, bad := range [][]string{
		{"--coverage"},
		{"--coverage=other"},
		{"--coverage-path=x"},
		{"--coverage-package=foo"},
		{"--merge-coverage"},
		{"--branch-coverage"},
		{"-r", "expanded"},
		{"--reporter=compact"},
	} {
		if _, _, _, err := Argv(uDart, RunOptions{Dart: "dart", Args: bad}, "/tmp/cov"); err == nil || !strings.Contains(err.Error(), "conflicts") {
			t.Errorf("Argv(%v) err = %v, want conflict error", bad, err)
		}
	}
}

func TestPlainEdgeAndTaintedUnits(t *testing.T) {
	plain := []model.Edge{
		{From: "test/a_test.dart", To: "lib/math.dart", Kind: model.EdgeImport},
		{From: "lib/barrel.dart", To: "lib/math.dart", Kind: model.EdgeReExport},
		{From: "<dart-exports:lib/barrel.dart>", To: "lib/math.dart", Kind: model.EdgeReExport},
		{From: "<dart-exports:lib/barrel.dart>", To: "lib/barrel.dart", Kind: model.EdgeImplicit, Spec: "Dart export directives"},
		{From: "lib/pkg.dart", To: "lib/part.dart", Kind: model.EdgeInclude},
	}
	for _, e := range plain {
		if !PlainEdge(e) {
			t.Errorf("PlainEdge(%+v) = false, want true", e)
		}
	}
	nonPlain := []model.Edge{
		{From: "test/a_test.dart", To: "lib/math.dart", Kind: model.EdgeFixtureData, Spec: "lib/math.dart"},
		{From: "test/a_test.dart", To: "lib/**", Kind: model.EdgePattern, Spec: "lib/"},
		{From: "test/a_test.dart", To: "test/flutter_test_config.dart", Kind: model.EdgeImplicit, Spec: "flutter_test_config.dart"},
		{From: "test/a_test.dart", To: "hook/build.dart", Kind: model.EdgeImplicit, Spec: "native assets build hook"},
		{From: "test/a_test.dart", To: "<flutter-assets:.>", Kind: model.EdgeImplicit, Spec: "flutter assets of app"},
		{From: "other/a.go", To: "lib/math.dart", Kind: model.EdgeImport},
	}
	for _, e := range nonPlain {
		if PlainEdge(e) {
			t.Errorf("PlainEdge(%+v) = true, want false", e)
		}
	}

	base := makeTree(nil)
	head := makeTree(map[string]string{"lib/math.dart": strings.Replace(mathDart, "a * b", "a * b + 1", 1)})
	sel := makeSel("lib/math.dart")
	ch, why := Guard(sel, []dynamic.Change{modChange("lib/math.dart", model.RoleSource)}, base, head)
	if why != "" {
		t.Fatal(why)
	}
	out := Narrow(sel, Params{
		Env:     func(model.SelectedTest) (string, string) { return "env1", "" },
		Records: makeRecords(base, "env1"),
		Base:    base,
		UnitEco: unitEcoMap(),
		Changed: ch,
		Tainted: map[string]bool{"test/add_test.dart": true},
	})
	expectSelection(t, out, []string{"test/add_test.dart", "test/mul_test.dart"}, []string{"test/wide_test.dart"})
}

// A helper under test/ that some file imports is judged like any library file.
func TestGuardImportedTestHelper(t *testing.T) {
	helper := "int helper() {\n  return 42;\n}\n"
	base := makeTree(map[string]string{"test/helpers.dart": helper})
	head := makeTree(map[string]string{"test/helpers.dart": strings.Replace(helper, "42", "43", 1)})
	c := modChange("test/helpers.dart", model.RoleSource)
	c.Referenced = true
	ch, why := Guard(makeSel("test/helpers.dart"), []dynamic.Change{c}, base, head)
	if why != "" || len(ch) != 1 || ch[0].Kind != KindLines {
		t.Fatalf("Guard() = %+v, %q; want one KindLines change", ch, why)
	}
}
