package evalkit

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/eco/zig"
	"github.com/qxbao/bgraph/internal/model"
)

// candTexts renders the candidates as "before->after" for compact assertions.
func candTexts(src string, cs []rustCand) []string {
	var out []string
	for _, c := range cs {
		out = append(out, src[c.Start:c.End]+"->"+c.Repl)
	}
	sort.Strings(out)
	return out
}

func TestElixirScanSkipsStringsCommentsSigilsAndCharLiterals(t *testing.T) {
	src := `defmodule M do
  @moduledoc """
  a == b and true # not code
  """
  # x + y in a comment
  def f(a, b) when a > 0 and b != nil do
    s = "a + b #{a - b} == c"
    r = ~r/a + b/i
    w = ~w(a + b)
    c = ?+
    q = :"x == y"
    ok = valid?(a) || false
    {a + b, a <= b, a === b, :true, true: 1, enabled: true}
    [a | rest] = a ++ b
    a - 1
  end
end
`
	got := candTexts(src, elixirScan([]byte(src)))
	wantSet := []string{"!=->==", "+->-", "-->+", "<=->>", "===->!==", ">-><=", "and->or", "false->true", "true->false", "||->&&"}
	sort.Strings(wantSet)
	if !reflect.DeepEqual(got, wantSet) {
		t.Fatalf("elixir candidates\n got %v\nwant %v", got, wantSet)
	}
}

func TestZigScanSkipsTestBlocksCommentsAndStrings(t *testing.T) {
	src := `const std = @import("std");
// a == b in a comment
pub fn add(a: u32, b: u32) u32 {
    const s = "a + b";
    const m =
        \\ a - b
    ;
    _ = s;
    _ = m;
    if (a < b and true) return a + b;
    return a -% b;
}
test "add" {
    try std.testing.expect(add(1, 2) == 3);
}
test {
    _ = 1 + 2;
}
const E = error{A} || error{B};
const x = .{ .true = 1 };
`
	got := candTexts(src, zigScan([]byte(src)))
	want := []string{"+->-", "<->>=", "and->or", "true->false"}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("zig candidates\n got %v\nwant %v", got, want)
	}
}

func TestShardsPartitionMutants(t *testing.T) {
	var muts []T2Mutant
	for i := 0; i < 10; i++ {
		muts = append(muts, T2Mutant{ID: string(rune('a' + i))})
	}
	seen := map[string]int{}
	for k := 1; k <= 3; k++ {
		cfg := &T2Config{Shard: k, Shards: 3}
		for _, m := range cfg.shardMutants(muts) {
			seen[m.ID]++
		}
		if got := cfg.shardKillTarget(10); got != 4 {
			t.Errorf("kill target of 10 over 3 shards = %d, want 4", got)
		}
	}
	if len(seen) != 10 {
		t.Fatalf("shards cover %d of 10 mutants", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("mutant %s in %d shards", id, n)
		}
	}
	if got := (&T2Config{}).shardMutants(muts); len(got) != 10 {
		t.Errorf("unsharded keeps %d mutants", len(got))
	}
	for _, bad := range []string{"0/2", "3/2", "1", "a/b", "1/0", "01/2"} {
		if _, _, err := ParseShard(bad); err == nil {
			t.Errorf("ParseShard(%q) accepted", bad)
		}
	}
	if k, n, err := ParseShard("2/4"); err != nil || k != 2 || n != 4 {
		t.Errorf("ParseShard(2/4) = %d %d %v", k, n, err)
	}
}

