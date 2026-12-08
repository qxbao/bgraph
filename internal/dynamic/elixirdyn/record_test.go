package elixirdyn

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/tree"
)

func TestParseVersionOutputAndPortableFingerprint(t *testing.T) {
	raw := "Erlang/OTP 27 [erts-15.1.2] [source] [64-bit] [smp:12:12] [ds:12:12:10] [async-threads:1] [jit:ns]\n\nElixir 1.17.3 (compiled with Erlang/OTP 27)\n"
	exVer, otpVer := ParseVersionOutput(raw)
	if exVer != "1.17.3" || otpVer != "27 [erts-15.1.2]" {
		t.Fatalf("got elixir=%q otp=%q", exVer, otpVer)
	}

	files := map[string]string{
		"mix.exs":            "defmodule Root.MixProject do end\n",
		"mix.lock":           "%{\"jason\" => {:hex, :jason, \"1.4.0\"}}\n",
		"config/config.exs":  "import Config\n",
		"config/test.exs":    "import Config\nconfig :app, env: :test\n",
		"apps/core/mix.exs":  "defmodule Core.MixProject do end\n",
		"apps/core/lib/a.ex": "defmodule Core.A do end\n",
	}
	mt := tree.NewMapTree(files)

	// Two probes at completely different host executable paths MUST yield the exact same portable fingerprint!
	p1 := Probe{Exe: "/home/ci/.asdf/shims/elixir", ElixirVersion: exVer, OTPVersion: otpVer, OS: "linux", Arch: "amd64"}
	p2 := Probe{Exe: "/opt/homebrew/bin/elixir", ElixirVersion: exVer, OTPVersion: otpVer, OS: "linux", Arch: "amd64"}
	fp1, err := Fingerprint(p1, "apps/core", mt)
	if err != nil {
		t.Fatal(err)
	}
	fp2, err := Fingerprint(p2, "apps/core", mt)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 == "" || fp1 != fp2 {
		t.Fatalf("fingerprint leaked host path: fp1=%q fp2=%q", fp1, fp2)
	}

	// Verify EnvParts contains zero host paths and includes both umbrella root and child mix/config files.
	interp, partFiles, err := EnvParts(p1, "apps/core", mt)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range interp {
		if strings.Contains(l, "/home/") || strings.Contains(l, "asdf") {
			t.Errorf("host path leaked in interp: %q", l)
		}
	}
	for _, wantFile := range []string{"mix.exs", "mix.lock", "config/config.exs", "config/test.exs", "apps/core/mix.exs"} {
		if _, ok := partFiles[wantFile]; !ok {
			t.Errorf("missing %s in EnvParts files: %v", wantFile, partFiles)
		}
	}

	// Changing Elixir version, OTP version, mix.exs, mix.lock, or config/*.exs MUST change fingerprint.
	pDiffEx := p1
	pDiffEx.ElixirVersion = "1.18.0"
	fpDiffEx, _ := Fingerprint(pDiffEx, "apps/core", mt)
	if fpDiffEx == fp1 {
		t.Error("Elixir version change did not invalidate fingerprint")
	}

	pDiffOTP := p1
	pDiffOTP.OTPVersion = "28 [erts-16.0]"
	fpDiffOTP, _ := Fingerprint(pDiffOTP, "apps/core", mt)
	if fpDiffOTP == fp1 {
		t.Error("OTP version change did not invalidate fingerprint")
	}

	for _, changed := range []string{"mix.exs", "mix.lock", "config/test.exs", "apps/core/mix.exs"} {
		f2 := make(map[string]string, len(files))
		for k, v := range files {
			f2[k] = v
		}
		f2[changed] += "# changed\n"
		fpMod, err := Fingerprint(p1, "apps/core", tree.NewMapTree(f2))
		if err != nil {
			t.Fatal(err)
		}
		if fpMod == fp1 {
			t.Errorf("modifying %s did not invalidate fingerprint", changed)
		}
	}
}

