package dartdyn

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/tree"
)

func setupRecordFixture(t *testing.T, files map[string]string) (string, *PackageConfig, tree.Tree) {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tool := filepath.Join(root, ".dart_tool")
	if err := os.MkdirAll(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"configVersion":2,"packages":[{"name":"app","rootUri":"../","packageUri":"lib/","languageVersion":"3.4"}]}`
	if err := os.WriteFile(filepath.Join(tool, "package_config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	pc, err := LoadPackageConfig(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	return root, pc, tree.NewMapTree(files)
}

func TestRecordOfCompleteAndFaultInjection(t *testing.T) {
	baseFiles := map[string]string{
		"lib/math.dart":      "int add(int a, int b) {\n  return a + b;\n}\nint mul(int a, int b) {\n  return a * b;\n}\n",
		"test/add_test.dart": "import 'package:app/math.dart';\nvoid main() {\n  add(1, 2);\n}\n",
		"test/helpers.dart":  "int helper() {\n  return 42;\n}\n",
	}
	root, pc, wt := setupRecordFixture(t, baseFiles)
	now := time.Unix(1000, 0).UTC()
	goodReporter := ReporterSummary{
		Events: 4, Done: true, Success: true, Ran: 1, Passed: 1,
		Suites: []SuiteInfo{{ID: 0, Platform: "vm", Path: "test/add_test.dart"}},
	}
	testAbs := filepath.Join(root, "test", "add_test.dart")
	u := Unit{ID: "test/add_test.dart", Project: ".", Runner: RunnerDart, PkgConfig: pc}

	t.Run("complete VM JSON record", func(t *testing.T) {
		o := Outcome{
			Unit: u.ID, CoverageFormat: "vm-json", Reporter: goodReporter,
			Coverage: map[string]map[int]int{
				fileURI(testAbs):        {2: 1, 3: 1},
				"package:app/math.dart": {1: 1, 2: 1, 4: 0, 5: 0},
			},
		}
		r := RecordOf(o, u, wt, root, "env1", "deadbeef", now)
		if !r.Pass || !r.Complete || r.Incomplete != "" {
			t.Fatalf("want complete passing record, got %+v", r)
		}
		if r.LineCov["lib/math.dart"] != "1-2|4-5" || r.LineCov["test/add_test.dart"] != "2-3|" {
			t.Fatalf("LineCov = %+v", r.LineCov)
		}
		if r.Deps["lib/math.dart"] != wt.Key("lib/math.dart") || r.Deps["test/add_test.dart"] != wt.Key("test/add_test.dart") {
			t.Fatalf("Deps = %+v", r.Deps)
		}
	})

	t.Run("complete Flutter LCOV record keeps test helpers fail-closed without LineCov", func(t *testing.T) {
		fu := Unit{ID: "test/add_test.dart", Project: ".", Runner: RunnerFlutter, PkgConfig: pc, StaticDeps: []string{"lib/math.dart", "test/helpers.dart"}}
		o := Outcome{
			Unit: fu.ID, CoverageFormat: "lcov", Reporter: goodReporter,
			Coverage: map[string]map[int]int{
				filepath.Join(root, "lib", "math.dart"): {1: 1, 2: 1, 4: 0, 5: 0},
			},
		}
		r := RecordOf(o, fu, wt, root, "env1", "deadbeef", now)
		if !r.Pass || !r.Complete {
			t.Fatalf("want complete Flutter record, got %+v", r)
		}
		if r.Deps["test/helpers.dart"] == "" {
			t.Fatalf("expected test/helpers.dart in Deps: %+v", r.Deps)
		}
		if _, hasLC := r.LineCov["test/helpers.dart"]; hasLC {
			t.Fatalf("test/helpers.dart omitted by LCOV must NOT have LineCov: %+v", r.LineCov)
		}
	})

	// Fault-injection cases for every incomplete reason.
	incompleteSourceCases := []struct {
		name, src, want string
	}{
		{"dart:io import", "import 'dart:io';\nvoid main() {}\n", "dart:io"},
		{"escaped dart:io import", "import 'dart:%69o';\nvoid main() {}\n", "escaped import URI"},
		{"Process.run call", "void main() { Process.run('ls', []); }\n", "dart:io"},
		{"package:file import", "import 'package:file/local.dart';\nvoid main() {}\n", "dart:io"},
		{"dart:ffi import", "import 'dart:ffi';\nvoid main() {}\n", "dart:ffi"},
		{"package:ffi import", "import 'package:ffi/ffi.dart';\nvoid main() {}\n", "dart:ffi"},
		{"dart:isolate import", "import 'dart:isolate';\nvoid main() {}\n", "isolate"},
		{"spawnHybridCode", "void main() { spawnHybridCode('main() {}'); }\n", "isolate"},
		{"dart:mirrors import", "import 'dart:mirrors';\nvoid main() {}\n", "dart:mirrors"},
		{"Flutter rootBundle", "void main() { rootBundle.loadString('a.txt'); }\n", "Flutter assets"},
		{"Flutter matchesGoldenFile", "void main() { matchesGoldenFile('g.png'); }\n", "Flutter assets"},
		{"uncertain scan", "void main() { final s = 'unterminated;\n}\n", "uncertain scan"},
		{"package:analyzer import", "import 'package:analyzer/dart/analysis/utilities.dart';\nvoid main() {}\n", "reads sources or goldens through package:analyzer"},
		{"package:build_test import", "import 'package:build_test/build_test.dart';\nvoid main() {}\n", "package:build_test"},
		{"package:source_gen_test import", "import 'package:source_gen_test/source_gen_test.dart';\nvoid main() {}\n", "package:source_gen_test"},
		{"package:build import", "import 'package:build/build.dart';\nvoid main() {}\n", "package:build "},
		{"package:golden_toolkit import", "import 'package:golden_toolkit/golden_toolkit.dart';\nvoid main() {}\n", "package:golden_toolkit"},
		{"coverage:ignore marker", "void main() {\n  print(1); // coverage:ignore-line\n}\n", "coverage:ignore markers"},
	}
	for _, tc := range incompleteSourceCases {
		t.Run("incomplete source/"+tc.name, func(t *testing.T) {
			files := map[string]string{
				"lib/math.dart":      baseFiles["lib/math.dart"],
				"test/add_test.dart": tc.src,
			}
			rRoot, rPC, rWT := setupRecordFixture(t, files)
			ru := Unit{ID: "test/add_test.dart", Project: ".", Runner: RunnerDart, PkgConfig: rPC}
			o := Outcome{
				Unit: ru.ID, CoverageFormat: "vm-json", Reporter: goodReporter,
				Coverage: map[string]map[int]int{
					fileURI(filepath.Join(rRoot, "test", "add_test.dart")): {1: 1},
				},
			}
			r := RecordOf(o, ru, rWT, rRoot, "env1", "deadbeef", now)
			if r.Complete || !strings.Contains(r.Incomplete, tc.want) {
				t.Fatalf("got Complete=%v Incomplete=%q, want substring %q", r.Complete, r.Incomplete, tc.want)
			}
		})
	}

	t.Run("incomplete runtime/coverage faults", func(t *testing.T) {
		faults := []struct {
			name string
			o    Outcome
			want string
		}{
			{"timed out", Outcome{Unit: u.ID, TimedOut: true, CoverageFormat: "vm-json"}, "timed out"},
			{"runner error", Outcome{Unit: u.ID, Err: "spawn failed", CoverageFormat: "vm-json"}, "spawn failed"},
			{"missing canary", Outcome{Unit: u.ID, CoverageFormat: "vm-json", Reporter: goodReporter, Coverage: map[string]map[int]int{"package:app/math.dart": {1: 1}}}, "missing coverage canary"},
			{"non-VM platform", Outcome{Unit: u.ID, CoverageFormat: "vm-json", Reporter: ReporterSummary{Events: 2, Done: true, Success: true, Ran: 1, NonVMPlatforms: []string{"chrome"}}}, "non-VM test platform"},
			{"zero tests ran", Outcome{Unit: u.ID, CoverageFormat: "vm-json", Reporter: ReporterSummary{Events: 2, Done: true, Success: true, Ran: 0}}, "zero tests ran"},
			{"untracked repo file", Outcome{Unit: u.ID, CoverageFormat: "vm-json", Reporter: goodReporter, Coverage: map[string]map[int]int{
				fileURI(testAbs): {2: 1},
				fileURI(filepath.Join(root, "lib/gen.dart")): {1: 1},
			}}, "untracked repository file"},
		}
		for _, f := range faults {
			r := RecordOf(f.o, u, wt, root, "env1", "deadbeef", now)
			if r.Complete || !strings.Contains(r.Incomplete, f.want) {
				t.Errorf("%s: got Complete=%v Incomplete=%q, want %q", f.name, r.Complete, r.Incomplete, f.want)
			}
		}
	})
}

func TestRecordOfExternalPackageTransitiveAudit(t *testing.T) {
	// Put simulated external pub packages in a sibling temp dir outside the repository root.
	pubCache := t.TempDir()
	writeExt := func(rel, content string) {
		p := filepath.Join(pubCache, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 1. External package whose transitive helper imports dart:io (like package:glob / package:analyzer).
	writeExt("glob/lib/glob.dart", "export 'src/reader.dart';\n")
	writeExt("glob/lib/src/reader.dart", "import 'dart:io';\nString readAll(String p) => File(p).readAsStringSync();\n")
	// 2. External package importing dart:ffi transitively (like package:sqlite3).
	writeExt("sqlite3/lib/sqlite3.dart", "import 'src/native.dart';\nint open() => nativeOpen();\n")
	writeExt("sqlite3/lib/src/native.dart", "import 'dart:ffi';\nint nativeOpen() => 0;\n")
	// 3. External package that is 100% pure Dart (relative part + dart:math only).
	writeExt("pure_math/lib/pure_math.dart", "import 'dart:math';\npart 'src/ops.dart';\nint square(int x) => x * x;\n")
	writeExt("pure_math/lib/src/ops.dart", "part of '../pure_math.dart';\nint cube(int x) => x * x * x;\n")
	// 4. The Flutter framework in the SDK layout (<sdk>/packages/flutter): defines rootBundle and imports dart:io, like the real one.
	writeExt("sdk/packages/flutter/lib/widgets.dart", "import 'dart:io';\nimport 'src/assets.dart';\nclass Widget {}\n")
	writeExt("sdk/packages/flutter/lib/src/assets.dart", "class AssetBundle {}\nfinal rootBundle = AssetBundle();\n")
	// 5. A pub package building on the framework (like package:provider).
	writeExt("uses_flutter/lib/uses_flutter.dart", "import 'package:flutter/widgets.dart';\nclass Provider extends Widget {}\n")
	// 6. A framework package name outside the SDK layout is audited like any other package.
	writeExt("flutter_localizations/lib/flutter_localizations.dart", "import 'dart:io';\nvoid load() {}\n")
	// 7. flutter_test in the SDK, the SDK's workspace lockfile and the leak_tracker packages in the pub cache: the pinned
	// versions are exempt, a leak_tracker_testing in another version than the SDK resolves is audited.
	writeExt("sdk/packages/flutter_test/lib/flutter_test.dart", "import 'dart:io';\nvoid testWidgets() {}\n")
	lockEntry := func(name, version string) string {
		return "  " + name + ":\n    dependency: \"direct main\"\n    description:\n      name: " + name +
			"\n      sha256: \"00\"\n      url: \"https://pub.dev\"\n    source: hosted\n    version: \"" + version + "\"\n"
	}
	writeExt("sdk/pubspec.lock", "# Generated by pub\npackages:\n"+lockEntry("leak_tracker", "11.0.2")+
		lockEntry("leak_tracker_flutter_testing", "3.0.10")+lockEntry("leak_tracker_testing", "3.0.2")+
		"sdks:\n  dart: \">=3.8.0 <4.0.0\"\n")
	writeExt("hosted/pub.dev/leak_tracker_flutter_testing-3.0.10/lib/leak_tracker_flutter_testing.dart",
		"export 'package:leak_tracker/leak_tracker.dart';\n")
	writeExt("hosted/pub.dev/leak_tracker-11.0.2/lib/leak_tracker.dart", "import 'dart:io';\nint rss() => ProcessInfo.currentRss;\n")
	writeExt("hosted/pub.dev/leak_tracker_testing-3.0.1/lib/leak_tracker_testing.dart",
		"import 'dart:io';\nint rss() => ProcessInfo.currentRss;\n")
	// 8. mockito from pub.dev: its platform dummies import dart:io and dart:isolate to build stub values (exempt); any other
	// file of the package doing so is audited.
	writeExt("hosted/pub.dev/mockito-5.4.6/lib/mockito.dart", "export 'src/dummies.dart';\n")
	writeExt("hosted/pub.dev/mockito-5.4.6/lib/src/dummies.dart",
		"import 'platform_dummies_js.dart'\n    if (dart.library.io) 'platform_dummies_vm.dart';\nObject dummy() => 0;\n")
	writeExt("hosted/pub.dev/mockito-5.4.6/lib/src/platform_dummies_js.dart", "final platformDummies = {};\n")
	writeExt("hosted/pub.dev/mockito-5.4.6/lib/src/platform_dummies_vm.dart",
		"import 'dart:io';\nimport 'dart:isolate';\nfinal platformDummies = {ProcessResult: () => ProcessResult(0, 0, '', '')};\n")
	writeExt("hosted/pub.dev/mockito-5.4.6/lib/src/io_helper.dart", "import 'dart:io';\nString read(String p) => File(p).readAsStringSync();\n")

	now := time.Unix(1000, 0).UTC()
	goodReporter := ReporterSummary{
		Events: 4, Done: true, Success: true, Ran: 1, Passed: 1,
		Suites: []SuiteInfo{{ID: 0, Platform: "vm", Path: "test/ext_test.dart"}},
	}

	runCase := func(t *testing.T, testSrc string) (bool, string) {
		t.Helper()
		files := map[string]string{
			"lib/math.dart":      "int add(int a, int b) {\n  return a + b;\n}\n",
			"test/ext_test.dart": testSrc,
		}
		root := t.TempDir()
		for rel, content := range files {
			p := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		tool := filepath.Join(root, ".dart_tool")
		if err := os.MkdirAll(tool, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := `{"configVersion":2,"packages":[` +
			`{"name":"app","rootUri":"../","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"glob","rootUri":"` + fileURI(filepath.Join(pubCache, "glob")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"sqlite3","rootUri":"` + fileURI(filepath.Join(pubCache, "sqlite3")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"pure_math","rootUri":"` + fileURI(filepath.Join(pubCache, "pure_math")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"flutter","rootUri":"` + fileURI(filepath.Join(pubCache, "sdk", "packages", "flutter")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"uses_flutter","rootUri":"` + fileURI(filepath.Join(pubCache, "uses_flutter")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"flutter_localizations","rootUri":"` + fileURI(filepath.Join(pubCache, "flutter_localizations")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"flutter_test","rootUri":"` + fileURI(filepath.Join(pubCache, "sdk", "packages", "flutter_test")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"leak_tracker","rootUri":"` + fileURI(filepath.Join(pubCache, "hosted", "pub.dev", "leak_tracker-11.0.2")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"leak_tracker_flutter_testing","rootUri":"` + fileURI(filepath.Join(pubCache, "hosted", "pub.dev", "leak_tracker_flutter_testing-3.0.10")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"leak_tracker_testing","rootUri":"` + fileURI(filepath.Join(pubCache, "hosted", "pub.dev", "leak_tracker_testing-3.0.1")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
			`{"name":"mockito","rootUri":"` + fileURI(filepath.Join(pubCache, "hosted", "pub.dev", "mockito-5.4.6")) + `","packageUri":"lib/","languageVersion":"3.4"}` +
			`]}`
		if err := os.WriteFile(filepath.Join(tool, "package_config.json"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		pc, err := LoadPackageConfig(root, ".")
		if err != nil {
			t.Fatal(err)
		}
		u := Unit{ID: "test/ext_test.dart", Project: ".", Runner: RunnerDart, PkgConfig: pc}
		o := Outcome{
			Unit: u.ID, CoverageFormat: "vm-json", Reporter: goodReporter,
			Coverage: map[string]map[int]int{
				fileURI(filepath.Join(root, "test", "ext_test.dart")): {1: 1, 2: 1},
			},
		}
		r := RecordOf(o, u, tree.NewMapTree(files), root, "env1", "deadbeef", now)
		return r.Complete, r.Incomplete
	}

	t.Run("Flutter framework in the SDK is not audited transitively", func(t *testing.T) {
		for _, src := range []string{
			"import 'package:flutter/widgets.dart';\nvoid main() {}\n",
			"import 'package:uses_flutter/uses_flutter.dart';\nvoid main() {}\n",
		} {
			if complete, inc := runCase(t, src); !complete {
				t.Errorf("%q: got Incomplete=%q, want a complete record", src, inc)
			}
		}
	})
	t.Run("repository code naming rootBundle still fails closed with the framework exempt", func(t *testing.T) {
		complete, inc := runCase(t, "import 'package:flutter/widgets.dart';\nvoid main() { rootBundle; }\n")
		if complete || !strings.Contains(inc, "Flutter assets") {
			t.Fatalf("got Complete=%v Incomplete=%q, want the Flutter assets reason", complete, inc)
		}
	})
	t.Run("leak_tracker in the version the Flutter SDK pins is not audited", func(t *testing.T) {
		src := "import 'package:flutter_test/flutter_test.dart';\n" +
			"import 'package:leak_tracker_flutter_testing/leak_tracker_flutter_testing.dart';\nvoid main() {}\n"
		if complete, inc := runCase(t, src); !complete {
			t.Fatalf("got Incomplete=%q, want a complete record", inc)
		}
	})
	t.Run("leak_tracker in another version than the SDK pins is audited", func(t *testing.T) {
		complete, inc := runCase(t, "import 'package:leak_tracker_testing/leak_tracker_testing.dart';\nvoid main() {}\n")
		if complete || !strings.Contains(inc, "dart:io") {
			t.Fatalf("got Complete=%v Incomplete=%q, want dart:io via package:leak_tracker_testing", complete, inc)
		}
	})
	t.Run("mockito's platform dummies are not audited", func(t *testing.T) {
		if complete, inc := runCase(t, "import 'package:mockito/mockito.dart';\nvoid main() {}\n"); !complete {
			t.Fatalf("got Incomplete=%q, want a complete record", inc)
		}
	})
	t.Run("another mockito file using dart:io is audited", func(t *testing.T) {
		complete, inc := runCase(t, "import 'package:mockito/src/io_helper.dart';\nvoid main() {}\n")
		if complete || !strings.Contains(inc, "dart:io") {
			t.Fatalf("got Complete=%v Incomplete=%q, want dart:io via package:mockito", complete, inc)
		}
	})
	t.Run("framework package name outside the SDK layout is audited", func(t *testing.T) {
		complete, inc := runCase(t, "import 'package:flutter_localizations/flutter_localizations.dart';\nvoid main() {}\n")
		if complete || !strings.Contains(inc, "dart:io") {
			t.Fatalf("got Complete=%v Incomplete=%q, want dart:io via package:flutter_localizations", complete, inc)
		}
	})
	t.Run("unlisted external pub package fails closed", func(t *testing.T) {
		complete, inc := runCase(t, "import 'package:unlisted_pkg/foo.dart';\nvoid main() {}\n")
		if complete || !strings.Contains(inc, "unverified external package unlisted_pkg") {
			t.Fatalf("got Complete=%v Incomplete=%q, want unverified external package unlisted_pkg", complete, inc)
		}
	})
	t.Run("transitive dart:io inside resolved external package fails closed", func(t *testing.T) {
		complete, inc := runCase(t, "import 'package:glob/glob.dart';\nvoid main() {}\n")
		if complete || !strings.Contains(inc, "dart:io") || !strings.Contains(inc, "package:glob") {
			t.Fatalf("got Complete=%v Incomplete=%q, want dart:io via package:glob", complete, inc)
		}
	})
	t.Run("transitive dart:ffi inside resolved external package fails closed", func(t *testing.T) {
		complete, inc := runCase(t, "import 'package:sqlite3/sqlite3.dart';\nvoid main() {}\n")
		if complete || !strings.Contains(inc, "dart:ffi") || !strings.Contains(inc, "package:sqlite3") {
			t.Fatalf("got Complete=%v Incomplete=%q, want dart:ffi via package:sqlite3", complete, inc)
		}
	})
	t.Run("provably pure external package passes audit", func(t *testing.T) {
		complete, inc := runCase(t, "import 'package:pure_math/pure_math.dart';\nimport 'package:test/test.dart';\nvoid main() {}\n")
		if !complete || inc != "" {
			t.Fatalf("got Complete=%v Incomplete=%q, want complete record for pure external package", complete, inc)
		}
	})
}

// Older Flutter SDKs (before the pub workspace) pin exact versions in packages/flutter_test/pubspec.yaml; a caret range pins
// nothing, and neither does a flutter_test outside the SDK layout.
func TestFlutterSDKPinsFromFlutterTestPubspec(t *testing.T) {
	load := func(t *testing.T, ftDir, pubspec string) *PackageConfig {
		t.Helper()
		base := t.TempDir()
		ft := filepath.Join(base, filepath.FromSlash(ftDir))
		if err := os.MkdirAll(ft, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ft, "pubspec.yaml"), []byte(pubspec), 0o644); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(base, "repo")
		if err := os.MkdirAll(filepath.Join(root, ".dart_tool"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := `{"configVersion":2,"packages":[{"name":"app","rootUri":"../","packageUri":"lib/"},` +
			`{"name":"flutter_test","rootUri":"` + fileURI(ft) + `","packageUri":"lib/"}]}`
		if err := os.WriteFile(filepath.Join(root, ".dart_tool", "package_config.json"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		pc, err := LoadPackageConfig(root, ".")
		if err != nil {
			t.Fatal(err)
		}
		return pc
	}
	pubspec := "name: flutter_test\ndependencies:\n  flutter:\n    sdk: flutter\n" +
		"  leak_tracker_flutter_testing: 3.0.9 # THIS LINE IS AUTOGENERATED\n  leak_tracker: ^10.0.8\n"
	if got := load(t, "flutter/packages/flutter_test", pubspec).sdkPins; len(got) != 1 || got["leak_tracker_flutter_testing"] != "3.0.9" {
		t.Errorf("SDK layout: pins %v, want only leak_tracker_flutter_testing 3.0.9", got)
	}
	if got := load(t, "vendor/flutter_test", pubspec).sdkPins; len(got) != 0 {
		t.Errorf("outside the SDK layout: pins %v, want none", got)
	}
}

// fileURI is the file: URI the Dart VM reports for the absolute path abs (file:///C:/x on Windows, file:///x elsewhere).
func fileURI(abs string) string {
	return "file:///" + strings.TrimPrefix(filepath.ToSlash(abs), "/")
}

// A package whose name only starts like a source-reading one is not flagged as a source-reading package.
func TestAuditDartSourcePackagePrefixes(t *testing.T) {
	pubCache := t.TempDir()
	for rel, content := range map[string]string{
		"build_config/lib/build_config.dart": "int one() => 1;\n",
		"analyzer_x/lib/a.dart":              "int two() => 2;\n",
	} {
		p := filepath.Join(pubCache, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	tool := filepath.Join(root, ".dart_tool")
	if err := os.MkdirAll(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"configVersion":2,"packages":[` +
		`{"name":"app","rootUri":"../","packageUri":"lib/","languageVersion":"3.4"},` +
		`{"name":"build_config","rootUri":"` + fileURI(filepath.Join(pubCache, "build_config")) + `","packageUri":"lib/","languageVersion":"3.4"},` +
		`{"name":"analyzer_x","rootUri":"` + fileURI(filepath.Join(pubCache, "analyzer_x")) + `","packageUri":"lib/","languageVersion":"3.4"}` +
		`]}`
	if err := os.WriteFile(filepath.Join(tool, "package_config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	pc, err := LoadPackageConfig(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{
		"import 'package:build_config/build_config.dart';\n",
		"import 'package:analyzer_x/a.dart';\n",
		"import 'package:app/build.dart';\n",
	} {
		if r, _ := auditDartSource("test/a_test.dart", []byte(src), root, pc, nil); len(r) != 0 {
			t.Errorf("%q: unexpected reasons %v", src, r)
		}
	}
}
