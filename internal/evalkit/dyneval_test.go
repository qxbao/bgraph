package evalkit

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/dynamic/dartdyn"
	"github.com/qxbao/bgraph/internal/dynamic/rustdyn"
	"github.com/qxbao/bgraph/internal/model"
)

func TestParseShardAndInShard(t *testing.T) {
	for _, bad := range []string{"0/2", "3/2", "a/b", "1", "1/0"} {
		if _, _, err := ParseShard(bad); err == nil {
			t.Errorf("ParseShard(%q) accepted", bad)
		}
	}
	if k, n, err := ParseShard(""); err != nil || k != 0 || n != 0 {
		t.Fatalf("empty shard: %d/%d %v", k, n, err)
	}
	k, n, err := ParseShard("2/3")
	if err != nil {
		t.Fatal(err)
	}
	c := DynEvalConfig{Shard: k, Shards: n}
	var got []int
	for i := 0; i < 7; i++ {
		if c.inShard(i) {
			got = append(got, i)
		}
	}
	if !reflect.DeepEqual(got, []int{1, 4}) {
		t.Fatalf("shard 2/3 of 7 = %v", got)
	}
}

// killedMutants keeps the latest record per mutant of the repo at R, killed only, in oracle order, then shards.
func TestKilledMutantsShardAndLatest(t *testing.T) {
	dir := t.TempDir()
	recs := []T2Record{
		{Repo: "a/b", R: "r1", Mutant: T2Mutant{ID: "m1"}, Status: "error"},
		{Repo: "a/b", R: "r1", Mutant: T2Mutant{ID: "m2"}, Status: "killed"},
		{Repo: "a/b", R: "r1", Mutant: T2Mutant{ID: "m3"}, Status: "survived"},
		{Repo: "a/b", R: "r1", Mutant: T2Mutant{ID: "m1"}, Status: "killed"}, // retried: now killed
		{Repo: "a/b", R: "r0", Mutant: T2Mutant{ID: "m4"}, Status: "killed"}, // other R
		{Repo: "c/d", R: "r1", Mutant: T2Mutant{ID: "m5"}, Status: "killed"}, // other repo
		{Repo: "a/b", R: "r1", Mutant: T2Mutant{ID: "m6"}, Status: "killed"},
	}
	var b strings.Builder
	for _, r := range recs {
		j, _ := json.Marshal(r)
		b.Write(append(j, '\n'))
	}
	if err := os.WriteFile(filepath.Join(dir, "oracle.jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	ids := func(c DynEvalConfig, only map[string]bool) []string {
		t.Helper()
		ks, err := c.killedMutants(only)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, k := range ks {
			out = append(out, k.Mutant.ID)
		}
		return out
	}
	base := DynEvalConfig{T2: T2Config{Dir: dir}, Repo: T2Repo{Name: "a/b", R: "r1"}}
	if got := ids(base, nil); !reflect.DeepEqual(got, []string{"m1", "m2", "m6"}) {
		t.Fatalf("all = %v", got)
	}
	s1, s2 := base, base
	s1.Shard, s1.Shards = 1, 2
	s2.Shard, s2.Shards = 2, 2
	if a, b := ids(s1, nil), ids(s2, nil); !reflect.DeepEqual(a, []string{"m1", "m6"}) || !reflect.DeepEqual(b, []string{"m2"}) {
		t.Fatalf("shards = %v %v", a, b)
	}
	if got := ids(base, map[string]bool{"m6": true}); !reflect.DeepEqual(got, []string{"m6"}) {
		t.Fatalf("only = %v", got)
	}
}

func skipped(eco, why string) model.Widening {
	return model.Widening{Reason: model.ReasonDynamicSkipped, Detail: eco + ": " + why}
}

func TestDynSummarizeRust(t *testing.T) {
	lib, integ, doc := "crates/a::lib", "crates/a::test:api", "crates/a::doc"
	static := model.Selection{Scope: model.TierGraph, Tests: []model.SelectedTest{
		{Unit: lib, Runner: "cargo"}, {Unit: integ, Runner: "cargo"}, {Unit: doc, Runner: "cargo"},
	}}
	hybrid := model.Selection{Scope: model.TierGraph,
		Tests: []model.SelectedTest{
			{Unit: lib, Runner: "cargo", ClassFilter: true, Classes: []string{"tests::muls"}},
			{Unit: integ, Runner: "cargo", ClassFilter: true}, // compile only
			{Unit: doc, Runner: "cargo"},
		},
		Narrowed: []model.NarrowedTest{{Unit: lib + "#tests::adds"}, {Unit: integ + "#api_add"}, {Unit: "test/x_test.dart"}},
	}
	red := []string{lib, integ, doc}
	fns := map[string][]string{lib: {"tests::muls", "tests::adds"}, integ: {"api_mul"}}
	st := dynSummarize(static, rustdyn.Eco, RustDynNarrowable, rustDynRemoved, red, fns)
	hy := dynSummarize(hybrid, rustdyn.Eco, RustDynNarrowable, rustDynRemoved, red, fns)
	if st.Units != 2 || len(st.Missed) != 0 || len(st.Removed) != 0 {
		t.Fatalf("static = %+v", st)
	}
	if hy.Units != 2 || hy.CompileOnly != 1 || len(hy.Filtered) != 2 {
		t.Fatalf("hybrid = %+v", hy)
	}
	if want := []string{lib + "#tests::adds", integ + "#api_add"}; !reflect.DeepEqual(hy.Removed, want) {
		t.Fatalf("removed = %v, want %v", hy.Removed, want)
	}
	want := []string{lib + "#tests::adds", integ + "#api_mul"}
	if !reflect.DeepEqual(hy.Missed, want) || !reflect.DeepEqual(dynIntroduced(st, hy), want) {
		t.Fatalf("missed = %v, introduced %v, want %v", hy.Missed, dynIntroduced(st, hy), want)
	}
	if u := rustUnattributed([]string{lib, integ}, map[string][]string{lib: {"x"}}, nil, hy); !reflect.DeepEqual(u, []string{integ}) {
		t.Fatalf("unattributed = %v", u)
	}
}

// A red file the static selection already misses is the static layer's miss, not the dynamic layer's; a full selection
// misses nothing.
func TestDynSummarizeDartAndIntroduced(t *testing.T) {
	a, b, c := "test/a_test.dart", "test/b_test.dart", "test/c_test.dart"
	static := model.Selection{Scope: model.TierGraph, Tests: []model.SelectedTest{{Unit: a, Runner: "dart"}, {Unit: b, Runner: "flutter"}}}
	hybrid := model.Selection{Scope: model.TierGraph, Tests: []model.SelectedTest{{Unit: b, Runner: "flutter"}},
		Narrowed: []model.NarrowedTest{{Unit: a}}}
	red := []string{a, c}
	st := dynSummarize(static, dartdyn.Eco, DartDynNarrowable, dartDynRemoved, red, nil)
	hy := dynSummarize(hybrid, dartdyn.Eco, DartDynNarrowable, dartDynRemoved, red, nil)
	if !reflect.DeepEqual(st.Missed, []string{c}) || !reflect.DeepEqual(hy.Missed, []string{a, c}) {
		t.Fatalf("missed static %v hybrid %v", st.Missed, hy.Missed)
	}
	if got := dynIntroduced(st, hy); !reflect.DeepEqual(got, []string{a}) {
		t.Fatalf("introduced = %v", got)
	}
	if !reflect.DeepEqual(hy.Removed, []string{a}) || hy.Units != 1 || st.Units != 2 {
		t.Fatalf("hybrid %+v static %+v", hy, st)
	}
	full := dynSummarize(model.Selection{Scope: model.TierFull}, dartdyn.Eco, DartDynNarrowable, dartDynRemoved, red, nil)
	if len(full.Missed) != 0 {
		t.Fatalf("full selection missed %v", full.Missed)
	}
	sk := dynSummarize(model.Selection{Scope: model.TierGraph, Warnings: []model.Widening{skipped("dart", "no records (run x)")}},
		dartdyn.Eco, DartDynNarrowable, dartDynRemoved, nil, nil)
	if sk.Skip != "no records (run x)" {
		t.Fatalf("skip = %q", sk.Skip)
	}
}

func TestRustRedFns(t *testing.T) {
	lib, bin, doc := "::lib", "::bin:cli", "::doc"
	v := RustFnVerdict{Units: map[string]rustUnitRun{
		lib: {Status: "failed", Failed: []string{"a", "b", "flaky_at_r"}},
		bin: {Status: "passed"},
	}}
	atR := map[string]rustUnitRun{lib: {Status: "failed", Failed: []string{"flaky_at_r"}}}
	narrow := func(u string) bool { return u != doc }
	fns, notRepro := rustRedFns([]string{lib, bin, doc}, v, atR, narrow)
	if !reflect.DeepEqual(fns, map[string][]string{lib: {"a", "b"}}) || !reflect.DeepEqual(notRepro, []string{bin}) {
		t.Fatalf("fns %v notRepro %v", fns, notRepro)
	}
}

func TestClassifyGuardAndBuckets(t *testing.T) {
	narrow := RustDynNarrowable
	sel := func(scope model.Tier, why string) model.Selection {
		s := model.Selection{Scope: scope, Tests: []model.SelectedTest{{Unit: ".::lib", Runner: "cargo"}, {Unit: ".::doc", Runner: "cargo"}}}
		if why != "" {
			s.Warnings = []model.Widening{skipped("rust", why)}
		}
		return s
	}
	cases := []struct {
		why, stage, bucket string
	}{
		{"no records (run `bgraph record --eco rust`)", "accepted", "accepted"},
		{"", "inactive", "inactive: no narrowable unit selected"},
		{"the selection is full (never narrowed)", "refused", "refused: full selection"},
		{"widening module_scope on Cargo.toml (a manifest, lockfile, unresolved import or global change)", "refused", "refused: widening (manifest, lockfile, unresolved import or global change)"},
		{"build.rs: build script (runs at compile time; never narrowed)", "refused", "refused: build script"},
		{"src/new.rs: status A (only modifications of existing files: ...)", "refused", "refused: not a modification (status A)"},
		{"Cargo.toml: claimed as a manifest, lockfile or other build input", "refused", "refused: claimed build input"},
		{"lib/a.dart: a change to a // @dart= comment", "refused", "refused: coverage-relevant comment (// @dart=, coverage:ignore)"},
	}
	for _, c := range cases {
		gc := DynGuardCommit{}
		classifyGuard(&gc, sel(model.TierGraph, c.why), "rust", narrow)
		if gc.Stage != c.stage || gc.Bucket != c.bucket || gc.Units != 1 {
			t.Errorf("%q: stage %s bucket %q units %d, want %s %q", c.why, gc.Stage, gc.Bucket, gc.Units, c.stage, c.bucket)
		}
	}
	md := DynGuardMarkdown([]DynGuardResult{{Eco: "rust", Repo: "a/b", Head: "0123456789abcdef", Commits: []DynGuardCommit{
		{Stage: "accepted", Bucket: "accepted"}, {Stage: "refused", Bucket: "refused: build script"}, {Stage: "inactive"},
	}}})
	if !strings.Contains(md, "| a/b | rust | 0123456789 | 3 | 1 | 1 | 1 | 0 | 50% |") || !strings.Contains(md, "- 1: refused: build script") {
		t.Fatalf("guard markdown:\n%s", md)
	}
}

func TestDynT2Markdown(t *testing.T) {
	rs := []DynT2Result{
		{Eco: "rust", Repo: "a/b", R: "0123456789abcdef", Shard: "1/2", Mutants: []DynMutant{
			{ID: "m1", File: "src/lib.rs", Line: 3, Op: "+->-", Hybrid: LayerSel{Removed: []string{"::lib#x"}, Filtered: map[string][]string{"::lib": {"y"}}}},
			{ID: "m2", Error: "boom"},
		}},
		{Eco: "rust", Repo: "a/b", R: "0123456789abcdef", Shard: "2/2", Mutants: []DynMutant{
			{ID: "m3", File: "src/lib.rs", Line: 9, Op: "<-><=", Violations: []string{"::lib#z"}, Hybrid: LayerSel{Skip: "no records"}},
		}},
	}
	md := DynT2Markdown(rs)
	for _, want := range []string{"| a/b | rust | 0123456789 | 3 | 1 | 1 | 0 | 1 | 1 | 1 | 1 (0) | 0 |", "- a/b m3 src/lib.rs:9 <-><=: ::lib#z", "- 1: no records"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
	if rs[1].Violations() != 1 || rs[0].Violations() != 0 {
		t.Fatal("Violations()")
	}
}

// RunDynGuardRate on a real git history of a small Cargo package (no cargo needed: the guard runs before any toolchain probe).
func TestRunDynGuardRateRust(t *testing.T) {
	if err := SetupHermeticEnv(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	tgit(t, repo, "init", "-q")
	writeF(t, repo, "Cargo.toml", []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n"))
	writeF(t, repo, "src/lib.rs", []byte("pub fn add(a: i32, b: i32) -> i32 {\n    a + b\n}\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn adds() {\n        assert_eq!(super::add(1, 2), 3);\n    }\n}\n"))
	writeF(t, repo, "README.md", []byte("demo\n"))
	tgit(t, repo, "add", "-A")
	tgit(t, repo, "commit", "-q", "-m", "init")
	steps := []struct {
		file, content string
	}{
		{"src/lib.rs", "pub fn add(a: i32, b: i32) -> i32 {\n    b + a\n}\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn adds() {\n        assert_eq!(super::add(1, 2), 3);\n    }\n}\n"}, // body: accepted
		{"build.rs", "fn main() {}\n"}, // new build script: refused
		{"README.md", "demo!\n"},       // docs only: inactive
	}
	for _, s := range steps {
		writeF(t, repo, s.file, []byte(s.content))
		tgit(t, repo, "add", "-A")
		tgit(t, repo, "commit", "-q", "-m", s.file)
	}
	head := tgit(t, repo, "rev-parse", "HEAD")
	res, err := RunDynGuardRate(context.Background(), rustdyn.Eco, "demo", repo, filepath.Join(t.TempDir(), "state"), head, 10, RustDynNarrowable, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Examined != 4 || len(res.Commits) != 3 {
		t.Fatalf("examined %d, commits %+v", res.Examined, res.Commits)
	}
	got := []string{res.Commits[0].Stage, res.Commits[1].Stage, res.Commits[2].Stage} // newest first
	if !reflect.DeepEqual(got, []string{"inactive", "refused", "accepted"}) {
		for _, c := range res.Commits {
			t.Logf("%v %s %s %s", c.Files, c.Stage, c.Bucket, c.Reason)
		}
		t.Fatalf("stages = %v", got)
	}
}

func TestDartSuitePathInNative(t *testing.T) {
	cases := []struct{ root, pkg, p, want string }{
		{"/repo", "pkgs/x", "/repo/pkgs/x/test/a_test.dart", "pkgs/x/test/a_test.dart"},
		{"/home/runner/work/eval/flutter__pkg", ".", "/home/runner/work/eval/flutter__pkg/test/w_test.dart", "test/w_test.dart"},
		{`C:\w\eval\r`, "packages/m", `C:\w\eval\r\packages\m\test\b_test.dart`, "packages/m/test/b_test.dart"},
		{"/home/runner/r", "packages/m", "test/c_test.dart", "packages/m/test/c_test.dart"},
	}
	for _, c := range cases {
		if got := dartSuitePathIn(c.root, c.pkg, c.p); got != c.want {
			t.Errorf("dartSuitePathIn(%q, %q, %q) = %q, want %q", c.root, c.pkg, c.p, got, c.want)
		}
	}
	if dartSuitePath("pkgs/x", "/repo/pkgs/x/test/a_test.dart") != "pkgs/x/test/a_test.dart" {
		t.Fatal("container paths changed")
	}
	flutter := "name: app\ndependencies:\n  flutter:\n    sdk: flutter\n"
	plain := "name: lib\ndependencies:\n  path: ^1.9.0\n"
	if !dartFlutterSDKDep.MatchString(flutter) || dartFlutterSDKDep.MatchString(plain) {
		t.Fatal("Flutter SDK dependency detection")
	}
}

// Native mode reads each package's pubspec to pick dart or flutter, and needs no Docker.
func TestStartDartContainerNative(t *testing.T) {
	root := t.TempDir()
	writeF(t, root, "pubspec.yaml", []byte("name: root\ndependencies:\n  flutter:\n    sdk: flutter\n"))
	writeF(t, root, "packages/core/pubspec.yaml", []byte("name: core\n"))
	r := T2Repo{Name: "x/y", Image: dartNativeImage, Packages: []string{".", "packages/core"}}
	t.Setenv("BGRAPH_DART_IMAGE", "")
	c, err := startDartContainer(context.Background(), r, root)
	if err != nil {
		t.Fatal(err)
	}
	defer c.stop()
	if !c.native || c.dartTool(".") != "flutter" || c.dartTool("packages/core") != "dart" {
		t.Fatalf("native container %+v", c)
	}
}

// The same over a small Dart package: a function-body edit passes every guard (stops at "no records"), a pubspec change refuses.
func TestRunDynGuardRateDart(t *testing.T) {
	if err := SetupHermeticEnv(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	tgit(t, repo, "init", "-q")
	writeF(t, repo, "pubspec.yaml", []byte("name: calc\nenvironment:\n  sdk: ^3.4.0\ndev_dependencies:\n  test: ^1.25.0\n"))
	writeF(t, repo, "lib/calc.dart", []byte("int add(int a, int b) {\n  return a + b;\n}\n"))
	writeF(t, repo, "test/calc_test.dart", []byte("import 'package:calc/calc.dart';\nimport 'package:test/test.dart';\n\nvoid main() {\n  test('add', () => expect(add(1, 2), 3));\n}\n"))
	tgit(t, repo, "add", "-A")
	tgit(t, repo, "commit", "-q", "-m", "init")
	writeF(t, repo, "lib/calc.dart", []byte("int add(int a, int b) {\n  return b + a;\n}\n"))
	tgit(t, repo, "commit", "-q", "-am", "body")
	writeF(t, repo, "pubspec.yaml", []byte("name: calc\nenvironment:\n  sdk: ^3.5.0\ndev_dependencies:\n  test: ^1.25.0\n"))
	tgit(t, repo, "commit", "-q", "-am", "pubspec")
	head := tgit(t, repo, "rev-parse", "HEAD")
	res, err := RunDynGuardRate(context.Background(), dartdyn.Eco, "calc", repo, filepath.Join(t.TempDir(), "state"), head, 10, DartDynNarrowable, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Commits) != 2 || res.Commits[0].Stage != "refused" || res.Commits[1].Stage != "accepted" || res.Commits[1].Units != 1 {
		for _, c := range res.Commits {
			t.Logf("%v %s units=%d %s %s", c.Files, c.Stage, c.Units, c.Bucket, c.Reason)
		}
		t.Fatalf("stages: %+v", res.Commits)
	}
}

// The Rust and Dart dynamic-layer manifests load, pin full SHAs and run the Dart suites natively (CI has no Docker).
func TestLayerDynManifests(t *testing.T) {
	for eco, file := range map[string]string{"rust": "t2-rust-dyn.json", "dart": "t2-dart-dyn.json"} {
		m, err := LoadT2Manifest(filepath.Join("..", "..", "evalkit", "manifest", file))
		if err != nil {
			t.Fatal(err)
		}
		if len(m.Repos) < 2 {
			t.Fatalf("%s: %d repos", file, len(m.Repos))
		}
		flutter := false
		for _, r := range m.Repos {
			if r.Eco != eco || len(r.R) != 40 || r.Remote == "" || r.Dir == "" || r.Tries == 0 || r.Seed == "" {
				t.Errorf("%s: %+v", file, r)
			}
			if eco == "dart" && r.Image != dartNativeImage {
				t.Errorf("%s: %s image %q, want native", file, r.Name, r.Image)
			}
			flutter = flutter || r.Name == "rrousselGit/provider"
		}
		if eco == "dart" && !flutter {
			t.Errorf("%s: no Flutter package", file)
		}
	}
}
