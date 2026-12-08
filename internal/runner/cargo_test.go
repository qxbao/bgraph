package runner

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
)

func cargoUnit(id, dir, pkg string) model.SelectedTest {
	return model.SelectedTest{Unit: id, Project: dir, Runner: "cargo", Package: pkg, Files: []string{"<rust:" + id + ">"}}
}

func TestCargoCommands(t *testing.T) {
	s := model.Selection{Scope: model.TierGraph, Tests: []model.SelectedTest{
		cargoUnit("crates/foo::test:b", "crates/foo", "foo"),
		cargoUnit("crates/foo::lib", "crates/foo", "foo"),
		cargoUnit("crates/foo::test:a", "crates/foo", "foo"),
		cargoUnit("crates/foo::doc", "crates/foo", "foo"),
		cargoUnit("crates/foo::bin:cli", "crates/foo", "foo"),
		cargoUnit("crates/foo::bench:fast", "crates/foo", "foo"),
		cargoUnit("crates/foo::example:demo", "crates/foo", "foo"),
		cargoUnit(".::lib", ".", "root-pkg"),
		cargoUnit("crates/bar::doc", "crates/bar", "bar"),
	}}
	p, err := Commands(s, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	for _, c := range p.Commands {
		got = append(got, c.Argv)
		if c.Runner != "cargo" {
			t.Errorf("runner %q", c.Runner)
		}
	}
	want := [][]string{
		{"cargo", "test", "-p", "root-pkg", "--lib"},
		{"cargo", "test", "-p", "bar", "--doc"},
		{"cargo", "test", "-p", "foo", "--lib", "--bin", "cli", "--test", "a", "--test", "b", "--bench", "fast", "--example", "demo"},
		{"cargo", "test", "-p", "foo", "--doc"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got\n%v\nwant\n%v", got, want)
	}
	found := false
	for _, n := range p.Notes {
		if strings.Contains(n, "feature unification") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing feature-unification note: %v", p.Notes)
	}
}

func TestCargoFallbacks(t *testing.T) {
	// No package name: address the package by manifest path. Unknown ID: the whole package, never dropped.
	s := model.Selection{Scope: model.TierModule, Tests: []model.SelectedTest{
		{Unit: "x/y::lib", Project: "x/y", Runner: "cargo"},
		{Unit: "weird", Project: "w", Runner: "cargo", Package: "w"},
	}}
	p, _ := Commands(s, Options{})
	var got [][]string
	for _, c := range p.Commands {
		got = append(got, c.Argv)
	}
	want := [][]string{
		{"cargo", "test", "-p", "w", "--all-targets"},
		{"cargo", "test", "-p", "w", "--doc"},
		{"cargo", "test", "--manifest-path", "x/y/Cargo.toml", "--lib"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got\n%v\nwant\n%v", got, want)
	}
}

func TestCargoClassFilter(t *testing.T) {
	libFiltered := cargoUnit("crates/foo::lib", "crates/foo", "foo")
	libFiltered.ClassFilter = true
	libFiltered.Classes = []string{"math::tests::adds", "math::tests::subs"}

	emptyFiltered := cargoUnit("crates/foo::test:api", "crates/foo", "foo")
	emptyFiltered.ClassFilter = true
	emptyFiltered.Classes = nil

	wholeBin := cargoUnit("crates/foo::bin:cli", "crates/foo", "foo")

	docUnit := cargoUnit("crates/foo::doc", "crates/foo", "foo")

	// A filtered target whose --exact list exceeds MaxArgChars falls back to running that target whole.
	overflow := cargoUnit("crates/bar::lib", "crates/bar", "bar")
	overflow.ClassFilter = true
	overflow.Classes = []string{"very_long_module_name::very_long_test_function_name_one", "very_long_module_name::very_long_test_function_name_two"}

	p, err := Commands(model.Selection{Scope: model.TierGraph, Tests: []model.SelectedTest{
		emptyFiltered, libFiltered, wholeBin, docUnit, overflow,
	}}, Options{MaxArgChars: 90})
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	for _, c := range p.Commands {
		got = append(got, c.Argv)
	}
	want := [][]string{
		{"cargo", "test", "-p", "bar", "--lib"},
		{"cargo", "test", "-p", "foo", "--bin", "cli"},
		{"cargo", "test", "-p", "foo", "--doc"},
		{"cargo", "test", "-p", "foo", "--lib", "--", "--exact", "math::tests::adds", "math::tests::subs"},
		{"cargo", "test", "-p", "foo", "--test", "api", "--no-run"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got\n%v\nwant\n%v", got, want)
	}
	if !strings.Contains(p.Commands[3].Note, "2 test functions") {
		t.Errorf("lib note %q", p.Commands[3].Note)
	}
	if !strings.Contains(p.Commands[4].Note, "still compiled") {
		t.Errorf("empty note %q", p.Commands[4].Note)
	}
	if !strings.Contains(strings.Join(p.Notes, "\n"), "do not fit on one command line") {
		t.Errorf("missing overflow fallback note: %v", p.Notes)
	}
}

func TestCargoNextestAndKindDocFailClosed(t *testing.T) {
	libFiltered := cargoUnit("crates/foo::lib", "crates/foo", "foo")
	libFiltered.ClassFilter = true
	libFiltered.Classes = []string{"math::tests::adds", "math::tests::subs"}

	emptyFiltered := cargoUnit("crates/foo::test:api", "crates/foo", "foo")
	emptyFiltered.ClassFilter = true
	emptyFiltered.Classes = nil

	wholeTargets := []model.SelectedTest{
		cargoUnit("crates/foo::bin:cli", "crates/foo", "foo"),
		cargoUnit("crates/foo::bench:fast", "crates/foo", "foo"),
		cargoUnit("crates/foo::example:demo", "crates/foo", "foo"),
		cargoUnit("crates/foo::doc", "crates/foo", "foo"),
		emptyFiltered,
		libFiltered,
	}

	// Overflow target under nextest falls back to running the target whole via nextest.
	overflow := cargoUnit("crates/bar::lib", "crates/bar", "bar")
	overflow.ClassFilter = true
	overflow.Classes = []string{"very_long_module_name::very_long_test_function_name_one", "very_long_module_name::very_long_test_function_name_two"}
	wholeTargets = append(wholeTargets, overflow)

	p, err := Commands(model.Selection{Scope: model.TierGraph, Tests: wholeTargets}, Options{RustRunner: "nextest", MaxArgChars: 110})
	if err != nil {
		t.Fatal(err)
	}
	type pair struct {
		runner string
		argv   []string
	}
	var got []pair
	for _, c := range p.Commands {
		got = append(got, pair{c.Runner, c.Argv})
	}
	want := []pair{
		{"nextest", []string{"cargo", "nextest", "run", "-p", "bar", "--lib"}},
		{"nextest", []string{"cargo", "nextest", "run", "-p", "foo", "--bin", "cli", "--bench", "fast", "--example", "demo"}},
		{"cargo", []string{"cargo", "test", "-p", "foo", "--doc"}},
		{"nextest", []string{"cargo", "nextest", "run", "-p", "foo", "--lib", "-E", "test(=math::tests::adds) | test(=math::tests::subs)"}},
		{"nextest", []string{"cargo", "nextest", "run", "-p", "foo", "--test", "api", "--no-run"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got\n%+v\nwant\n%+v", got, want)
	}

	// RustRunner="auto" switches to nextest only when .config/nextest.toml exists at or above the crate.
	root := t.TempDir()
	autoSel := model.Selection{Scope: model.TierGraph, Tests: []model.SelectedTest{
		cargoUnit("crates/foo::lib", "crates/foo", "foo"),
		cargoUnit("crates/foo::doc", "crates/foo", "foo"),
	}}
	pNoCfg, _ := Commands(autoSel, Options{RustRunner: "auto", Root: root})
	if len(pNoCfg.Commands) != 2 || pNoCfg.Commands[0].Argv[1] != "test" {
		t.Fatalf("expected cargo test without nextest.toml, got %+v", pNoCfg.Commands)
	}
	if err := os.MkdirAll(filepath.Join(root, ".config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".config", "nextest.toml"), []byte("[profile.default]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pWithCfg, _ := Commands(autoSel, Options{RustRunner: "auto", Root: root})
	if len(pWithCfg.Commands) != 2 || pWithCfg.Commands[0].Runner != "nextest" || pWithCfg.Commands[0].Argv[1] != "nextest" ||
		pWithCfg.Commands[1].Runner != "cargo" || pWithCfg.Commands[1].Argv[len(pWithCfg.Commands[1].Argv)-1] != "--doc" {
		t.Fatalf("expected nextest + cargo test --doc with nextest.toml, got %+v", pWithCfg.Commands)
	}

	// Unsafe characters (space, backslash, quote, filterset operator) in ClassFilter names must be rejected by
	// nextestFilterExpr and fall back fail-closed to running the whole target.
	for _, unsafeFn := range []string{"mod::test with space", `mod::back\slash`, "mod::quote'x", "mod::pipe|inj"} {
		if expr, ok := nextestFilterExpr([]string{unsafeFn}); ok {
			t.Fatalf("nextestFilterExpr(%q) unexpectedly succeeded with %q", unsafeFn, expr)
		}
		u := cargoUnit("crates/foo::lib", "crates/foo", "foo")
		u.ClassFilter = true
		u.Classes = []string{unsafeFn}
		pUnsafe, err := Commands(model.Selection{Scope: model.TierGraph, Tests: []model.SelectedTest{u}}, Options{RustRunner: "nextest"})
		if err != nil {
			t.Fatal(err)
		}
		if len(pUnsafe.Commands) != 1 || !reflect.DeepEqual(pUnsafe.Commands[0].Argv, []string{"cargo", "nextest", "run", "-p", "foo", "--lib"}) {
			t.Fatalf("unsafe function %q did not fall back to whole target: %+v", unsafeFn, pUnsafe.Commands)
		}
	}
}
