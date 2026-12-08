package bgraph

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/model"
)

// buildFakeElixirToolchain compiles tiny cross-platform Go fake `elixir` and `mix` binaries in one directory
// implementing `--version`, batched `Code.string_to_quoted/2` parse check (`-e ... -- ...`), `mix compile`, and
// `mix run --no-compile --no-start <collector> -- <relFile>` for deterministic CI testing without OTP installed.
func buildFakeElixirToolchain(t *testing.T) (elixirBin, mixBin string) {
	t.Helper()
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not on PATH")
	}
	dir := t.TempDir()
	src := `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func logCall(line string) {
	p := os.Getenv("BGRAPH_FAKE_EX_LOG")
	if p == "" {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line + "\n")
}

func extractDefSpans(src string) []string {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		tr := strings.TrimSpace(lines[i])
		if !(strings.HasPrefix(tr, "def ") || strings.HasPrefix(tr, "defp ")) {
			continue
		}
		if strings.Contains(tr, ", do:") {
			out = append(out, fmt.Sprintf("%d-%d", i+1, i+1))
			continue
		}
		if strings.HasSuffix(tr, " do") {
			depth := 1
			for j := i + 1; j < len(lines); j++ {
				t2 := strings.TrimSpace(lines[j])
				if strings.HasSuffix(t2, " do") {
					depth++
				} else if t2 == "end" {
					depth--
					if depth == 0 {
						out = append(out, fmt.Sprintf("%d-%d", i+1, j+1))
						break
					}
				}
			}
		}
	}
	return out
}

func main() {
	exeName := strings.ToLower(filepath.Base(os.Args[0]))
	args := os.Args[1:]

	// elixir CLI protocol
	if strings.Contains(exeName, "elixir") {
		if len(args) >= 1 && args[0] == "--version" {
			fmt.Println("Erlang/OTP 27 [erts-15.1] [source] [64-bit]")
			fmt.Println()
			fmt.Println("Elixir 1.17.3 (compiled with Erlang/OTP 27)")
			return
		}
		if len(args) >= 3 && args[0] == "-e" {
			idx := -1
			for i, a := range args {
				if a == "--" {
					idx = i + 1
					break
				}
			}
			if idx < 0 {
				os.Exit(2)
			}
			rest := args[idx:]
			for i := 0; i+2 < len(rest); i += 3 {
				name, bPath, hPath := rest[i], rest[i+1], rest[i+2]
				bb, _ := os.ReadFile(bPath)
				hb, _ := os.ReadFile(hPath)
				if strings.Contains(string(hb), "SYNTAX_ERROR_SENTINEL") {
					fmt.Printf("ERR %s: does not parse at the head (syntax error before: SYNTAX_ERROR_SENTINEL)\n", name)
					continue
				}
				bs := strings.Join(extractDefSpans(string(bb)), ",")
				hs := strings.Join(extractDefSpans(string(hb)), ",")
				fmt.Printf("OK %s|%s|%s\n", name, bs, hs)
			}
			return
		}
		os.Exit(2)
	}

	// mix CLI protocol
	if len(args) >= 1 && args[0] == "compile" {
		return
	}
	if len(args) >= 1 && args[0] == "run" {
		outPath := os.Getenv("BGRAPH_EX_OUT")
		root := os.Getenv("BGRAPH_EX_ROOT")
		testRel := filepath.ToSlash(os.Getenv("BGRAPH_EX_TEST_FILE"))
		nonce := os.Getenv("BGRAPH_EX_NONCE")
		collector := os.Getenv("BGRAPH_EX_COLLECTOR")
		if strings.Contains(testRel, "slow") && os.Getenv("BGRAPH_FAKE_EX_SLOW") == "1" {
			time.Sleep(15 * time.Second)
		}
		logCall(testRel)

		mathAbs := filepath.Join(root, "lib", "math.ex")
		testAbs := filepath.Join(root, filepath.FromSlash(testRel))
		lineCov := map[string][][]int{
			testAbs: {{4, 1}},
		}
		loaded := []string{testAbs}
		var ports []string

		switch {
		case strings.Contains(testRel, "add_test.exs"):
			loaded = append(loaded, mathAbs)
			lineCov[mathAbs] = [][]int{{3, 1}, {7, 0}}
		case strings.Contains(testRel, "mul_test.exs"):
			loaded = append(loaded, mathAbs)
			lineCov[mathAbs] = [][]int{{3, 0}, {7, 1}}
		case strings.Contains(testRel, "port_test.exs"):
			loaded = append(loaded, mathAbs)
			lineCov[mathAbs] = [][]int{{3, 1}, {7, 0}}
			ports = []string{"/bin/sh"}
		case strings.Contains(testRel, "taint_test.exs"):
			loaded = append(loaded, mathAbs)
			lineCov[mathAbs] = [][]int{{3, 1}, {7, 0}}
		case strings.Contains(testRel, "io_test.exs"):
			// Pure File.read! test; audited by auditElixirSource -> incomplete.
		case strings.Contains(testRel, "compile_attr_test.exs"):
			// Compile-time @limit App.Helper.default_limit() baked into Consumer.beam:
			// runtime :cover records 0 hits on helper.ex, so auditElixirSource must mark incomplete!
			helperAbs := filepath.Join(root, "lib", "helper.ex")
			consumerAbs := filepath.Join(root, "lib", "consumer.ex")
			loaded = append(loaded, consumerAbs, helperAbs)
			lineCov[consumerAbs] = [][]int{{4, 1}}
			lineCov[helperAbs] = [][]int{{3, 0}}
		}

		rep := map[string]any{
			"collector":      collector,
			"nonce":          nonce,
			"passed":         true,
			"tests_ran":      1,
			"tests_failed":   0,
			"tests_skipped":  0,
			"ports_opened":   ports,
			"loaded_sources": loaded,
			"line_cov":       lineCov,
		}
		b, _ := json.Marshal(rep)
		_ = os.MkdirAll(filepath.Dir(outPath), 0o755)
		_ = os.WriteFile(outPath, b, 0o644)
		return
	}
	os.Exit(2)
}
`
	srcFile := filepath.Join(dir, "main.go")
	if err := os.WriteFile(srcFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	elixirBin = filepath.Join(dir, "elixir"+ext)
	mixBin = filepath.Join(dir, "mix"+ext)
	cmd := exec.Command(goExe, "build", "-o", elixirBin, srcFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake elixir: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(elixirBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mixBin, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	return elixirBin, mixBin
}

func TestRecordElixirHermeticEndToEnd(t *testing.T) {
	elixirBin, _ := buildFakeElixirToolchain(t)
	logFile := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("BGRAPH_FAKE_EX_LOG", logFile)

	mathSrc := "defmodule App.Math do\n  def add(a, b) do\n    a + b\n  end\n\n  def mul(a, b) do\n    a * b\n  end\nend\n"
	unusedSrc := "defmodule App.Unused do\n  def val do\n    7\n  end\nend\n"
	root := testRepo(t, map[string]string{
		"mix.exs": `defmodule App.MixProject do
  use Mix.Project
  def project do
    [app: :app, version: "0.1.0", deps: []]
  end
end
`,
		"mix.lock":             "%{}\n",
		"config/config.exs":    "import Config\n",
		"lib/math.ex":          mathSrc,
		"lib/unused.ex":        unusedSrc,
		"test/test_helper.exs": "ExUnit.start()\n",
		"test/add_test.exs":    "defmodule App.AddTest do\n  use ExUnit.Case\n  test \"add\" do\n    assert App.Math.add(1, 2) == 3\n  end\nend\n",
		"test/mul_test.exs":    "defmodule App.MulTest do\n  use ExUnit.Case\n  test \"mul\" do\n    assert App.Math.mul(2, 3) == 6\n  end\nend\n",
		"test/port_test.exs":   "defmodule App.PortTest do\n  use ExUnit.Case\n  test \"port\" do\n    assert App.Math.add(1, 1) == 2\n  end\nend\n",
		"test/taint_test.exs":  "defmodule App.TaintTest do\n  use ExUnit.Case\n  embed_templates \"../lib/math*\"\n  test \"taint\" do\n    assert App.Math.add(1, 1) == 2\n  end\nend\n",
		"test/io_test.exs":     "defmodule App.IOTest do\n  use ExUnit.Case\n  test \"io\" do\n    _ = File.read!(\"lib/unused.ex\")\n  end\nend\n",
	})

	state := t.TempDir()
	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Elixir: elixirBin})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1. Record all 5 Elixir test units: add_test + mul_test + taint_test complete (3), port_test + io_test incomplete (2).
	sum, err := ix.Record(ctx, RecordOptions{Eco: "elixir", Jobs: 2, Timeout: time.Minute})
	if err != nil {
		t.Fatalf("Record failed: %v", err)
	}
	if sum.Units != 5 || sum.Recorded != 5 || sum.Complete != 3 || sum.Incomplete != 2 || sum.Failed != 0 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	// Verify DynamicStatusOf("elixir") and Doctor().
	st, err := ix.DynamicStatusOf(ctx, "elixir")
	if err != nil {
		t.Fatal(err)
	}
	if st.TestUnits != 5 || st.Records != 5 || st.CurrentEnv != 5 || st.Usable != 3 {
		t.Fatalf("unexpected DynamicStatusOf(elixir): %+v", st)
	}
	doc, err := ix.Doctor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var exDyn *DoctorDynamic
	for i := range doc.Dynamic {
		if doc.Dynamic[i].Eco == "elixir" {
			exDyn = &doc.Dynamic[i]
		}
	}
	if exDyn == nil || !exDyn.ProbeOK || !exDyn.RecordReady || exDyn.Usable != 3 {
		t.Fatalf("unexpected Doctor elixir entry: %+v", exDyn)
	}

	// 2. Edit def mul body: DynamicDefault (off by default!) keeps all statically selected tests;
	// DynamicOn narrows out add_test.exs while keeping mul_test.exs, port_test.exs (incomplete due to port trace),
	// AND taint_test.exs (complete record did NOT execute mul, but WalkTainted keeps it via non-plain EdgePattern!).
	if err := os.WriteFile(filepath.Join(root, "lib", "math.ex"), []byte(strings.Replace(mathSrc, "a * b", "a * b + 1", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	defSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicDefault})
	if err != nil {
		t.Fatal(err)
	}
	if len(defSel.Narrowed) != 0 || !slices.Equal(selectedUnits(defSel), []string{"test/add_test.exs", "test/mul_test.exs", "test/port_test.exs", "test/taint_test.exs"}) {
		t.Fatalf("default (off) must not narrow: kept=%v narrowed=%v", selectedUnits(defSel), narrowedUnits(defSel))
	}
	dynSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selectedUnits(dynSel), []string{"test/mul_test.exs", "test/port_test.exs", "test/taint_test.exs"}) ||
		!slices.Equal(narrowedUnits(dynSel), []string{"test/add_test.exs"}) {
		t.Fatalf("mul() edit: kept=%v narrowed=%v warnings=%+v", selectedUnits(dynSel), narrowedUnits(dynSel), dynSel.Warnings)
	}
	taintKept := false
	for _, st := range dynSel.Tests {
		if st.Unit == "test/taint_test.exs" && strings.Contains(st.Dynamic, "non-code dependency") {
			taintKept = true
		}
	}
	if !taintKept {
		t.Fatalf("expected WalkTainted non-code dependency reason on taint_test.exs, got %+v", dynSel.Tests)
	}

	// 3. ParseCheck refusal on syntax error in uncalled mul() body.
	if err := os.WriteFile(filepath.Join(root, "lib", "math.ex"), []byte(strings.Replace(mathSrc, "a * b", "SYNTAX_ERROR_SENTINEL", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	badSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if len(badSel.Narrowed) != 0 || !slices.Equal(selectedUnits(badSel), []string{"test/add_test.exs", "test/mul_test.exs", "test/port_test.exs", "test/taint_test.exs"}) {
		t.Fatalf("syntax error must refuse narrowing: kept=%v narrowed=%v", selectedUnits(badSel), narrowedUnits(badSel))
	}
	if !slices.ContainsFunc(badSel.Warnings, func(w model.Widening) bool {
		return w.Reason == model.ReasonDynamicSkipped && strings.Contains(w.Detail, "does not parse at the head")
	}) {
		t.Fatalf("expected parse-error dynamic_skipped warning, got %+v", badSel.Warnings)
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "math.ex"), []byte(mathSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Edit unimported lib/unused.ex: File.read! test (io_test.exs) & port_test.exs stay kept (incomplete!),
	// while pure complete add_test.exs, mul_test.exs & taint_test.exs (not tainted by unused.ex) are narrowed out!
	if err := os.WriteFile(filepath.Join(root, "lib", "unused.ex"), []byte(strings.Replace(unusedSrc, "7", "8", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	ioSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(selectedUnits(ioSel), "test/io_test.exs") || !slices.Contains(selectedUnits(ioSel), "test/port_test.exs") {
		t.Fatalf("io_test and port_test must be kept: kept=%v narrowed=%v", selectedUnits(ioSel), narrowedUnits(ioSel))
	}
	if !slices.Equal(narrowedUnits(ioSel), []string{"test/add_test.exs", "test/mul_test.exs", "test/taint_test.exs"}) {
		t.Fatalf("pure tests should narrow: kept=%v narrowed=%v", selectedUnits(ioSel), narrowedUnits(ioSel))
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "unused.ex"), []byte(unusedSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. --resume reuses all 5 current records (0 invocations), then re-runs only stale units when lib/math.ex changes.
	_ = os.Remove(logFile)
	sum, err = ix.Record(ctx, RecordOptions{Eco: "elixir", Jobs: 2, Timeout: time.Minute, Resume: true})
	if err != nil || sum.Units != 0 || sum.Reused != 5 {
		t.Fatalf("current resume: err=%v sum=%+v", err, sum)
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "math.ex"), []byte(strings.Replace(mathSrc, "a + b", "a + b + 0", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err = ix.Record(ctx, RecordOptions{Eco: "elixir", Jobs: 2, Timeout: time.Minute, Resume: true, AllowDirty: true})
	if err != nil || sum.Units != 4 || sum.Reused != 1 {
		t.Fatalf("stale dep resume: err=%v sum=%+v", err, sum)
	}

	// 6. Cancel midway persists finished units before returning context.Canceled.
	t.Setenv("BGRAPH_FAKE_EX_SLOW", "1")
	slowRoot := testRepo(t, map[string]string{
		"mix.exs":            "defmodule App.MixProject do\n  use Mix.Project\n  def project, do: [app: :app, version: \"0.1.0\", deps: []]\nend\n",
		"lib/math.ex":        mathSrc,
		"test/add_test.exs":  "defmodule App.AddTest do\n  use ExUnit.Case\n  test \"a\", do: assert App.Math.add(1, 2) == 3\nend\n",
		"test/slow_test.exs": "defmodule App.SlowTest do\n  use ExUnit.Case\n  test \"s\", do: assert App.Math.mul(2, 3) == 6\nend\n",
	})
	slowState := t.TempDir()
	ixSlow, err := Open(ctx, slowRoot, Options{MemoryOnly: true, StateDir: slowState, Elixir: elixirBin})
	if err != nil {
		t.Fatal(err)
	}
	defer ixSlow.Close()
	cctx, cancel := context.WithCancel(ctx)
	sum, err = ixSlow.Record(cctx, RecordOptions{
		Eco: "elixir", Jobs: 1, Timeout: time.Minute,
		Progress: func(done, _ int, _ DynamicRecord, _ time.Duration, _ string) {
			if done == 1 {
				cancel()
			}
		},
	})
	if !errors.Is(err, context.Canceled) || sum.Recorded != 1 {
		t.Fatalf("cancel midway: err=%v sum=%+v", err, sum)
	}
	recs, _ := dynamic.Load(dynamic.StorePath(slowState, "elixir"))
	if len(recs) != 1 || recs[0].Unit != "test/add_test.exs" {
		t.Fatalf("expected 1 persisted record for add_test.exs, got %+v", recs)
	}
}

func TestRecordElixirCompileTimeAttrAndRunnerArgsFailClosed(t *testing.T) {
	elixirBin, _ := buildFakeElixirToolchain(t)
	helperSrc := "defmodule App.Helper do\n  def default_limit do\n    10\n  end\nend\n"
	consumerSrc := "defmodule App.Consumer do\n  @limit App.Helper.default_limit()\n  def ok?(x) do\n    x <= @limit\n  end\nend\n"
	root := testRepo(t, map[string]string{
		"mix.exs":                    "defmodule App.MixProject do\n  use Mix.Project\n  def project, do: [app: :app, version: \"0.1.0\", deps: []]\nend\n",
		"lib/helper.ex":              helperSrc,
		"lib/consumer.ex":            consumerSrc,
		"test/test_helper.exs":       "ExUnit.start()\n",
		"test/compile_attr_test.exs": "defmodule App.CompileAttrTest do\n  use ExUnit.Case\n  test \"limit\" do\n    assert not App.Consumer.ok?(15)\n  end\nend\n",
	})
	ctx := context.Background()

	// 1. Compile-time `@limit App.Helper.default_limit()` makes the record incomplete even when runtime :cover
	// reports 0 hits on helper.ex, so editing helper.ex 10 -> 20 MUST NOT narrow out compile_attr_test.exs!
	state := t.TempDir()
	ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Elixir: elixirBin})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	sum, err := ix.Record(ctx, RecordOptions{Eco: "elixir", Jobs: 1, Timeout: time.Minute})
	if err != nil {
		t.Fatalf("Record failed: %v", err)
	}
	if sum.Complete != 0 || sum.Incomplete != 1 {
		t.Fatalf("compile-time @attr call must yield Incomplete=1, got %+v", sum)
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "helper.ex"), []byte(strings.Replace(helperSrc, "10", "20", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	sel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selectedUnits(sel), []string{"test/compile_attr_test.exs"}) || len(sel.Narrowed) != 0 {
		t.Fatalf("compile-time @attr test must NOT be narrowed fail-open: kept=%v narrowed=%v", selectedUnits(sel), narrowedUnits(sel))
	}

	// 2. Unmodeled mix runner arg (`--stale`) must fail closed during Record, while `--include integration` is accepted.
	if err := os.WriteFile(filepath.Join(root, "lib", "helper.ex"), []byte(helperSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	ixBad, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: t.TempDir(), Elixir: elixirBin, RunnerArgs: map[string][]string{"mix": {"--stale"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ixBad.Close()
	badSum, err := ixBad.Record(ctx, RecordOptions{Eco: "elixir", Jobs: 1, Timeout: time.Minute})
	if err == nil && badSum.Failed == 0 && badSum.Complete > 0 {
		t.Fatalf("unmodeled --stale flag should fail closed, got err=%v sum=%+v", err, badSum)
	}
	ixOK, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: t.TempDir(), Elixir: elixirBin, RunnerArgs: map[string][]string{"mix": {"--include", "integration"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ixOK.Close()
	okSum, err := ixOK.Record(ctx, RecordOptions{Eco: "elixir", Jobs: 1, Timeout: time.Minute})
	if err != nil || okSum.Failed != 0 || okSum.Recorded != 1 {
		t.Fatalf("--include integration should be accepted cleanly: err=%v sum=%+v", err, okSum)
	}
}

// TestRecordSkipsUnrequestedElixir: Elixir picked by default (the repository has Elixir test files) with no usable
// elixir executable is skipped with a warning and the other ecosystems are recorded; requested, it fails Record,
// after the ecosystems recorded before it are stored.
func TestRecordSkipsUnrequestedElixir(t *testing.T) {
	if testing.Short() {
		t.Skip("records Go tests")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go")
	}
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	files := map[string]string{
		"go.mod":                "module example.com/m\n\ngo 1.21\n",
		"m/m.go":                "package m\n\n// One returns 1.\nfunc One() int { return 1 }\n",
		"m/m_test.go":           "package m\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif One() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
		"app/mix.exs":           "defmodule App.MixProject do\n  use Mix.Project\n  def project, do: [app: :app, version: \"0.1.0\", deps: []]\nend\n",
		"app/lib/one.ex":        "defmodule App.One do\n  def one, do: 1\nend\n",
		"app/test/one_test.exs": "defmodule App.OneTest do\n  use ExUnit.Case\n  test \"one\", do: assert App.One.one() == 1\nend\n",
	}
	ctx := context.Background()
	missing := filepath.Join(t.TempDir(), "no-elixir", "elixir")
	record := func(t *testing.T, files map[string]string) (RecordSummary, string, error) {
		root := testRepo(t, files)
		state := t.TempDir()
		ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Go: goExe, Elixir: missing})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()
		sum, err := ix.Record(ctx, RecordOptions{Jobs: 1, Timeout: 5 * time.Minute})
		return sum, state, err
	}

	t.Run("not requested", func(t *testing.T) {
		sum, state, err := record(t, files)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(sum.Ecos, []string{"go"}) || !slices.ContainsFunc(sum.Warnings, func(w string) bool { return strings.HasPrefix(w, "elixir skipped (not requested") }) {
			t.Fatalf("summary %+v", sum)
		}
		if recs, _ := dynamic.Load(dynamic.StorePath(state, "go")); len(recs) == 0 {
			t.Fatal("go records not stored")
		}
	})
	t.Run("requested", func(t *testing.T) {
		withCfg := map[string]string{"bgraph.toml": "[dynamic_layer]\necosystems = [\"go\", \"elixir\"]\n"}
		for k, v := range files {
			withCfg[k] = v
		}
		_, state, err := record(t, withCfg)
		if err == nil || !strings.Contains(err.Error(), "elixir") {
			t.Fatalf("err = %v, want the elixir failure", err)
		}
		if recs, _ := dynamic.Load(dynamic.StorePath(state, "go")); len(recs) == 0 {
			t.Fatal("go records (recorded before elixir failed) not stored")
		}
	})
}