func TestMergeT2ShardResults(t *testing.T) {
	repo := T2Repo{Name: "a/b", Dir: "b", Eco: "zig"}
	check := func(id string, sel, units int, missed ...string) T2Check {
		return T2Check{Rec: T2Record{Repo: "a/b", Status: "killed", Mutant: T2Mutant{ID: id}}, Selected: sel, Units: units, Missed: missed}
	}
	viol := check("b-03", 1, 4, "zig#test")
	s1 := T2Result{Wall: time.Minute, RunTests: true, Repos: []T2RepoResult{{Repo: repo, Baseline: T2Baseline{R: "r1", Files: 4}, Killed: 2, Survived: 1,
		Generated: 9, Checks: []T2Check{check("b-01", 1, 4), check("b-04", 2, 4)}}}}
	s2 := T2Result{Wall: 2 * time.Minute, Repos: []T2RepoResult{{Repo: repo, Killed: 1, NoCompile: 2, Generated: 9,
		Checks: []T2Check{viol}, Violations: []T2Check{viol}}}}
	dir := t.TempDir()
	for i, q := range []T2Result{s1, s2} {
		if err := WriteT2(filepath.Join(dir, "shard-"+string(rune('1'+i))), q); err != nil {
			t.Fatal(err)
		}
	}
	parts, files, err := LoadT2Results([]string{dir})
	if err != nil || len(parts) != 2 || len(files) != 2 {
		t.Fatalf("load: %d parts %v %v", len(parts), files, err)
	}
	m := MergeT2(parts)
	if len(m.Repos) != 1 || m.Violations != 1 || m.Wall != 2*time.Minute || !m.RunTests {
		t.Fatalf("merged = %+v", m)
	}
	r := m.Repos[0]
	if r.Killed != 3 || r.Survived != 1 || r.NoCompile != 2 || r.Generated != 9 || r.Baseline.R != "r1" || len(r.Checks) != 3 {
		t.Fatalf("merged repo = %+v", r)
	}
	if ids := []string{r.Checks[0].Rec.Mutant.ID, r.Checks[1].Rec.Mutant.ID, r.Checks[2].Rec.Mutant.ID}; !slices.IsSorted(ids) {
		t.Errorf("checks not sorted: %v", ids)
	}
	if r.MedBgraph != 0.25 {
		t.Errorf("median selection = %v, want 0.25", r.MedBgraph)
	}
	sum := T2Summary(m)
	if !strings.Contains(sum, "FAIL: 1 safety violation") || !strings.Contains(sum, "b-03") {
		t.Errorf("summary misses the violation:\n%s", sum)
	}
	if inc := T2Incomplete(T2Result{Repos: []T2RepoResult{{Repo: repo, Survived: 3}}}); len(inc) != 1 {
		t.Errorf("a repo without killed mutants must be incomplete: %v", inc)
	}
}

func TestParseExUnitResults(t *testing.T) {
	root := t.TempDir()
	abs := func(p string) string { return filepath.Join(root, filepath.FromSlash(p)) }
	data := strings.Join([]string{
		"T\tpassed\t" + abs("test/a_test.exs") + "\t:\"test adds\"",
		"T\tfailed\t" + abs("test/a_test.exs") + "\t:\"test subs\"",
		"T\tpassed\t" + abs("test/b_test.exs") + "\t:\"test b\"",
		"T\tskipped\t" + abs("test/c_test.exs") + "\t:\"test c\"",
		"M\tfailed\t" + abs("apps/web/test/d_test.exs") + "\tWeb.DTest",
		"T\tpassed\t/elsewhere/deps/x/test/x_test.exs\t:\"test x\"",
		"S\tdone\t\t",
		"garbage",
	}, "\n")
	run := GoRun{Units: map[string]string{}, Names: map[string][]string{}}
	if n := parseExUnitResults(root, data, &run); n != 1 {
		t.Fatalf("suites = %d", n)
	}
	want := map[string]string{"test/a_test.exs": "failed", "test/b_test.exs": "passed", "apps/web/test/d_test.exs": "failed"}
	if !reflect.DeepEqual(run.Units, want) {
		t.Fatalf("units = %v", run.Units)
	}
	if !reflect.DeepEqual(run.Names["test/a_test.exs"], []string{`:"test subs"`}) {
		t.Errorf("names = %v", run.Names)
	}
}

func TestExUnitFormatterIsEmbedded(t *testing.T) {
	b, err := os.ReadFile("t2_exunit_formatter.exs")
	if err != nil || !strings.Contains(string(b), "defmodule BgraphEval.Formatter") || string(b) != string(exunitFormatter) {
		t.Fatalf("formatter file / embed mismatch: %v", err)
	}
}

func TestParseZigStepsAndFailures(t *testing.T) {
	out := `Steps:
  install (default)            Copy build artifacts to prefix path
  uninstall                    Remove build artifacts from prefix path
  test                         Run all tests in all modes.
  test-math                    Run math tests
  examples                     Build examples

General Options:
  -p, --prefix [path]          Where to install files
`
	if got := parseZigSteps(out); !reflect.DeepEqual(got, []string{"test", "test-math"}) {
		t.Fatalf("steps = %v", got)
	}
	fail := "error: 'math.test.add' failed: expected 3, found 4\nerror: 'math.test.add' failed\nerror: 'x.test.y' failed\n"
	if got := zigFailedTests(fail); !reflect.DeepEqual(got, []string{"math.test.add", "x.test.y"}) {
		t.Errorf("failed tests = %v", got)
	}
	if !reZigCompileError.MatchString("src/math.zig:12:9: error: expected type 'u32'\n") || reZigCompileError.MatchString("/x/math.zig:12:9: 0x1234 in test.add (test)\n") {
		t.Error("compile error regexp")
	}
}

