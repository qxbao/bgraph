package elixirdyn

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

func TestPlainEdgeAndNarrowable(t *testing.T) {
	for _, e := range []model.Edge{
		{Kind: model.EdgeImport, Spec: "Math"},
		{Kind: model.EdgeImplicit, Spec: "test_helper.exs"},
		{Kind: model.EdgeImplicit, Spec: "test/support"},
	} {
		if !PlainEdge(e) {
			t.Errorf("PlainEdge(%+v) = false, want true", e)
		}
	}
	for _, e := range []model.Edge{
		{Kind: model.EdgeFixtureData, Spec: "priv/a.txt"},
		{Kind: model.EdgePattern, Spec: "lib/**/*.heex"},
		{Kind: model.EdgeRule, Spec: "rule"},
		{Kind: model.EdgeContract, Spec: "Order"},
		{Kind: model.EdgeSymlink, Spec: "link"},
		{Kind: model.EdgeImplicit, Spec: "other"},
	} {
		if PlainEdge(e) {
			t.Errorf("PlainEdge(%+v) = true, want false", e)
		}
	}

	if !Narrowable(model.SelectedTest{Unit: "test/a_test.exs"}, Eco) {
		t.Error("file unit should be narrowable")
	}
	if Narrowable(model.SelectedTest{Unit: "test/a_test.exs", Whole: true}, Eco) {
		t.Error("whole unit should not be narrowable")
	}
	if Narrowable(model.SelectedTest{Unit: "<elixir-all-tests:.>"}, Eco) {
		t.Error("WholeUnitID should not be narrowable")
	}
	if Narrowable(model.SelectedTest{Unit: "test/a_test.exs"}, "ruby") {
		t.Error("non-elixir unit should not be narrowable")
	}
}

