package elixir

import (
	"context"
	"slices"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

func TestUnitIDHelpers(t *testing.T) {
	if got := UnitID(".", "test/math_test.exs"); got != "test/math_test.exs" {
		t.Fatalf("UnitID root = %q", got)
	}
	if got := UnitID("apps/core", "test/math_test.exs"); got != "apps/core/test/math_test.exs" {
		t.Fatalf("UnitID subdir = %q", got)
	}
	wid := WholeUnitID("apps/core")
	if wid != "<elixir-all-tests:apps/core>" || !IsWholeUnitID(wid) {
		t.Fatalf("WholeUnitID = %q", wid)
	}
	if d, ok := ParseWholeUnitID(wid); !ok || d != "apps/core" {
		t.Fatalf("ParseWholeUnitID = (%q, %v)", d, ok)
	}
	if d, f, whole, ok := ParseUnitID(wid); !ok || !whole || d != "apps/core" || f != "" {
		t.Fatalf("ParseUnitID(whole) = (%q, %q, %v, %v)", d, f, whole, ok)
	}
	if d, f, whole, ok := ParseUnitID("apps/core/test/math_test.exs"); !ok || whole || d != "apps/core/test" || f != "apps/core/test/math_test.exs" {
		t.Fatalf("ParseUnitID(file) = (%q, %q, %v, %v)", d, f, whole, ok)
	}
	if _, _, _, ok := ParseUnitID("../escape.exs"); ok {
		t.Fatal("expected ParseUnitID to reject escaping path")
	}
}

func TestFastExitNoMixProject(t *testing.T) {
	tr := tree.NewMapTree(map[string]string{
		"package.json":       `{"name":"web"}`,
		"src/index.ts":       `export const x = 1`,
		"scripts/helper.exs": `IO.puts("hi")`,
	})
	a, err := New().Analyze(context.Background(), tr, scancache.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Projects) != 0 || len(a.Tests) != 0 || len(a.Roles) != 0 || len(a.Edges) != 0 {
		t.Fatalf("expected empty analysis without mix.exs, got %+v", a)
	}
	if ws, ok := New().ClassifyChange("scripts/helper.exs", tr, tr, a); ok || len(ws) != 0 {
		t.Fatalf("expected stray .exs unclaimed, got (%+v, %v)", ws, ok)
	}
}

func TestAnalyzeGraphProtocolsHelpersAndUmbrella(t *testing.T) {
	tr := tree.NewMapTree(map[string]string{
		"mix.exs": `defmodule Root.MixProject do
  use Mix.Project
  def project, do: [apps_path: "apps"]
end`,
		"apps/core/mix.exs": `defmodule Core.MixProject do
  use Mix.Project
  def project, do: [app: :core, deps: []]
end`,
		"apps/core/lib/core/math.ex": `defmodule Core.Math do
  @external_resource "priv/table.txt"
  def add(a, b), do: a + b
end`,
		"apps/core/priv/table.txt": "1,2,3\n",
		"apps/core/lib/core/printable.ex": `defprotocol Core.Printable do
  def fmt(v)
end`,
		"apps/core/lib/core/user.ex": `defmodule Core.User do
  defstruct [:name]
end`,
		"apps/core/lib/core/printable_user.ex": `defimpl Core.Printable, for: Core.User do
  def fmt(u), do: u.name
end`,
		"apps/core/test/test_helper.exs":    `ExUnit.start()`,
		"apps/core/test/support/factory.ex": `defmodule Core.Factory do end`,
		"apps/core/test/math_test.exs":      `defmodule Core.MathTest do use ExUnit.Case; alias Core.Math; test "add" do assert Math.add(1,2) == 3 end end`,
		"apps/core/test/printable_test.exs": `defmodule Core.PrintableTest do use ExUnit.Case; test "fmt" do Core.Printable.fmt(%Core.User{}) end end`,
		"apps/web/mix.exs": `defmodule Web.MixProject do
  use Mix.Project
  def project, do: [app: :web, deps: deps()]
  defp deps, do: [{:core, in_umbrella: true}]
end`,
		"apps/web/lib/web/page.ex": `defmodule Web.Page do
  alias Core.Math
  def render, do: Math.add(1, 2)
end`,
		"apps/web/test/page_test.exs": `defmodule Web.PageTest do use ExUnit.Case; test "r" do Web.Page.render() end end`,
		"apps/admin/mix.exs": `defmodule Admin.MixProject do
  use Mix.Project
  def project, do: [app: :admin, deps: []]
end`,
		"apps/admin/test/admin_test.exs": `defmodule AdminTest do use ExUnit.Case; test "ok" do assert true end end`,
		"assets/package.json":            `{"name":"assets"}`,
		"assets/src/app.js":              `export const a = 1`,
	})

	a, err := New().Analyze(context.Background(), tr, scancache.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Projects) != 4 {
		t.Fatalf("Projects = %+v, want 4", a.Projects)
	}
	hasEdge := func(from, to string, kind model.EdgeKind) bool {
		for _, e := range a.Edges {
			if e.From == from && e.To == to && e.Kind == kind {
				return true
			}
		}
		return false
	}
	wantEdges := []struct {
		from, to string
		kind     model.EdgeKind
	}{
		{"apps/core/test/math_test.exs", "apps/core/test/test_helper.exs", model.EdgeImplicit},
		{"apps/core/test/math_test.exs", "apps/core/test/support/factory.ex", model.EdgeImplicit},
		{"apps/core/test/math_test.exs", "apps/core/lib/core/math.ex", model.EdgeImport},
		{"apps/core/lib/core/math.ex", "apps/core/priv/table.txt", model.EdgeFixtureData},
		{"apps/core/test/printable_test.exs", "apps/core/lib/core/printable.ex", model.EdgeImport},
		{"apps/core/test/printable_test.exs", "apps/core/lib/core/printable_user.ex", model.EdgeImport},
		{"apps/core/test/printable_test.exs", "apps/core/lib/core/user.ex", model.EdgeImport},
		{"apps/web/lib/web/page.ex", "apps/core/lib/core/math.ex", model.EdgeImport},
		{"apps/web/test/page_test.exs", "apps/web/lib/web/page.ex", model.EdgeImport},
	}
	for _, w := range wantEdges {
		if !hasEdge(w.from, w.to, w.kind) {
			t.Errorf("missing edge %s -[%s]-> %s", w.from, w.kind, w.to)
		}
	}
	if _, claimed := a.Roles["assets/src/app.js"]; claimed {
		t.Error("expected foreign assets/src/app.js not to be claimed by Elixir")
	}
}

func TestOpaqueMixExsCreatesWholeUnit(t *testing.T) {
	tr := tree.NewMapTree(map[string]string{
		"mix.exs": `defmodule Opaque.MixProject do
  use Mix.Project
  def project, do: [app: :opaque, test_paths: compute_paths()]
end`,
		"test/a_test.exs": `defmodule ATest do use ExUnit.Case end`,
	})
	a, err := New().Analyze(context.Background(), tr, scancache.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Tests) != 1 || !a.Tests[0].Whole || a.Tests[0].ID != WholeUnitID(".") {
		t.Fatalf("Tests = %+v, want single Whole unit %q", a.Tests, WholeUnitID("."))
	}
}

func TestClassifyChangeManifestConfigLockAndHarmless(t *testing.T) {
	base := tree.NewMapTree(map[string]string{
		"mix.exs": `defmodule Root.MixProject do
  use Mix.Project
  def project, do: [apps_path: "apps"]
end`,
		"mix.lock":          `%{"jason": {:hex, :jason, "1.4.0"}}`,
		"config/config.exs": "import Config\nconfig :core, mode: :a\n",
		".formatter.exs":    `[inputs: ["mix.exs"]]`,
		"apps/core/mix.exs": `defmodule Core.MixProject do
  use Mix.Project
  def project, do: [app: :core, deps: []]
end`,
		"apps/web/mix.exs": `defmodule Web.MixProject do
  use Mix.Project
  def project, do: [app: :web, deps: [{:core, in_umbrella: true}]]
end`,
		"apps/admin/mix.exs": `defmodule Admin.MixProject do
  use Mix.Project
  def project, do: [app: :admin, deps: []]
end`,
	})
	commentOnly := tree.NewMapTree(map[string]string{
		"mix.exs": `# comment only
defmodule Root.MixProject do
  use Mix.Project
  # inline
  def project, do: [apps_path: "apps"]
end`,
		"mix.lock":          `%{"jason": {:hex, :jason, "1.4.1"}}`,
		"config/config.exs": "import Config\nconfig :core, mode: :b\n",
		".formatter.exs":    `[inputs: ["mix.exs", "lib/**/*.ex"]]`,
		"apps/core/mix.exs": `defmodule Core.MixProject do
  use Mix.Project
  def project, do: [app: :core, version: "0.2.0", deps: []]
end`,
		"apps/web/mix.exs": `defmodule Web.MixProject do
  use Mix.Project
  def project, do: [app: :web, deps: [{:core, in_umbrella: true}]]
end`,
		"apps/admin/mix.exs": `defmodule Admin.MixProject do
  use Mix.Project
  def project, do: [app: :admin, deps: []]
end`,
	})

	eco := New()

	// Harmless comment-only edit on root mix.exs
	if ws, ok := eco.ClassifyChange("mix.exs", base, commentOnly, nil); !ok || len(ws) != 0 {
		t.Fatalf("comment-only mix.exs = (%+v, %v), want (nil, true)", ws, ok)
	}
	// Harmless .formatter.exs edit
	if ws, ok := eco.ClassifyChange(".formatter.exs", base, commentOnly, nil); !ok || len(ws) != 0 {
		t.Fatalf(".formatter.exs = (%+v, %v), want (nil, true)", ws, ok)
	}
	// Semantic edit on apps/core/mix.exs → widens apps/core + consumer apps/web, NOT apps/admin
	ws, ok := eco.ClassifyChange("apps/core/mix.exs", base, commentOnly, nil)
	if !ok {
		t.Fatal("expected apps/core/mix.exs claimed")
	}
	var scopes []string
	for _, w := range ws {
		if w.Eco != Name || !w.Exact || w.Reason != model.ReasonManifestChanged {
			t.Errorf("unexpected widening: %+v", w)
		}
		scopes = append(scopes, w.Scope)
	}
	if !slices.Equal(scopes, []string{"apps/core", "apps/web"}) {
		t.Fatalf("apps/core/mix.exs scopes = %v, want [apps/core apps/web]", scopes)
	}
	// Root mix.lock → widens root + all 3 umbrella children with Eco="elixir"
	ws, ok = eco.ClassifyChange("mix.lock", base, commentOnly, nil)
	if !ok || len(ws) != 4 {
		t.Fatalf("mix.lock widenings = (%+v, %v), want 4", ws, ok)
	}
	for _, w := range ws {
		if w.Eco != Name || w.Reason != model.ReasonLockChanged {
			t.Errorf("unexpected lock widening: %+v", w)
		}
	}
	// Root config/config.exs → widens root + all 3 umbrella children with ReasonTestConfig
	ws, ok = eco.ClassifyChange("config/config.exs", base, commentOnly, nil)
	if !ok || len(ws) != 4 {
		t.Fatalf("config/config.exs widenings = (%+v, %v), want 4", ws, ok)
	}
	for _, w := range ws {
		if w.Eco != Name || w.Reason != model.ReasonTestConfig {
			t.Errorf("unexpected config widening: %+v", w)
		}
	}
}

func TestComputedDepsMakesMixExsOpaque(t *testing.T) {
	opaqueCases := map[string]string{
		"module call": `defmodule A.MixProject do
  use Mix.Project
  def project, do: [app: :a, deps: SharedDeps.list()]
end`,
		"module attr": `defmodule A.MixProject do
  use Mix.Project
  @deps [{:core, in_umbrella: true}]
  def project, do: [app: :a, deps: @deps]
end`,
		"unknown concat": `defmodule A.MixProject do
  use Mix.Project
  def project, do: [app: :a, deps: deps()]
  defp deps do
    [{:jason, "~> 1.4"}] ++ ExtraDeps.more()
  end
end`,
		"missing local helper": `defmodule A.MixProject do
  use Mix.Project
  def project, do: [app: :a, deps: deps()]
  defp deps, do: [{:jason, "~> 1.4"}] ++ undefined_helper()
end`,
		"version helper returning options": `defmodule A.MixProject do
  use Mix.Project
  def project, do: [app: :a, deps: [{:core, core_opts()}]]
  defp core_opts, do: [path: "../core"]
end`,
		"version helper with a computed clause": `defmodule A.MixProject do
  use Mix.Project
  def project, do: [app: :a, deps: [{:jason, jason_version()}]]
  if System.get_env("OLD") do
    defp jason_version, do: "~> 1.0"
  else
    defp jason_version, do: System.get_env("JASON_REQ")
  end
end`,
		"undefined version helper": `defmodule A.MixProject do
  use Mix.Project
  def project, do: [app: :a, deps: [{:jason, jason_version()}]]
end`,
	}
	for name, mixSrc := range opaqueCases {
		t.Run(name, func(t *testing.T) {
			tr := tree.NewMapTree(map[string]string{
				"mix.exs":         mixSrc,
				"test/a_test.exs": `defmodule ATest do use ExUnit.Case end`,
			})
			a, err := New().Analyze(context.Background(), tr, scancache.New())
			if err != nil {
				t.Fatal(err)
			}
			if len(a.Tests) != 1 || !a.Tests[0].Whole || a.Tests[0].ID != WholeUnitID(".") {
				t.Fatalf("expected opaque Whole unit, got %+v", a.Tests)
			}
		})
	}

	// Valid static local helper `++` concatenation must NOT be opaque.
	trStatic := tree.NewMapTree(map[string]string{
		"mix.exs": `defmodule A.MixProject do
  use Mix.Project
  def project, do: [app: :a, deps: deps()]
  defp deps do
    [{:jason, "~> 1.4"}] ++ dev_deps()
  end
  defp dev_deps, do: [{:credo, "~> 1.7"}]
end`,
		"test/a_test.exs": `defmodule ATest do use ExUnit.Case end`,
	})
	a, err := New().Analyze(context.Background(), trStatic, scancache.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Tests) != 1 || a.Tests[0].Whole || a.Tests[0].ID != "test/a_test.exs" {
		t.Fatalf("expected selective unit for static helper concat, got %+v", a.Tests)
	}

	// plug: a version requirement chosen at compile time by a local helper whose clauses are all plain strings.
	trVersion := tree.NewMapTree(map[string]string{
		"mix.exs": `defmodule A.MixProject do
  use Mix.Project
  def project, do: [app: :a, deps: deps()]
  def deps do
    [
      {:plug_crypto, plug_crypto_version()},
      {:telemetry, "~> 1.0"},
      {:ex_doc, "~> 0.21", only: :docs}
    ]
  end

  if System.get_env("PLUG_CRYPTO_2_0", "true") == "true" do
    defp plug_crypto_version, do: "~> 1.2 or ~> 2.0"
  else
    defp plug_crypto_version do
      "~> 1.2"
    end
  end
end`,
		"test/a_test.exs": `defmodule ATest do use ExUnit.Case end`,
	})
	a, err = New().Analyze(context.Background(), trVersion, scancache.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Tests) != 1 || a.Tests[0].Whole || a.Tests[0].ID != "test/a_test.exs" {
		t.Fatalf("expected selective unit for a string version helper, got %+v", a.Tests)
	}
}

func TestNonTestElixircPathsAndUnresolvedRepoRefs(t *testing.T) {
	tr := tree.NewMapTree(map[string]string{
		"mix.exs": `defmodule Demo.MixProject do
  use Mix.Project
  def project, do: [app: :demo, elixirc_paths: elixirc_paths(Mix.env()), deps: [{:jason, "~> 1.4"}]]
  defp elixirc_paths(:test), do: ["lib", "support"]
  defp elixirc_paths(_), do: ["lib"]
end`,
		"support/helper.ex": `defmodule Demo.SupportHelper do def ok, do: :ok end`,
		"lib/core/math.ex":  `defmodule Demo.Core.Math do def add(a, b), do: a + b end`,
		"lib/caller.ex": `defmodule Demo.Caller do
  alias Demo.Core
  def a, do: Core.Math.add(1, 2)
  def b, do: Demo.GeneratedByMacro.run()
  def c, do: Jason.encode!(%{})
end`,
		"test/a_test.exs": `defmodule ATest do use ExUnit.Case; test "a", do: Demo.Caller.a() end`,
	})
	a, err := New().Analyze(context.Background(), tr, scancache.New())
	if err != nil {
		t.Fatal(err)
	}
	hasEdge := false
	for _, e := range a.Edges {
		if e.From == "test/a_test.exs" && e.To == "support/helper.ex" && e.Kind == model.EdgeImplicit {
			hasEdge = true
		}
	}
	if !hasEdge {
		t.Fatalf("expected EdgeImplicit test/a_test.exs -> support/helper.ex from elixirc_paths(:test); edges=%+v", a.Edges)
	}
	sawMacroGen := false
	for _, u := range a.Unresolved {
		if u.Spec == "Demo.Core" {
			t.Errorf("prefix alias Demo.Core should not emit unresolved: %+v", u)
		}
		if u.Spec == "Jason" {
			t.Errorf("external dep Jason should not emit unresolved: %+v", u)
		}
		if u.Spec == "Demo.GeneratedByMacro" && u.Class == model.UnresolvedUnknown {
			sawMacroGen = true
		}
	}
	if !sawMacroGen {
		t.Fatalf("expected UnresolvedUnknown for Demo.GeneratedByMacro in %+v", a.Unresolved)
	}
}
