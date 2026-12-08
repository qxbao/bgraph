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

// buildFakeDartToolchain compiles a tiny cross-platform Go binary that implements both `dart` and `flutter` CLI protocols
// (--version, test --coverage=..., test --coverage --coverage-path=..., analyze --format=machine) for deterministic CI tests.
func buildFakeDartToolchain(t *testing.T) string {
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
	p := os.Getenv("BGRAPH_FAKE_DART_LOG")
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

func main() {
	args := os.Args[1:]
	isFlutter := os.Getenv("BGRAPH_FAKE_FLUTTER") == "1"
	for _, a := range args {
		if a == "--suppress-analytics" || strings.HasPrefix(a, "--coverage-path=") {
			isFlutter = true
		}
	}
	if len(args) >= 1 && args[0] == "--version" {
		if isFlutter {
			fmt.Println("Flutter 3.47.2 • channel stable")
			fmt.Println("Framework • revision abc123")
			fmt.Println("Engine • revision def456")
			fmt.Println("Tools • Dart 3.13.2")
			return
		}
		fmt.Println("Dart SDK version: 3.13.2 (stable) on \"linux_x64\"")
		return
	}
	if len(args) == 3 && args[0] == "run" && args[1] == "test" && args[2] == "--version" {
		fmt.Println("package:test 1.25.0") // the collector's prepare step
		return
	}
	if len(args) >= 1 && args[0] == "analyze" {
		// Fail if any analyzed file contains the sentinel "COMPILE_ERROR_SENTINEL".
		wd, _ := os.Getwd()
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "-") {
				continue
			}
			abs := a
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(wd, a)
			}
			b, err := os.ReadFile(abs)
			if err == nil && strings.Contains(string(b), "COMPILE_ERROR_SENTINEL") {
				fmt.Printf("ERROR|COMPILE_TIME_ERROR|UNDEFINED_IDENTIFIER|%s|6|10|22|Undefined name 'COMPILE_ERROR_SENTINEL'.\n", abs)
				os.Exit(3)
			}
		}
		return
	}
	if len(args) >= 1 && args[0] == "test" {
		var covDir, covPath, testRel string
		for i := 1; i < len(args); i++ {
			a := args[i]
			switch {
			case strings.HasPrefix(a, "--coverage="):
				covDir = strings.TrimPrefix(a, "--coverage=")
			case strings.HasPrefix(a, "--coverage-path="):
				covPath = strings.TrimPrefix(a, "--coverage-path=")
			case a == "--reporter":
				i++
			case strings.HasPrefix(a, "-"):
			default:
				testRel = filepath.ToSlash(a)
			}
		}
		if strings.Contains(testRel, "slow") && os.Getenv("BGRAPH_FAKE_DART_SLOW") == "1" {
			time.Sleep(15 * time.Second)
		}
		logCall(testRel)
		wd, _ := os.Getwd()
		testAbs := filepath.Join(wd, filepath.FromSlash(testRel))
		if isFlutter && covPath != "" {
			var lcov strings.Builder
			if strings.Contains(testRel, "alpha_test.dart") {
				lcov.WriteString("SF:lib/widget.dart\nDA:1,1\nDA:2,1\nDA:5,0\nDA:6,0\nend_of_record\n")
			} else {
				lcov.WriteString("SF:lib/widget.dart\nDA:1,0\nDA:2,0\nDA:5,1\nDA:6,1\nend_of_record\n")
			}
			_ = os.MkdirAll(filepath.Dir(covPath), 0o755)
			_ = os.WriteFile(covPath, []byte(lcov.String()), 0o644)
		} else if covDir != "" {
			covEntries := []map[string]any{
				{"source": "file:///" + strings.TrimPrefix(filepath.ToSlash(testAbs), "/"), "hits": []int{3, 1, 4, 1}},
			}
			switch {
			case strings.Contains(testRel, "add_test.dart"):
				covEntries = append(covEntries, map[string]any{"source": "package:app/math.dart", "hits": []int{1, 1, 2, 1, 5, 0, 6, 0}})
			case strings.Contains(testRel, "mul_test.dart"):
				covEntries = append(covEntries, map[string]any{"source": "package:app/math.dart", "hits": []int{1, 0, 2, 0, 5, 1, 6, 1}})
			}
			doc := map[string]any{"type": "CodeCoverage", "coverage": covEntries}
			b, _ := json.Marshal(doc)
			outFile := filepath.Join(covDir, filepath.FromSlash(testRel)+".vm.json")
			_ = os.MkdirAll(filepath.Dir(outFile), 0o755)
			_ = os.WriteFile(outFile, b, 0o644)
		}
		fmt.Printf("{\"type\":\"suite\",\"suite\":{\"id\":0,\"platform\":\"vm\",\"path\":%q}}\n", testRel)
		fmt.Println("{\"type\":\"testDone\",\"testID\":1,\"result\":\"success\",\"skipped\":false,\"hidden\":false}")
		fmt.Println("{\"type\":\"done\",\"success\":true}")
		return
	}
	os.Exit(2)
}
`
	srcFile := filepath.Join(dir, "main.go")
	if err := os.WriteFile(srcFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "fake-dart")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command(goExe, "build", "-o", bin, srcFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake dart: %v\n%s", err, out)
	}
	return bin
}

func writeDartPkgConfig(t *testing.T, dir, pkgName string) {
	t.Helper()
	toolDir := filepath.Join(dir, ".dart_tool")
	if err := os.MkdirAll(toolDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"configVersion":2,"packages":[{"name":"` + pkgName + `","rootUri":"../","packageUri":"lib/","languageVersion":"3.4"}]}`
	if err := os.WriteFile(filepath.Join(toolDir, "package_config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func selectedUnits(s Selection) []string {
	var out []string
	for _, x := range s.Tests {
		out = append(out, x.Unit)
	}
	slices.Sort(out)
	return out
}

func narrowedUnits(s Selection) []string {
	var out []string
	for _, x := range s.Narrowed {
		out = append(out, x.Unit)
	}
	slices.Sort(out)
	return out
}

func TestRecordDartHermeticEndToEnd(t *testing.T) {
	fake := buildFakeDartToolchain(t)
	logFile := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("BGRAPH_FAKE_DART_LOG", logFile)

	mathSrc := "int add(int a, int b) {\n  return a + b;\n}\n\nint mul(int a, int b) {\n  return a * b;\n}\n"
	unusedSrc := "int unusedFn() {\n  return 1;\n}\n"
	root := testRepo(t, map[string]string{
		".gitignore":            ".dart_tool/\n",
		"pubspec.yaml":          "name: app\nenvironment:\n  sdk: '>=3.0.0 <4.0.0'\ndev_dependencies:\n  test: any\n",
		"lib/math.dart":         mathSrc,
		"lib/unused.dart":       unusedSrc,
		"test/add_test.dart":    "import 'package:app/math.dart';\nimport 'package:test/test.dart';\nvoid main() {\n  add(1, 2);\n}\n",
		"test/mul_test.dart":    "import 'package:app/math.dart';\nimport 'package:test/test.dart';\nvoid main() {\n  mul(2, 3);\n}\n",
		"test/reader_test.dart": "import 'dart:io';\nimport 'package:test/test.dart';\nvoid main() {\n  final parts = ['lib', 'unused'];\n  File(parts.join(String.fromCharCode(47)) + '.dart');\n}\n",
	})
	writeDartPkgConfig(t, root, "app")
	state := t.TempDir()
	ctx := context.Background()

	ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Dart: fake})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1. Record all 3 units.
	sum, err := ix.Record(ctx, RecordOptions{Eco: "dart", Jobs: 2, Timeout: time.Minute})
	if err != nil {
		t.Fatalf("Record failed: %v", err)
	}
	if sum.Units != 3 || sum.Recorded != 3 || sum.Complete != 2 || sum.Incomplete != 1 || sum.Failed != 0 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	// Verify DynamicStatusOf("dart").
	st, err := ix.DynamicStatusOf(ctx, "dart")
	if err != nil {
		t.Fatal(err)
	}
	if st.TestUnits != 3 || st.Records != 3 || st.CurrentEnv != 3 || st.Usable != 2 {
		t.Fatalf("unexpected DynamicStatusOf: %+v", st)
	}

	// 2. Edit mul() body in lib/math.dart -> DynamicDefault keeps static selection (off by default);
	// DynamicOn narrows out add_test.dart while keeping mul_test.dart!
	if err := os.WriteFile(filepath.Join(root, "lib", "math.dart"), []byte(strings.Replace(mathSrc, "a * b", "a * b + 1", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	defSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicDefault})
	if err != nil {
		t.Fatal(err)
	}
	if len(defSel.Narrowed) != 0 || !slices.Equal(selectedUnits(defSel), []string{"test/add_test.dart", "test/mul_test.dart"}) {
		t.Fatalf("default (off) must not narrow: kept=%v narrowed=%v", selectedUnits(defSel), narrowedUnits(defSel))
	}
	dynSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selectedUnits(dynSel), []string{"test/mul_test.dart"}) || !slices.Equal(narrowedUnits(dynSel), []string{"test/add_test.dart"}) {
		t.Fatalf("mul() edit: kept=%v narrowed=%v warnings=%+v", selectedUnits(dynSel), narrowedUnits(dynSel), dynSel.Warnings)
	}

	// 3. Failure Mode 2 (compile error in uncalled body): CompileCheck refuses narrowing and keeps add_test.dart + mul_test.dart!
	if err := os.WriteFile(filepath.Join(root, "lib", "math.dart"), []byte(strings.Replace(mathSrc, "a * b", "COMPILE_ERROR_SENTINEL", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	badSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if len(badSel.Narrowed) != 0 || !slices.Equal(selectedUnits(badSel), []string{"test/add_test.dart", "test/mul_test.dart"}) {
		t.Fatalf("compile error must refuse narrowing: kept=%v narrowed=%v", selectedUnits(badSel), narrowedUnits(badSel))
	}
	if !slices.ContainsFunc(badSel.Warnings, func(w model.Widening) bool {
		return w.Reason == model.ReasonDynamicSkipped && strings.Contains(w.Detail, "does not compile at the head")
	}) {
		t.Fatalf("expected compile-error dynamic_skipped warning, got %+v", badSel.Warnings)
	}
	// Restore lib/math.dart.
	if err := os.WriteFile(filepath.Join(root, "lib", "math.dart"), []byte(mathSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Failure Mode 1 (dart:io text reader): edit lib/unused.dart -> reader_test.dart MUST be kept (incomplete due to dart:io),
	// while add_test.dart and mul_test.dart (complete records omitting lib/unused.dart) are narrowed out!
	if err := os.WriteFile(filepath.Join(root, "lib", "unused.dart"), []byte(strings.Replace(unusedSrc, "1", "2", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	ioSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selectedUnits(ioSel), []string{"test/reader_test.dart"}) {
		t.Fatalf("dart:io reader test must be kept: kept=%v narrowed=%v warnings=%+v", selectedUnits(ioSel), narrowedUnits(ioSel), ioSel.Warnings)
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "unused.dart"), []byte(unusedSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. --resume reuses all 3 current records (0 invocations) and re-runs only affected units when a dependency changes.
	_ = os.Remove(logFile)
	sum, err = ix.Record(ctx, RecordOptions{Eco: "dart", Jobs: 2, Timeout: time.Minute, Resume: true})
	if err != nil || sum.Units != 0 || sum.Reused != 3 {
		t.Fatalf("current resume: err=%v sum=%+v", err, sum)
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "math.dart"), []byte(strings.Replace(mathSrc, "a + b", "a + b + 0", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err = ix.Record(ctx, RecordOptions{Eco: "dart", Jobs: 2, Timeout: time.Minute, Resume: true, AllowDirty: true})
	if err != nil || sum.Units != 2 || sum.Reused != 1 {
		t.Fatalf("stale dep resume: err=%v sum=%+v", err, sum)
	}

	// 6. Cancel midway persists finished units before returning context.Canceled.
	if err := os.WriteFile(filepath.Join(root, "lib", "math.dart"), []byte(mathSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BGRAPH_FAKE_DART_SLOW", "1")
	slowRoot := testRepo(t, map[string]string{
		".gitignore":          ".dart_tool/\n",
		"pubspec.yaml":        "name: app\nenvironment:\n  sdk: '>=3.0.0 <4.0.0'\ndev_dependencies:\n  test: any\n",
		"lib/math.dart":       mathSrc,
		"test/add_test.dart":  "import 'package:app/math.dart';\nvoid main() {\n  add(1, 2);\n}\n",
		"test/slow_test.dart": "import 'package:app/math.dart';\nvoid main() {\n  mul(2, 3);\n}\n",
	})
	writeDartPkgConfig(t, slowRoot, "app")
	slowState := t.TempDir()
	ixSlow, err := Open(ctx, slowRoot, Options{MemoryOnly: true, StateDir: slowState, Dart: fake})
	if err != nil {
		t.Fatal(err)
	}
	defer ixSlow.Close()
	cctx, cancel := context.WithCancel(ctx)
	sum, err = ixSlow.Record(cctx, RecordOptions{
		Eco: "dart", Jobs: 1, Timeout: time.Minute,
		Progress: func(done, _ int, _ DynamicRecord, _ time.Duration, _ string) {
			if done == 1 {
				cancel()
			}
		},
	})
	if !errors.Is(err, context.Canceled) || sum.Recorded != 1 {
		t.Fatalf("cancel midway: err=%v sum=%+v", err, sum)
	}
	recs, _ := dynamic.Load(dynamic.StorePath(slowState, "dart"))
	if len(recs) != 1 || recs[0].Unit != "test/add_test.dart" {
		t.Fatalf("expected 1 persisted record for add_test.dart, got %+v", recs)
	}
}

func TestRecordFlutterHermetic(t *testing.T) {
	fake := buildFakeDartToolchain(t)
	// The compile check of a Flutter package uses the Dart SDK bundled with flutter: <flutter dir>/cache/dart-sdk/bin/dart.
	bundled := filepath.Join(filepath.Dir(fake), "cache", "dart-sdk", "bin", "dart")
	if runtime.GOOS == "windows" {
		bundled += ".exe"
	}
	if b, err := os.ReadFile(fake); err != nil {
		t.Fatal(err)
	} else if err := os.MkdirAll(filepath.Dir(bundled), 0o755); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(bundled, b, 0o755); err != nil {
		t.Fatal(err)
	}
	widgetSrc := "String titleA() {\n  return 'A';\n}\n\nString titleB() {\n  return 'B';\n}\n"
	helperSrc := "String helper() {\n  return 'H';\n}\n"
	root := testRepo(t, map[string]string{
		".gitignore":                     ".dart_tool/\n",
		"pubspec.yaml":                   "name: flapp\nenvironment:\n  sdk: '>=3.0.0 <4.0.0'\ndependencies:\n  flutter:\n    sdk: flutter\ndev_dependencies:\n  flutter_test:\n    sdk: flutter\n",
		"lib/widget.dart":                widgetSrc,
		"test/helpers.dart":              helperSrc,
		"test/alpha_test.dart":           "import 'package:flapp/widget.dart';\nimport 'helpers.dart';\nvoid main() {\n  titleA();\n  helper();\n}\n",
		"test/beta_test.dart":            "import 'package:flapp/widget.dart';\nvoid main() {\n  titleB();\n}\n",
		"integration_test/app_test.dart": "import 'package:flapp/widget.dart';\nvoid main() {\n  titleA();\n}\n",
	})
	writeDartPkgConfig(t, root, "flapp")
	state := t.TempDir()
	ctx := context.Background()

	ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Dart: fake, Flutter: fake})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	sum, err := ix.Record(ctx, RecordOptions{Eco: "dart", Jobs: 2, Timeout: time.Minute})
	if err != nil {
		t.Fatalf("Flutter Record failed: %v", err)
	}
	if sum.Units != 2 || sum.Complete != 2 || len(sum.Skipped) != 1 || !strings.Contains(sum.Skipped[0], "integration_test") {
		t.Fatalf("unexpected Flutter summary: %+v", sum)
	}

	// Edit titleB() in lib/widget.dart -> alpha_test.dart narrowed out, beta_test.dart + integration_test/app_test.dart kept!
	if err := os.WriteFile(filepath.Join(root, "lib", "widget.dart"), []byte(strings.Replace(widgetSrc, "'B'", "'B2'", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	sel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selectedUnits(sel), []string{"integration_test/app_test.dart", "test/beta_test.dart"}) ||
		!slices.Equal(narrowedUnits(sel), []string{"test/alpha_test.dart"}) {
		t.Fatalf("Flutter lib edit: kept=%v narrowed=%v warnings=%+v", selectedUnits(sel), narrowedUnits(sel), sel.Warnings)
	}

	// Restore lib/widget.dart and edit test/helpers.dart (omitted by Flutter LCOV!) -> alpha_test.dart MUST stay kept (fail-closed)!
	if err := os.WriteFile(filepath.Join(root, "lib", "widget.dart"), []byte(widgetSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "test", "helpers.dart"), []byte(strings.Replace(helperSrc, "'H'", "'H2'", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	sel, err = ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(selectedUnits(sel), "test/alpha_test.dart") {
		t.Fatalf("editing test/helpers.dart omitted by LCOV must keep alpha_test.dart: kept=%v narrowed=%v", selectedUnits(sel), narrowedUnits(sel))
	}
}

// TestRecordDartLive runs a real `dart pub get --offline`, `bgraph record --eco dart` (`dart test --coverage`), and
// `bgraph affected --dynamic` (including real `dart analyze --format=machine`) when `dart` and offline `package:test`
// are available on the machine; skips cleanly on CI runners without Dart.
func TestRecordDartLive(t *testing.T) {
	dartExe, err := exec.LookPath("dart")
	if err != nil {
		t.Skip("dart not on PATH")
	}
	mathSrc := "int add(int a, int b) {\n  return a + b;\n}\n\nint mul(int a, int b) {\n  return a * b;\n}\n"
	unusedSrc := "int hiddenValue() {\n  return 7;\n}\n"
	root := testRepo(t, map[string]string{
		".gitignore":      ".dart_tool/\npubspec.lock\n",
		"pubspec.yaml":    "name: live_pkg\nenvironment:\n  sdk: '>=3.0.0 <4.0.0'\ndev_dependencies:\n  test: any\n",
		"lib/math.dart":   mathSrc,
		"lib/unused.dart": unusedSrc,
		"test/add_test.dart": `import 'package:live_pkg/math.dart';
import 'package:test/test.dart';

void main() {
  test('add', () {
    expect(add(1, 2), 3);
  });
}
`,
		"test/mul_test.dart": `import 'package:live_pkg/math.dart';
import 'package:test/test.dart';

void main() {
  test('mul', () {
    expect(mul(2, 3), 6);
  });
}
`,
		"test/reader_test.dart": `import 'dart:io';
import 'package:test/test.dart';

void main() {
  test('reads unimported dart source as text via computed path', () {
    final sep = String.fromCharCode(47);
    final parts = ['lib', 'unused'];
    expect(File('${parts.join(sep)}.dart').readAsStringSync(), contains('return 7'));
  });
}
`,
	})
	pub := exec.Command(dartExe, "pub", "get", "--offline")
	pub.Dir = root
	if out, err := pub.CombinedOutput(); err != nil {
		t.Skipf("dart pub get --offline unavailable (likely no cached package:test): %v\n%s", err, out)
	}

	state := t.TempDir()
	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Dart: dartExe})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1. Real live recording via `dart test --coverage=... --reporter json`.
	sum, err := ix.Record(ctx, RecordOptions{Eco: "dart", Jobs: 2, Timeout: 2 * time.Minute})
	if err != nil {
		t.Fatalf("live Record failed: %v", err)
	}
	if sum.Units != 3 || sum.Complete != 2 || sum.Incomplete != 1 || sum.Failed != 0 {
		t.Fatalf("live Record summary = %+v, want Units=3 Complete=2 Incomplete=1 Failed=0", sum)
	}

	// 2. Edit mul() body -> add_test.dart narrowed out, mul_test.dart kept!
	if err := os.WriteFile(filepath.Join(root, "lib", "math.dart"), []byte(strings.Replace(mathSrc, "a * b", "a * b + 0", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	sel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selectedUnits(sel), []string{"test/mul_test.dart"}) || !slices.Equal(narrowedUnits(sel), []string{"test/add_test.dart"}) {
		t.Fatalf("live mul() edit: kept=%v narrowed=%v warnings=%+v", selectedUnits(sel), narrowedUnits(sel), sel.Warnings)
	}

	// 3. Failure Mode 2 live: syntax/type error in uncalled mul() body -> real `dart analyze` refuses narrowing!
	if err := os.WriteFile(filepath.Join(root, "lib", "math.dart"), []byte(strings.Replace(mathSrc, "a * b", "undefinedIdentifier", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	badSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if len(badSel.Narrowed) != 0 || !slices.Equal(selectedUnits(badSel), []string{"test/add_test.dart", "test/mul_test.dart"}) {
		t.Fatalf("live compile error must keep all importing tests: kept=%v narrowed=%v warnings=%+v", selectedUnits(badSel), narrowedUnits(badSel), badSel.Warnings)
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "math.dart"), []byte(mathSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Failure Mode 1 live: edit unimported lib/unused.dart -> reader_test.dart (uses dart:io) MUST be kept!
	if err := os.WriteFile(filepath.Join(root, "lib", "unused.dart"), []byte(strings.Replace(unusedSrc, "7", "8", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	ioSel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(selectedUnits(ioSel), "test/reader_test.dart") {
		t.Fatalf("live dart:io reader test must NEVER be dropped: kept=%v narrowed=%v", selectedUnits(ioSel), narrowedUnits(ioSel))
	}
	if !slices.Equal(narrowedUnits(ioSel), []string{"test/add_test.dart", "test/mul_test.dart"}) {
		t.Fatalf("pure Dart tests unaffected by unimported lib/unused.dart should narrow: kept=%v narrowed=%v", selectedUnits(ioSel), narrowedUnits(ioSel))
	}
}

func TestRecordDartTaintedFixtureEdgeKeptEndToEnd(t *testing.T) {
	fake := buildFakeDartToolchain(t)
	mathSrc := "int add(int a, int b) {\n  return a + b;\n}\n\nint mul(int a, int b) {\n  return a * b;\n}\n"
	root := testRepo(t, map[string]string{
		".gitignore":                  ".dart_tool/\n",
		"pubspec.yaml":                "name: app\nenvironment:\n  sdk: '>=3.0.0 <4.0.0'\ndev_dependencies:\n  test: any\n",
		"lib/math.dart":               mathSrc,
		"test/add_test.dart":          "import 'package:app/math.dart';\nimport 'package:test/test.dart';\nvoid main() {\n  add(1, 2);\n}\n",
		"test/mul_test.dart":          "import 'package:app/math.dart';\nimport 'package:test/test.dart';\nvoid main() {\n  mul(2, 3);\n}\n",
		"test/fixture_edge_test.dart": "import 'package:test/test.dart';\nvoid main() {\n  final p = 'lib/math.dart';\n  expect(p, isNotEmpty);\n}\n",
	})
	writeDartPkgConfig(t, root, "app")
	state := t.TempDir()
	ctx := context.Background()

	ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Dart: fake})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	sum, err := ix.Record(ctx, RecordOptions{Eco: "dart", Jobs: 2, Timeout: time.Minute})
	if err != nil {
		t.Fatalf("Record failed: %v", err)
	}
	if sum.Units != 3 || sum.Complete != 3 {
		t.Fatalf("expected all 3 records complete, got %+v", sum)
	}

	// Edit mul() body in lib/math.dart: add_test.dart narrows out, mul_test.dart stays, AND fixture_edge_test.dart
	// MUST stay because static graph reaches it via EdgeFixtureData (non-plain edge -> WalkTainted)!
	if err := os.WriteFile(filepath.Join(root, "lib", "math.dart"), []byte(strings.Replace(mathSrc, "a * b", "a * b + 1", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	sel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selectedUnits(sel), []string{"test/fixture_edge_test.dart", "test/mul_test.dart"}) ||
		!slices.Equal(narrowedUnits(sel), []string{"test/add_test.dart"}) {
		t.Fatalf("tainted fixture edge test must be kept: kept=%v narrowed=%v warnings=%+v", selectedUnits(sel), narrowedUnits(sel), sel.Warnings)
	}
}

// Per-file Dart reasons group under one histogram key each.
func TestReasonKeyGroupsDartReasons(t *testing.T) {
	for why, want := range map[string]string{
		"cannot read dependency lib/a.dart":                                      "cannot read dependency",
		"missing coverage report lcov.info: open x: no such file":                "missing coverage report",
		`malformed LCOV DA line: "DA:x"`:                                         "malformed LCOV",
		`malformed LCOV DA values: "DA:1,-1"`:                                    "malformed LCOV",
		"parse VM coverage JSON: unexpected end of JSON input":                   "parse VM coverage JSON",
		`malformed VM coverage hits for "package:a/a.dart": odd length 3`:        "malformed VM coverage",
		"reads sources or goldens through package:analyzer (unobserved): t.dart": "reads sources or goldens through package:",
		"coverage:ignore markers hide lines from coverage: lib/a.dart":           "coverage:ignore markers hide lines from coverage:",
		"prepare package app (dart run test --version): exit status 1: x":        "prepare package",
	} {
		if got := reasonKey(why); got != want {
			t.Errorf("reasonKey(%q) = %q, want %q", why, got, want)
		}
	}
}

// TestRecordSkipsUnrequestedDart: Dart picked by default (the repository has Dart test files) with no usable dart executable is
// skipped with a warning and the other ecosystems are recorded; requested, it fails Record, after the ecosystems recorded
// before it are stored.
func TestRecordSkipsUnrequestedDart(t *testing.T) {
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
		"go.mod":                 "module example.com/m\n\ngo 1.21\n",
		"m/m.go":                 "package m\n\n// One returns 1.\nfunc One() int { return 1 }\n",
		"m/m_test.go":            "package m\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif One() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
		"app/pubspec.yaml":       "name: app\nenvironment:\n  sdk: '>=3.0.0 <4.0.0'\ndev_dependencies:\n  test: any\n",
		"app/lib/one.dart":       "int one() {\n  return 1;\n}\n",
		"app/test/one_test.dart": "import 'package:app/one.dart';\nimport 'package:test/test.dart';\nvoid main() {\n  one();\n}\n",
	}
	ctx := context.Background()
	missing := filepath.Join(t.TempDir(), "no-dart", "dart")
	record := func(t *testing.T, files map[string]string) (RecordSummary, string, error) {
		root := testRepo(t, files)
		state := t.TempDir()
		ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Go: goExe, Dart: missing})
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
		if !slices.Equal(sum.Ecos, []string{"go"}) || !slices.ContainsFunc(sum.Warnings, func(w string) bool { return strings.HasPrefix(w, "dart skipped (not requested") }) {
			t.Fatalf("summary %+v", sum)
		}
		if recs, _ := dynamic.Load(dynamic.StorePath(state, "go")); len(recs) == 0 {
			t.Fatal("go records not stored")
		}
	})
	t.Run("requested", func(t *testing.T) {
		withCfg := map[string]string{"bgraph.toml": "[dynamic_layer]\necosystems = [\"go\", \"dart\"]\n"}
		for k, v := range files {
			withCfg[k] = v
		}
		_, state, err := record(t, withCfg)
		if err == nil || !strings.Contains(err.Error(), "dart") {
			t.Fatalf("err = %v, want the dart failure", err)
		}
		if recs, _ := dynamic.Load(dynamic.StorePath(state, "go")); len(recs) == 0 {
			t.Fatal("go records (recorded before dart failed) not stored")
		}
	})
}