func TestGuardAndNarrowFailClosed(t *testing.T) {
	mathBase := "defmodule Math do\n  def add(a, b) do\n    a + b\n  end\n\n  def mul(a, b) do\n    a * b\n  end\nend\n"
	mathHead := strings.Replace(mathBase, "a * b", "a * b + 1", 1)
	baseTree := tree.NewMapTree(map[string]string{
		"mix.exs":             "defmodule App.MixProject do end\n",
		"lib/math.ex":         mathBase,
		"test/add_test.exs":   "defmodule AddTest do end\n",
		"test/mul_test.exs":   "defmodule MulTest do end\n",
		"test/taint_test.exs": "defmodule TaintTest do end\n",
	})
	headTree := tree.NewMapTree(map[string]string{
		"mix.exs":             "defmodule App.MixProject do end\n",
		"lib/math.ex":         mathHead,
		"test/add_test.exs":   "defmodule AddTest do end\n",
		"test/mul_test.exs":   "defmodule MulTest do end\n",
		"test/taint_test.exs": "defmodule TaintTest do end\n",
	})

	sel := model.Selection{
		Scope:   model.TierGraph,
		Changed: []string{"lib/math.ex"},
		Tests: []model.SelectedTest{
			{Unit: "test/add_test.exs", Project: ".", Runner: RunnerMix, Files: []string{"test/add_test.exs"}},
			{Unit: "test/mul_test.exs", Project: ".", Runner: RunnerMix, Files: []string{"test/mul_test.exs"}},
			{Unit: "test/taint_test.exs", Project: ".", Runner: RunnerMix, Files: []string{"test/taint_test.exs"}},
		},
		IndexStats: map[string]int{"units": 3},
	}
	ch := []dynamic.Change{{
		Path: "lib/math.ex", Status: 'M', OldMode: "100644", NewMode: "100644",
		BaseRole: model.RoleSource, HeadRole: model.RoleSource,
	}}
	changed, why := Guard(sel, ch, baseTree, headTree)
	if why != "" || len(changed) != 1 || changed[0].Kind != KindLines {
		t.Fatalf("Guard failed: changed=%+v why=%q", changed, why)
	}

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	mkRec := func(unit, lc string) dynamic.Record {
		return dynamic.Record{
			Eco: Eco, Unit: unit, Collector: CollectorID, Commit: "c0", Env: "env-A",
			Complete: true, Pass: true, Recorded: now,
			Deps: map[string]string{
				unit:          baseTree.Key(unit),
				"lib/math.ex": baseTree.Key("lib/math.ex"),
			},
			LineCov: map[string]string{"lib/math.ex": lc},
		}
	}
	recs := []dynamic.Record{
		mkRec("test/add_test.exs", "3|7"),   // executed add (line 3), did not execute mul (line 7)
		mkRec("test/mul_test.exs", "7|3"),   // executed mul (line 7)
		mkRec("test/taint_test.exs", "3|7"), // executed add only, BUT statically tainted via WalkTainted!
	}

	out := Narrow(sel, Params{
		Env:     func(model.SelectedTest) (string, string) { return "env-A", "" },
		Records: recs,
		Base:    baseTree,
		UnitEco: map[string]string{"test/add_test.exs": Eco, "test/mul_test.exs": Eco, "test/taint_test.exs": Eco},
		Changed: changed,
		Tainted: map[string]bool{"test/taint_test.exs": true},
	})
	var kept, narrowed []string
	for _, x := range out.Tests {
		kept = append(kept, x.Unit)
	}
	for _, x := range out.Narrowed {
		narrowed = append(narrowed, x.Unit)
	}
	if !slices.Equal(kept, []string{"test/mul_test.exs", "test/taint_test.exs"}) || !slices.Equal(narrowed, []string{"test/add_test.exs"}) {
		t.Fatalf("kept=%v narrowed=%v", kept, narrowed)
	}

	// Line-shift protection: adding a line inside add (line 3) shifts mul (line 7) -> mul_test.exs MUST be kept!
	headShift := tree.NewMapTree(map[string]string{
		"mix.exs":             "defmodule App.MixProject do end\n",
		"lib/math.ex":         strings.Replace(mathBase, "    a + b\n", "    x = a + b\n    x\n", 1),
		"test/add_test.exs":   "defmodule AddTest do end\n",
		"test/mul_test.exs":   "defmodule MulTest do end\n",
		"test/taint_test.exs": "defmodule TaintTest do end\n",
	})
	chShift, why := Guard(sel, ch, baseTree, headShift)
	if why != "" || !chShift[0].Shift {
		t.Fatalf("expected shift, got changed=%+v why=%q", chShift, why)
	}
	outShift := Narrow(sel, Params{
		Env:     func(model.SelectedTest) (string, string) { return "env-A", "" },
		Records: recs[:2],
		Base:    baseTree,
		UnitEco: map[string]string{"test/add_test.exs": Eco, "test/mul_test.exs": Eco, "test/taint_test.exs": Eco},
		Changed: chShift,
	})
	if len(outShift.Narrowed) != 0 {
		t.Fatalf("line shift above mul should keep mul_test.exs, narrowed=%+v", outShift.Narrowed)
	}

	// Uninstrumented changed function span -> kept fail-closed.
	recsNoInst := []dynamic.Record{mkRec("test/add_test.exs", "3|")} // line 7 (mul) neither executed nor unexecuted
	outNoInst := Narrow(sel, Params{
		Env:     func(model.SelectedTest) (string, string) { return "env-A", "" },
		Records: recsNoInst,
		Base:    baseTree,
		UnitEco: map[string]string{"test/add_test.exs": Eco, "test/mul_test.exs": Eco, "test/taint_test.exs": Eco},
		Changed: changed,
	})
	if len(outNoInst.Narrowed) != 0 {
		t.Fatalf("uninstrumented span must not narrow: %+v", outNoInst.Narrowed)
	}

	// Guard fault injection: forbidden change kinds must refuse narrowing.
	forbidden := map[string]dynamic.Change{
		"added":      {Path: "lib/new.ex", Status: 'A', NewMode: "100644", HeadRole: model.RoleSource},
		"deleted":    {Path: "lib/math.ex", Status: 'D', OldMode: "100644", BaseRole: model.RoleSource},
		"mode":       {Path: "lib/math.ex", Status: 'M', OldMode: "100644", NewMode: "100755", BaseRole: model.RoleSource, HeadRole: model.RoleSource},
		"symlink":    {Path: "lib/math.ex", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleSource, HeadRole: model.RoleSource, Linked: true},
		"global":     {Path: "lib/math.ex", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleSource, HeadRole: model.RoleSource, Global: true},
		"claimed":    {Path: "mix.exs", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleManifest, HeadRole: model.RoleManifest, Claimed: true},
		"declared":   {Path: "lib/math.ex", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleSource, HeadRole: model.RoleSource, Declared: true},
		"rule":       {Path: "lib/math.ex", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleSource, HeadRole: model.RoleSource, Rule: true},
		"erlang src": {Path: "src/foo.erl", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleSource, HeadRole: model.RoleSource},
		"heex tmpl":  {Path: "lib/app.heex", Status: 'M', OldMode: "100644", NewMode: "100644", BaseRole: model.RoleData, HeadRole: model.RoleData},
	}
	for name, fc := range forbidden {
		s2 := sel
		s2.Changed = []string{fc.Path}
		if _, w := Guard(s2, []dynamic.Change{fc}, baseTree, headTree); w == "" {
			t.Errorf("Guard accepted forbidden change %q", name)
		}
	}
}