func TestZigMissedNeedsOneRedStepSelected(t *testing.T) {
	unit := func(dir, target, steps string, whole bool) model.SelectedTest {
		return model.SelectedTest{Unit: zig.UnitID(dir, target), Runner: zig.RunnerZigBuild, Project: dir, Package: steps, Whole: whole}
	}
	red := []string{".#test", ".#test-math"}
	cases := []struct {
		name string
		sel  model.Selection
		miss bool
	}{
		{"math step selected", model.Selection{Tests: []model.SelectedTest{unit(".", "src/math.zig", "test-math", false)}}, false},
		{"aggregate selected", model.Selection{Tests: []model.SelectedTest{unit(".", "src/root.zig", "test", false)}}, false},
		{"whole project", model.Selection{Tests: []model.SelectedTest{unit(".", "", "", true)}}, false},
		{"other step only", model.Selection{Tests: []model.SelectedTest{unit(".", "src/io.zig", "test-io", false)}}, true},
		{"other project", model.Selection{Tests: []model.SelectedTest{unit("lib", "src/m.zig", "test-math", false)}}, true},
		{"full scope", model.Selection{Scope: model.TierFull}, false},
		{"nothing", model.Selection{}, true},
	}
	for _, c := range cases {
		if got := zigMissed(c.sel, red); (len(got) > 0) != c.miss {
			t.Errorf("%s: missed = %v, want missed=%v", c.name, got, c.miss)
		}
	}
	if got := zigMissed(model.Selection{Tests: []model.SelectedTest{unit(".", "", "", true)}}, []string{".#test-math"}); len(got) == 0 {
		t.Error("a whole-project `zig build test` does not run a separate test-math step")
	}
}

func TestMutableFiles(t *testing.T) {
	for f, want := range map[string]bool{"lib/a.ex": true, "apps/web/lib/b.ex": true, "test/support/c.ex": false, "deps/x/lib/d.ex": false,
		"config/config.exs": false, "lib/e.exs": false, "priv/f.ex": false} {
		if got := elixirMutable(f, []string{"."}); got != want {
			t.Errorf("elixirMutable(%s) = %v", f, got)
		}
	}
	if elixirMutable("other/lib/a.ex", []string{"apps/web"}) {
		t.Error("a file outside the listed projects is mutable")
	}
	for f, want := range map[string]bool{"src/a.zig": true, "clap.zig": true, "build.zig": false, "test/t.zig": false, "example/e.zig": false,
		".zig-cache/o/x.zig": false, "src/a.zon": false} {
		if got := zigMutable(f); got != want {
			t.Errorf("zigMutable(%s) = %v", f, got)
		}
	}
	r := T2Repo{Include: []string{"src/"}, Exclude: []string{"src/gen"}}
	if !r.includedFile("src/a.zig") || r.includedFile("src/gen/b.zig") || r.includedFile("lib/c.zig") {
		t.Error("include/exclude prefixes")
	}
}

// A shard job that dies (nimble_parsec shard 2/4: the runner was shut down) uploads no t2.json; the merge must name it instead of
// reporting the other shards' evidence as complete.
func TestMergeT2NamesMissingShards(t *testing.T) {
	repo := T2Repo{Name: "a/b", Dir: "b", Eco: "elixir"}
	part := func(k int) T2Result {
		return T2Result{Shard: k, Shards: 4, Repos: []T2RepoResult{{Repo: repo, Killed: 3}}}
	}
	m := MergeT2([]T2Result{part(1), part(3), part(4)})
	inc := T2Incomplete(m)
	if len(inc) != 1 || !strings.Contains(inc[0], "shard(s) [2] of 4") {
		t.Fatalf("incomplete = %v", inc)
	}
	if inc := T2Incomplete(MergeT2([]T2Result{part(1), part(2), part(3), part(4)})); len(inc) != 0 {
		t.Errorf("all shards present: incomplete = %v", inc)
	}
	if inc := T2Incomplete(MergeT2([]T2Result{{Repos: []T2RepoResult{{Repo: repo, Killed: 1}}}})); len(inc) != 0 {
		t.Errorf("an unsharded result: incomplete = %v", inc)
	}
}