func TestLineCovRoundTripAndMalformed(t *testing.T) {
	got := FormatLineCov(map[int]int{2: 1, 3: 2, 4: 1, 7: 0, 8: 0, 10: 1})
	if got != "2-4,10|7-8" {
		t.Fatalf("FormatLineCov = %q, want 2-4,10|7-8", got)
	}
	exec, unexec, ok := ParseLineCov(got)
	if !ok || !slices.Equal(exec, [][2]int{{2, 4}, {10, 10}}) || !slices.Equal(unexec, [][2]int{{7, 8}}) {
		t.Fatalf("ParseLineCov = %v, %v, %v", exec, unexec, ok)
	}
	for _, bad := range []string{"", "1-3", "a|b", "5-2|", "0|1"} {
		if _, _, ok := ParseLineCov(bad); ok {
			t.Errorf("accepted malformed LineCov %q", bad)
		}
	}
}

func TestRecordOfAndAuditElixirSource(t *testing.T) {
	// RepoRel resolves symlinks of the root but cannot for these files (they exist only in the map tree): start from the
	// resolved temp dir (macOS /var -> /private/var, Windows 8.3 short names).
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt := tree.NewMapTree(map[string]string{
		"lib/math.ex":        "defmodule Math do\n  def add(a, b), do: a + b\n  def mul(a, b), do: a * b\nend\n",
		"lib/helper.ex":      "defmodule Helper do\n  def ok, do: :ok\nend\n",
		"lib/custom_file.ex": "defmodule MyApp.File do\n  def read(x), do: x\nend\n",
		"lib/uses_custom.ex": "defmodule UsesCustom do\n  def run(x), do: MyApp.File.read(x)\nend\n",
		"lib/io_reader.ex":   "defmodule IOReader do\n  def read(p), do: File.read!(p)\nend\n",
		"lib/sys_runner.ex":  "defmodule SysRunner do\n  def run, do: System.cmd(\"echo\", [\"ok\"])\nend\n",
		"lib/port_runner.ex": "defmodule PortRunner do\n  def run, do: Port.open({:spawn, \"ls\"}, [])\nend\n",
		"lib/os_runner.ex":   "defmodule OsRunner do\n  def run, do: :os.cmd(~c\"id\")\nend\n",
		"lib/erl_file.ex":    "defmodule ErlFile do\n  def run(p), do: :file.read_file(p)\nend\n",
		"lib/code_eval.ex":   "defmodule CodeEval do\n  def run(s), do: Code.eval_string(s)\nend\n",
		"test/math_test.exs": "defmodule MathTest do\n  use ExUnit.Case\n  test \"add\" do\n    assert Math.add(1, 2) == 3\n  end\nend\n",
	})
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	u := Unit{ID: "test/math_test.exs", Project: ".", Runner: RunnerMix, StaticDeps: []string{"lib/math.ex", "lib/helper.ex"}}

	baseReport := func() *CollectorReport {
		return &CollectorReport{
			Collector:     CollectorID,
			Nonce:         "abc123",
			Passed:        true,
			TestsRan:      1,
			LoadedSources: []string{filepath.Join(root, "lib", "math.ex"), filepath.Join(root, "test", "math_test.exs")},
			LineCov: map[string][][]int{
				filepath.Join(root, "lib", "math.ex"):        {{2, 1}, {3, 0}},
				filepath.Join(root, "test", "math_test.exs"): {{4, 1}},
			},
		}
	}

	// Happy path: complete and passing; static dep lib/helper.ex included in Deps without LineCov (fail-closed).
	rec := RecordOf(Outcome{Unit: u.ID, Exit: 0, Nonce: "abc123", Report: baseReport()}, u, wt, root, "env1", "c0", now)
	if !rec.Complete || !rec.Pass {
		t.Fatalf("expected complete passing record, got %+v", rec)
	}
	if rec.LineCov["lib/math.ex"] != "2|3" {
		t.Errorf("LineCov = %v", rec.LineCov)
	}
	if _, ok := rec.Deps["lib/helper.ex"]; !ok {
		t.Errorf("missing fail-closed static dep lib/helper.ex in %v", rec.Deps)
	}
	if _, hasLC := rec.LineCov["lib/helper.ex"]; hasLC {
		t.Errorf("uncovered static dep should not have LineCov: %v", rec.LineCov)
	}

	// Fault-injection matrix: every defect marks record incomplete.
	defects := map[string]func(*Outcome){
		"timeout":            func(o *Outcome) { o.TimedOut = true },
		"collector mismatch": func(o *Outcome) { o.Report.Collector = "elixir-cover-0" },
		"nonce mismatch":     func(o *Outcome) { o.Report.Nonce = "wrong" },
		"another cover":      func(o *Outcome) { o.Report.AnotherCover = true },
		"ports opened":       func(o *Outcome) { o.Report.PortsOpened = []string{"sh"} },
		"zero tests ran":     func(o *Outcome) { o.Report.TestsRan = 0 },
		"test skipped":       func(o *Outcome) { o.Report.TestsSkipped = 1 },
		"unmapped module":    func(o *Outcome) { o.Report.UnmappedModules = []string{"Elixir.DynamicMod"} },
		"untracked file": func(o *Outcome) {
			o.Report.LoadedSources = append(o.Report.LoadedSources, filepath.Join(root, "lib", "untracked.ex"))
		},
		"missing canary": func(o *Outcome) {
			o.Report.LoadedSources = []string{filepath.Join(root, "lib", "math.ex")}
			delete(o.Report.LineCov, filepath.Join(root, "test", "math_test.exs"))
		},
		"missing report": func(o *Outcome) { o.Report = nil; o.ReportErr = "missing collector report" },
	}
	for name, mutate := range defects {
		t.Run(name, func(t *testing.T) {
			o := Outcome{Unit: u.ID, Exit: 0, Nonce: "abc123", Report: baseReport()}
			mutate(&o)
			r := RecordOf(o, u, wt, root, "env1", "c0", now)
			if r.Complete {
				t.Fatalf("defect %q produced Complete=true record: %+v", name, r)
			}
		})
	}

	// Unobserved I/O & aliasing/importing/applying checks (including Elixir.* prefix and multi-alias).
	for _, f := range []string{"lib/io_reader.ex", "lib/sys_runner.ex", "lib/port_runner.ex", "lib/os_runner.ex", "lib/erl_file.ex", "lib/code_eval.ex"} {
		src, _ := wt.Read(f)
		if reasons := auditElixirSource(f, src); len(reasons) == 0 {
			t.Errorf("auditElixirSource(%s) missed unobserved I/O", f)
		}
	}
	// Non-root alias `MyApp.File.read` must NOT falsely trigger `File` audit.
	if src, _ := wt.Read("lib/uses_custom.ex"); len(auditElixirSource("lib/uses_custom.ex", src)) != 0 {
		t.Errorf("MyApp.File falsely flagged as File I/O")
	}

	aliasBypassCases := map[string]string{
		"alias Elixir.File":       "defmodule A do\n  alias Elixir.File, as: F\n  def r(p), do: F.read!(p)\nend\n",
		"multi-alias Elixir.File": "defmodule A do\n  alias Elixir.{File, System}\n  def r(p), do: File.read!(p)\nend\n",
		"alias Code":              "defmodule A do\n  alias Code, as: C\n  def r(s), do: C.eval_string(s)\nend\n",
		"import Path":             "defmodule A do\n  import Path\n  def r(g), do: wildcard(g)\nend\n",
		"alias Application":       "defmodule A do\n  alias Application, as: App\n  def r(a), do: App.app_dir(a)\nend\n",
		"multi-alias Path/Code":   "defmodule A do\n  alias Elixir.{Path, Code}\n  def r(a), do: Path.join(a, \"b\")\nend\n",
		"apply Code":              "defmodule A do\n  def r(s), do: apply(Code, :eval_string, [s])\nend\n",
		"apply Elixir.File":       "defmodule A do\n  def r(p), do: apply(Elixir.File, :read!, [p])\nend\n",
		"apply :os":               "defmodule A do\n  def r(c), do: apply(:os, :cmd, [c])\nend\n",
	}
	for name, code := range aliasBypassCases {
		if reasons := auditElixirSource("lib/a.ex", []byte(code)); len(reasons) == 0 {
			t.Errorf("auditElixirSource missed %s bypass", name)
		}
	}

	// Safe Path.join, Application.get_env, Code.ensure_loaded?, literal @attr, @spec, defstruct literals must remain clean.
	safeCode := `defmodule App.Safe do
  @moduledoc "pure module"
  @limit 10
  @spec ok?(integer(), String.t()) :: boolean()
  defstruct [:id, limit: 10]
  def ok?(x, a) do
    _ = Path.join(a, "b")
    _ = Application.get_env(:app, :k)
    _ = Code.ensure_loaded?(App.Other)
    x <= @limit
  end
end
`
	if reasons := auditElixirSource("lib/safe.ex", []byte(safeCode)); len(reasons) != 0 {
		t.Errorf("safe Elixir module falsely flagged: %v", reasons)
	}

	// Compile-time cross-module calls outside def/defp (@limit Helper.default_limit(), :atom.fn(), defstruct computed) MUST be flagged!
	compileTimeCases := map[string]string{
		"@attr remote call":       "defmodule Consumer do\n  @limit Helper.default_limit()\n  def ok?(x), do: x <= @limit\nend\n",
		"@attr erlang call":       "defmodule Consumer do\n  @v :application.get_env(:app, :k)\n  def ok?, do: @v\nend\n",
		"defstruct computed call": "defmodule Consumer do\n  defstruct [limit: Helper.default_limit()]\n  def ok?, do: %__MODULE__{}\nend\n",
		"test module @attr call":  "defmodule ConsumerTest do\n  use ExUnit.Case\n  @limit Helper.default_limit()\n  test \"t\", do: assert @limit == 10\nend\n",
	}
	for name, code := range compileTimeCases {
		fn := "lib/consumer.ex"
		if strings.Contains(name, "test") {
			fn = "test/consumer_test.exs"
		}
		if reasons := auditElixirSource(fn, []byte(code)); len(reasons) == 0 {
			t.Errorf("auditElixirSource missed compile-time call in %s", name)
		}
	}
	// test/test_helper.exs top-level ExUnit.start() must remain clean.
	if reasons := auditElixirSource("test/test_helper.exs", []byte("ExUnit.start(exclude: [:integration])\n")); len(reasons) != 0 {
		t.Errorf("test_helper.exs falsely flagged: %v", reasons)
	}

	// Runner arg validation: allow modeled ExUnit tag filters + neutral flags, reject unmodeled/conflicting flags fail-closed.
	for _, okArgs := range [][]string{
		{"--include", "integration"},
		{"--exclude", "slow"},
		{"--only", "fast"},
		{"--include=integration:true", "--seed", "42", "--trace", "--no-color"},
	} {
		if err := validateArgs(okArgs); err != nil {
			t.Errorf("validateArgs(%v) unexpectedly failed: %v", okArgs, err)
		}
	}
	for _, badArgs := range [][]string{
		{"--cover"},
		{"--stale"},
		{"--failed"},
		{"--partitions", "2"},
		{"--include"},
		{"--trace=true"},
		{"--unknown-flag"},
	} {
		if err := validateArgs(badArgs); err == nil {
			t.Errorf("validateArgs(%v) should fail closed", badArgs)
		}
	}
	if !strings.Contains(string(collectScript), "OptionParser.parse") || !strings.Contains(string(collectScript), "ExUnit.configure") {
		t.Error("bgraph_ex_collect.exs must parse CLI tag filter args and call ExUnit.configure")
	}
}
