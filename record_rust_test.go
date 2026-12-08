package bgraph

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/dynamic/rustdyn"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/runner"
)

type fakeRustE2ESpec struct {
	CargoVersion string                       `json:"cargo_version"`
	RustcVerbose string                       `json:"rustc_verbose"`
	Sysroot      string                       `json:"sysroot"`
	TestBin      string                       `json:"test_bin"`
	Targets      map[string]fakeRustE2ETarget `json:"targets"`
	Tests        map[string]fakeRustE2ETest   `json:"tests"`
}

type fakeRustE2ETarget struct {
	Artifacts  []fakeRustE2EArt  `json:"artifacts"`
	ListOutput string            `json:"list_output"`
	DepFiles   map[string]string `json:"dep_files"`
}

type fakeRustE2EArt struct {
	PackageID    string   `json:"package_id"`
	ManifestPath string   `json:"manifest_path"`
	TargetKind   []string `json:"target_kind"`
	TargetName   string   `json:"target_name"`
	TargetSrc    string   `json:"target_src"`
	ProfileTest  bool     `json:"profile_test"`
	RelFilenames []string `json:"rel_filenames"`
	HasExe       bool     `json:"has_exe"`
}

type fakeRustE2ETest struct {
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	CovJSON  string `json:"cov_json"`
}

// TestMain lets the root bgraph test binary stand in for cargo/rustc/llvm-profdata/llvm-cov/fake-rust-testbin when invoked via
// symlink/copy with BGRAPH_FAKE_RUST_E2E_SPEC set, enabling deterministic cross-platform end-to-end tests of the Rust layer.
func TestMain(m *testing.M) {
	role := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if os.Getenv("BGRAPH_FAKE_RUST_E2E_SPEC") != "" {
		switch role {
		case "cargo", "rustc", "llvm-profdata", "llvm-cov", "fake-rust-testbin":
			os.Exit(runFakeRustE2E(role, os.Args[1:]))
		}
	}
	// The Rust recording reads Cargo's configuration (rustflags) from CARGO_HOME: the developer's ~/.cargo/config.toml must
	// not change the tests.
	home, err := os.MkdirTemp("", "bgraph-cargo-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("CARGO_HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func runFakeRustE2E(role string, args []string) int {
	b, err := os.ReadFile(os.Getenv("BGRAPH_FAKE_RUST_E2E_SPEC"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake %s: %v\n", role, err)
		return 2
	}
	var spec fakeRustE2ESpec
	if err := json.Unmarshal(b, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "fake %s: %v\n", role, err)
		return 2
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	switch role {
	case "cargo":
		if len(args) > 0 && args[0] == "--version" {
			fmt.Println(spec.CargoVersion)
			return 0
		}
		if len(args) == 3 && args[0] == "generate-lockfile" && args[1] == "--manifest-path" {
			if err := os.WriteFile(filepath.Join(filepath.Dir(args[2]), "Cargo.lock"), []byte("version = 4\n"), 0o644); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}
		if len(args) > 0 && args[0] == "test" {
			if !strings.Contains(os.Getenv("CARGO_ENCODED_RUSTFLAGS"), "instrument-coverage") {
				fmt.Fprintln(os.Stderr, "missing instrument-coverage")
				return 1
			}
			var targetDir, pkg, kind, name string
			for i := 1; i < len(args); i++ {
				switch args[i] {
				case "--target-dir":
					targetDir = args[i+1]
					i++
				case "-p":
					pkg = args[i+1]
					i++
				case "--lib":
					kind = "lib"
				case "--bin":
					kind, name = "bin", args[i+1]
					i++
				case "--test":
					kind, name = "test", args[i+1]
					i++
				}
			}
			key := pkg + "::" + kind
			if name != "" {
				key += ":" + name
			}
			tg, ok := spec.Targets[key]
			if !ok {
				fmt.Fprintf(os.Stderr, "unknown fake target %q\n", key)
				return 1
			}
			depsDir := filepath.Join(targetDir, "debug", "deps")
			if !slices.Contains(args, "--no-run") {
				// cargo test <selection> -- <libtest>: run the built binary.
				if i := slices.Index(args, "--"); i >= 0 && (slices.Contains(args[:i], "-q") || slices.Contains(args[:i], "--quiet")) {
					fmt.Fprintln(os.Stderr, "fake cargo: --quiet makes libtest output terse")
					return 2
				}
				i := slices.Index(args, "--")
				exe := filepath.Join(depsDir, strings.NewReplacer(":", "_", "/", "_").Replace(key), "fake-rust-testbin"+ext)
				cmd := exec.Command(exe, args[i+1:]...)
				cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
				if err := cmd.Run(); err != nil {
					if ee, ok := err.(*exec.ExitError); ok {
						return ee.ExitCode()
					}
					fmt.Fprintln(os.Stderr, err)
					return 2
				}
				return 0
			}
			_ = os.MkdirAll(depsDir, 0o755)
			for rel, content := range tg.DepFiles {
				_ = os.WriteFile(filepath.Join(depsDir, rel), []byte(content), 0o644)
			}
			for _, a := range tg.Artifacts {
				var fns []string
				for _, r := range a.RelFilenames {
					fns = append(fns, filepath.Join(depsDir, r))
				}
				var exeAny any
				if a.HasExe {
					subDir := filepath.Join(depsDir, strings.NewReplacer(":", "_", "/", "_").Replace(key))
					_ = os.MkdirAll(subDir, 0o755)
					exePath := filepath.Join(subDir, "fake-rust-testbin"+ext)
					if err := linkOrCopyE2E(spec.TestBin, exePath); err != nil {
						fmt.Fprintln(os.Stderr, err)
						return 1
					}
					_ = os.WriteFile(exePath+".target", []byte(key), 0o644)
					fns = append(fns, exePath)
					exeAny = exePath
				}
				msg := map[string]any{
					"reason":        "compiler-artifact",
					"package_id":    a.PackageID,
					"manifest_path": a.ManifestPath,
					"target":        map[string]any{"kind": a.TargetKind, "name": a.TargetName, "src_path": a.TargetSrc},
					"profile":       map[string]any{"test": a.ProfileTest},
					"filenames":     fns,
					"executable":    exeAny,
				}
				out, _ := json.Marshal(msg)
				fmt.Println(string(out))
			}
			fmt.Println(`{"reason":"build-finished","success":true}`)
			return 0
		}
	case "rustc":
		if slices.Contains(args, "--version") {
			fmt.Println(spec.RustcVerbose)
			return 0
		}
		if slices.Contains(args, "sysroot") {
			if s, ok := os.LookupEnv("BGRAPH_FAKE_SYSROOT"); ok {
				fmt.Println(s) // a toolchain picked by the environment (RUSTUP_TOOLCHAIN...)
				return 0
			}
			fmt.Println(spec.Sysroot)
			return 0
		}
	case "llvm-profdata":
		var in, out string
		for i := 0; i < len(args); i++ {
			if args[i] == "-o" && i+1 < len(args) {
				out = args[i+1]
				i++
			} else if strings.HasSuffix(args[i], ".profraw") {
				in = args[i]
			}
		}
		data, _ := os.ReadFile(in)
		_ = os.WriteFile(out, data, 0o644)
		return 0
	case "llvm-cov":
		var prof string
		for _, a := range args {
			if p, ok := strings.CutPrefix(a, "--instr-profile="); ok {
				prof = p
			}
		}
		idBytes, _ := os.ReadFile(prof)
		fmt.Println(spec.Tests[strings.TrimSpace(string(idBytes))].CovJSON)
		return 0
	case "fake-rust-testbin":
		mb, _ := os.ReadFile(os.Args[0] + ".target")
		targetKey := strings.TrimSpace(string(mb))
		if slices.Contains(args, "--list") {
			fmt.Print(spec.Targets[targetKey].ListOutput)
			return 0
		}
		testName := args[len(args)-1]
		fullKey := targetKey + "#" + testName
		ts, ok := spec.Tests[fullKey]
		if !ok {
			fmt.Println("running 0 tests")
			return 0
		}
		if pat := os.Getenv("LLVM_PROFILE_FILE"); pat != "" {
			p := strings.ReplaceAll(strings.ReplaceAll(pat, "%p", fmt.Sprintf("%d", os.Getpid())), "%m", "1")
			_ = os.WriteFile(p, []byte(fullKey+"\n"), 0o644)
		}
		fmt.Print(ts.Output)
		return ts.ExitCode
	}
	return 2
}

func linkOrCopyE2E(src, dst string) error {
	_ = os.Remove(dst)
	if err := os.Symlink(src, dst); err == nil {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o755)
}

func setupFakeRustE2E(t *testing.T, spec fakeRustE2ESpec) (cargoExe, specFile string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	binDir := filepath.Join(t.TempDir(), "bin")
	sysroot := filepath.Join(t.TempDir(), "sysroot")
	llvmDir := filepath.Join(sysroot, "lib", "rustlib", "x86_64-unknown-linux-gnu", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(llvmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	spec.Sysroot = sysroot
	spec.TestBin = self
	spec.CargoVersion = "cargo 1.85.0 (fake)"
	spec.RustcVerbose = "rustc 1.85.0 (fake)\nbinary: rustc\ncommit-hash: e2e123\nhost: x86_64-unknown-linux-gnu\nrelease: 1.85.0\nLLVM version: 19.1.7\n"
	cargoExe = filepath.Join(binDir, "cargo"+ext)
	for _, pair := range [][2]string{
		{self, cargoExe},
		{self, filepath.Join(binDir, "rustc"+ext)},
		{self, filepath.Join(llvmDir, "llvm-profdata"+ext)},
		{self, filepath.Join(llvmDir, "llvm-cov"+ext)},
	} {
		if err := linkOrCopyE2E(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	specFile = filepath.Join(t.TempDir(), "spec.json")
	b, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specFile, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return cargoExe, specFile
}

func rustCovJSON(files map[string][][]any) string {
	var fs []any
	for fn, segs := range files {
		fs = append(fs, map[string]any{"filename": fn, "segments": segs})
	}
	b, _ := json.Marshal(map[string]any{
		"type": "llvm.coverage.json.export",
		"data": []any{map[string]any{"files": fs}},
	})
	return string(b)
}

const rustCoreLib = `use std::process::Command;

pub fn add(a: i32, b: i32) -> i32 {
    a + b
}

pub fn sub(a: i32, b: i32) -> i32 {
    a - b
}

pub fn run_git() {
    let _ = Command::new("git").status();
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn t_add() { assert_eq!(add(1, 2), 3); }
    #[test]
    fn t_sub() { assert_eq!(sub(3, 1), 2); }
    #[test]
    fn t_git() { run_git(); }
    #[test]
    #[ignore]
    fn t_ign() { assert_eq!(add(0, 0), 0); }
    #[test]
    fn t_fail() { assert_eq!(sub(1, 1), 99); }
}
`

const rustAppLib = `pub fn use_add() -> i32 {
    core_lib::add(2, 3)
}

pub fn use_sub() -> i32 {
    core_lib::sub(5, 2)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn app_add() { assert_eq!(use_add(), 5); }
    #[test]
    fn app_sub() { assert_eq!(use_sub(), 3); }
}
`

const rustAppMain = `fn main() {
    println!("{}", app::use_sub());
}

#[cfg(test)]
mod tests {
    #[test]
    fn bin_ok() { assert_eq!(1, 1); }
}
`

const rustCoreInteg = `#[test]
fn core_api_sub() {
    assert_eq!(core_lib::sub(5, 2), 3);
}
`

const rustAppInteg = `#[test]
fn api_sub() {
    assert_eq!(app::use_sub(), 3);
}
`

// TestRecordAndNarrowRustEndToEnd exercises the full Rust dynamic layer: Record, DynamicStatusOf, Resume, Select (off by default,
// --dynamic on, bgraph.toml enable, --dynamic=false override), Commands (-- --exact and --no-run), BodyGuard refusal on inline
// #[cfg(test)] edits, and tainting on binary edits.
func TestRecordAndNarrowRustEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := testRepo(t, map[string]string{
		".gitignore":                    "Cargo.lock\n/target/\n", // a library: the lockfile is not committed
		"Cargo.toml":                    "[workspace]\nmembers = [\"crates/core\", \"crates/app\"]\nresolver = \"2\"\n",
		"crates/core/Cargo.toml":        "[package]\nname = \"core_lib\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"crates/core/src/lib.rs":        rustCoreLib,
		"crates/core/tests/core_api.rs": rustCoreInteg,
		"crates/app/Cargo.toml":         "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n[dependencies]\ncore_lib = { path = \"../core\" }\n",
		"crates/app/src/lib.rs":         rustAppLib,
		"crates/app/src/main.rs":        rustAppMain,
		"crates/app/tests/api.rs":       rustAppInteg,
		"README.md":                     "# workspace\n",
	})
	abs := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
	coreToml, coreLib, coreAPI := abs("crates/core/Cargo.toml"), abs("crates/core/src/lib.rs"), abs("crates/core/tests/core_api.rs")
	appToml, appLib := abs("crates/app/Cargo.toml"), abs("crates/app/src/lib.rs")
	appMain, appAPI := abs("crates/app/src/main.rs"), abs("crates/app/tests/api.rs")

	// Segments on coreLib: add = lines 3-5, sub = lines 7-9, run_git = lines 11-13.
	addExec := [][]any{{3, 1, 1, true, true, false}, {5, 2, 0, false, false, false}, {7, 1, 0, true, true, false}, {9, 2, 0, false, false, false}, {11, 1, 0, true, true, false}, {13, 2, 0, false, false, false}}
	subExec := [][]any{{3, 1, 0, true, true, false}, {5, 2, 0, false, false, false}, {7, 1, 1, true, true, false}, {9, 2, 0, false, false, false}, {11, 1, 0, true, true, false}, {13, 2, 0, false, false, false}}
	gitExec := [][]any{{3, 1, 0, true, true, false}, {5, 2, 0, false, false, false}, {7, 1, 0, true, true, false}, {9, 2, 0, false, false, false}, {11, 1, 1, true, true, false}, {13, 2, 0, false, false, false}}
	appAddExec := [][]any{{1, 1, 1, true, true, false}, {3, 2, 0, false, false, false}, {5, 1, 0, true, true, false}, {7, 2, 0, false, false, false}}
	appSubExec := [][]any{{1, 1, 0, true, true, false}, {3, 2, 0, false, false, false}, {5, 1, 1, true, true, false}, {7, 2, 0, false, false, false}}
	binExec := [][]any{{1, 1, 1, true, true, false}, {3, 2, 0, false, false, false}}

	spec := fakeRustE2ESpec{
		Targets: map[string]fakeRustE2ETarget{
			"core_lib::lib": {
				DepFiles: map[string]string{"core_lib-1.d": "core_lib-1.d: crates/core/src/lib.rs\n"},
				Artifacts: []fakeRustE2EArt{
					{PackageID: "path+file://" + filepath.Dir(coreToml), ManifestPath: coreToml, TargetKind: []string{"lib"}, TargetName: "core_lib", TargetSrc: coreLib, ProfileTest: true, RelFilenames: []string{"core_lib-1"}, HasExe: true},
				},
				ListOutput: "tests::t_add: test\ntests::t_sub: test\ntests::t_git: test\ntests::t_ign: test\ntests::t_fail: test\n",
			},
			"core_lib::test:core_api": {
				DepFiles: map[string]string{
					"core_lib-1.d": "core_lib-1.d: crates/core/src/lib.rs\n",
					"core_api-5.d": "core_api-5.d: crates/core/tests/core_api.rs\n",
				},
				Artifacts: []fakeRustE2EArt{
					{PackageID: "path+file://" + filepath.Dir(coreToml), ManifestPath: coreToml, TargetKind: []string{"lib"}, TargetName: "core_lib", TargetSrc: coreLib, ProfileTest: false, RelFilenames: []string{"libcore_lib-1.rlib"}},
					{PackageID: "path+file://" + filepath.Dir(coreToml), ManifestPath: coreToml, TargetKind: []string{"test"}, TargetName: "core_api", TargetSrc: coreAPI, ProfileTest: true, RelFilenames: []string{"core_api-5"}, HasExe: true},
				},
				ListOutput: "core_api_sub: test\n",
			},
			"app::lib": {
				DepFiles: map[string]string{
					"core_lib-1.d": "core_lib-1.d: crates/core/src/lib.rs\n",
					"app-2.d":      "app-2.d: crates/app/src/lib.rs\n",
				},
				Artifacts: []fakeRustE2EArt{
					{PackageID: "path+file://" + filepath.Dir(coreToml), ManifestPath: coreToml, TargetKind: []string{"lib"}, TargetName: "core_lib", TargetSrc: coreLib, ProfileTest: false, RelFilenames: []string{"libcore_lib-1.rlib"}},
					{PackageID: "path+file://" + filepath.Dir(appToml), ManifestPath: appToml, TargetKind: []string{"lib"}, TargetName: "app", TargetSrc: appLib, ProfileTest: true, RelFilenames: []string{"app-2"}, HasExe: true},
				},
				ListOutput: "tests::app_add: test\ntests::app_sub: test\n",
			},
			"app::bin:app": {
				DepFiles: map[string]string{
					"core_lib-1.d": "core_lib-1.d: crates/core/src/lib.rs\n",
					"app-2.d":      "app-2.d: crates/app/src/lib.rs\n",
					"app_bin-3.d":  "app_bin-3.d: crates/app/src/main.rs\n",
				},
				Artifacts: []fakeRustE2EArt{
					{PackageID: "path+file://" + filepath.Dir(coreToml), ManifestPath: coreToml, TargetKind: []string{"lib"}, TargetName: "core_lib", TargetSrc: coreLib, ProfileTest: false, RelFilenames: []string{"libcore_lib-1.rlib"}},
					{PackageID: "path+file://" + filepath.Dir(appToml), ManifestPath: appToml, TargetKind: []string{"lib"}, TargetName: "app", TargetSrc: appLib, ProfileTest: false, RelFilenames: []string{"libapp-2.rlib"}},
					{PackageID: "path+file://" + filepath.Dir(appToml), ManifestPath: appToml, TargetKind: []string{"bin"}, TargetName: "app", TargetSrc: appMain, ProfileTest: true, RelFilenames: []string{"app_bin-3"}, HasExe: true},
				},
				ListOutput: "tests::bin_ok: test\n",
			},
			"app::test:api": {
				DepFiles: map[string]string{
					"core_lib-1.d": "core_lib-1.d: crates/core/src/lib.rs\n",
					"app-2.d":      "app-2.d: crates/app/src/lib.rs\n",
					"api-4.d":      "api-4.d: crates/app/tests/api.rs\n",
				},
				Artifacts: []fakeRustE2EArt{
					{PackageID: "path+file://" + filepath.Dir(coreToml), ManifestPath: coreToml, TargetKind: []string{"lib"}, TargetName: "core_lib", TargetSrc: coreLib, ProfileTest: false, RelFilenames: []string{"libcore_lib-1.rlib"}},
					{PackageID: "path+file://" + filepath.Dir(appToml), ManifestPath: appToml, TargetKind: []string{"lib"}, TargetName: "app", TargetSrc: appLib, ProfileTest: false, RelFilenames: []string{"libapp-2.rlib"}},
					{PackageID: "path+file://" + filepath.Dir(appToml), ManifestPath: appToml, TargetKind: []string{"test"}, TargetName: "api", TargetSrc: appAPI, ProfileTest: true, RelFilenames: []string{"api-4"}, HasExe: true},
				},
				ListOutput: "api_sub: test\n",
			},
		},
		Tests: map[string]fakeRustE2ETest{
			"core_lib::lib#tests::t_add":           {Output: "running 1 test\ntest tests::t_add ... ok\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: addExec})},
			"core_lib::lib#tests::t_sub":           {Output: "running 1 test\ntest tests::t_sub ... ok\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: subExec})},
			"core_lib::lib#tests::t_git":           {Output: "running 1 test\ntest tests::t_git ... ok\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: gitExec})},
			"core_lib::lib#tests::t_ign":           {Output: "running 1 test\ntest tests::t_ign ... ignored\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: subExec})},
			"core_lib::lib#tests::t_fail":          {ExitCode: 101, Output: "running 1 test\ntest tests::t_fail ... FAILED\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: subExec})},
			"core_lib::test:core_api#core_api_sub": {Output: "running 1 test\ntest core_api_sub ... ok\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: subExec, coreAPI: binExec})},
			"app::lib#tests::app_add":              {Output: "running 1 test\ntest tests::app_add ... ok\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: addExec, appLib: appAddExec})},
			"app::lib#tests::app_sub":              {Output: "running 1 test\ntest tests::app_sub ... ok\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: subExec, appLib: appSubExec})},
			"app::bin:app#tests::bin_ok":           {Output: "running 1 test\ntest tests::bin_ok ... ok\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: subExec, appLib: appSubExec, appMain: binExec})},
			"app::test:api#api_sub":                {Output: "running 1 test\ntest api_sub ... ok\n", CovJSON: rustCovJSON(map[string][][]any{coreLib: subExec, appLib: appSubExec, appAPI: binExec})},
		},
	}

	cargoExe, specFile := setupFakeRustE2E(t, spec)
	t.Setenv("BGRAPH_FAKE_RUST_E2E_SPEC", specFile)
	state := t.TempDir()
	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Cargo: cargoExe})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1. Record all narrowable Rust targets (10 test functions + 5 list records = 15 records).
	sum, err := ix.Record(ctx, RecordOptions{Eco: "rust", Jobs: 2, Timeout: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Units != 10 || sum.Recorded != 15 || sum.Failed != 2 || sum.Incomplete != 2 {
		// Failed=2: t_fail (exit 101) + t_ign (ignored => Pass=false, Complete=false).
		// Incomplete=2: t_git (Command::new) + t_ign (test ignored).
		t.Fatalf("unexpected record summary: %+v", sum)
	}

	// 2. DynamicStatusOf("rust") reports usable records and Enabled=false (off by default).
	st, err := ix.DynamicStatusOf(ctx, "rust")
	if err != nil {
		t.Fatal(err)
	}
	if st.Enabled || st.Records != 15 || st.CurrentEnv != 15 || st.Usable != 12 {
		t.Fatalf("unexpected DynamicStatusOf: %+v", st)
	}

	// 3. Resume skips all 8 passing test functions (re-runs only t_fail and t_ign which have Pass=false).
	sumResume, err := ix.Record(ctx, RecordOptions{Eco: "rust", Jobs: 2, Timeout: 2 * time.Minute, Resume: true})
	if err != nil {
		t.Fatal(err)
	}
	if sumResume.Reused != 8 || sumResume.Units != 2 {
		t.Fatalf("expected 8 reused and 2 re-run on Resume, got %+v", sumResume)
	}

	// 4. Edit concrete body of core_lib::add (same line count).
	if err := os.WriteFile(coreLib, []byte(strings.Replace(rustCoreLib, "a + b", "a + b + 1", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	// Off by default -> no narrowing.
	selDef, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicDefault})
	if err != nil {
		t.Fatal(err)
	}
	if len(selDef.Narrowed) != 0 {
		t.Fatalf("Rust layer must be off by default, got narrowed=%+v", selDef.Narrowed)
	}
	// DynamicOn -> narrows core::lib, app::lib, app::bin:app, app::test:api while keeping ::doc targets whole!
	selOn, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	byUnit := map[string]SelectedTest{}
	for _, x := range selOn.Tests {
		byUnit[x.Unit] = x
	}
	if u := byUnit["crates/core::lib"]; !u.ClassFilter || !slices.Equal(u.Classes, []string{"tests::t_add", "tests::t_fail", "tests::t_git", "tests::t_ign"}) {
		t.Fatalf("crates/core::lib: filter=%v classes=%v (%s)", u.ClassFilter, u.Classes, u.Dynamic)
	}
	if u := byUnit["crates/app::lib"]; !u.ClassFilter || !slices.Equal(u.Classes, []string{"tests::app_add"}) {
		t.Fatalf("crates/app::lib: filter=%v classes=%v (%s)", u.ClassFilter, u.Classes, u.Dynamic)
	}
	if u := byUnit["crates/core::test:core_api"]; !u.ClassFilter || len(u.Classes) != 0 {
		t.Fatalf("crates/core::test:core_api expected 0 kept (compile-only), got filter=%v classes=%v (%s)", u.ClassFilter, u.Classes, u.Dynamic)
	}
	// crates/app has bin:app which links core_lib, and app::test:api depends on bin:app via "cargo builds the binaries for it",
	// so app::test:api is fail-closed tainted and kept whole!
	if u := byUnit["crates/app::test:api"]; u.ClassFilter || !strings.Contains(u.Dynamic, "binary-dependency") {
		t.Fatalf("crates/app::test:api must stay whole due to binary-dependency taint, got filter=%v (%s)", u.ClassFilter, u.Dynamic)
	}
	if u := byUnit["crates/core::doc"]; u.ClassFilter {
		t.Fatalf("crates/core::doc must never be narrowed")
	}
	// The untracked Cargo.lock (record resolved it) keys the environment: another resolution, which no diff shows, leaves the
	// records unusable rather than stale.
	lockPath := filepath.Join(root, "Cargo.lock")
	lockWas, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("record must have resolved the missing Cargo.lock: %v", err)
	}
	if err := os.WriteFile(lockPath, append(slices.Clone(lockWas), "# cargo update\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	selLock, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range selLock.Tests {
		if x.ClassFilter {
			t.Fatalf("%s narrowed with records made under another Cargo.lock (%s)", x.Unit, x.Dynamic)
		}
	}
	if err := os.WriteFile(lockPath, lockWas, 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. Verify runner.Commands produces `-- --exact` and `--no-run` commands.
	plan, err := runner.Commands(selOn, runner.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var argvs []string
	for _, c := range plan.Commands {
		argvs = append(argvs, strings.Join(c.Argv, " "))
	}
	joined := strings.Join(argvs, "\n")
	for _, want := range []string{
		"cargo test -p core_lib --lib -- --exact tests::t_add tests::t_fail tests::t_git tests::t_ign",
		"cargo test -p core_lib --test core_api --no-run",
		"cargo test -p app --lib -- --exact tests::app_add",
		"cargo test -p app --test api",
		"cargo test -p core_lib --doc",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected command %q in:\n%s", want, joined)
		}
	}

	// 6. Editing inside #[cfg(test)] inline tests refuses narrowing (fail-closed!).
	if err := os.WriteFile(coreLib, []byte(strings.Replace(rustCoreLib, "add(1, 2), 3", "add(1, 2), 4", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	selCfgTest, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if len(selCfgTest.Narrowed) != 0 || !slices.ContainsFunc(selCfgTest.Warnings, func(w model.Widening) bool {
		return w.Reason == model.ReasonDynamicSkipped && strings.Contains(w.Detail, "outside eligible concrete function bodies")
	}) {
		t.Fatalf("#[cfg(test)] edit must refuse narrowing: narrowed=%+v warnings=%+v", selCfgTest.Narrowed, selCfgTest.Warnings)
	}

	// 7. Editing app/src/main.rs (binary) taints app::test:api via "cargo builds the binaries for it" (kept whole!).
	if err := os.WriteFile(coreLib, []byte(rustCoreLib), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(appMain, []byte(strings.Replace(rustAppMain, "println!", "eprintln!", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	selBin, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range selBin.Tests {
		if x.Unit == "crates/app::test:api" && (x.ClassFilter || !strings.Contains(x.Dynamic, "binary-dependency")) {
			t.Fatalf("integration test must be tainted when bin changes: %+v", x)
		}
	}

	// 8. bgraph.toml [dynamic_layer] ecosystems = ["rust"] enables narrowing by default; DynamicOff still disables it.
	if err := os.WriteFile(appMain, []byte(rustAppMain), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs("bgraph.toml"), []byte("[dynamic_layer]\necosystems = [\"rust\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("add", "bgraph.toml")
	git("commit", "-q", "-m", "enable rust dynamic layer")
	if err := os.WriteFile(coreLib, []byte(strings.Replace(rustCoreLib, "a + b", "a + b + 2", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if s, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicDefault}); err != nil || len(s.Narrowed) == 0 {
		t.Fatalf("bgraph.toml must enable Rust narrowing: err=%v narrowed=%+v warnings=%+v", err, s.Narrowed, s.Warnings)
	}
	if s, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOff}); err != nil || len(s.Narrowed) != 0 {
		t.Fatalf("DynamicOff must override bgraph.toml: err=%v narrowed=%+v", err, s.Narrowed)
	}
}

func TestRecordRustRunnerArgs(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := testRepo(t, map[string]string{
		".gitignore": "Cargo.lock\n/target/\n",
		"Cargo.toml": "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs": "pub fn add(a: i32, b: i32) -> i32 {\n    a + b\n}\npub fn sub(a: i32, b: i32) -> i32 {\n    a - b\n}\n",
	})
	libPath := filepath.Join(root, "src", "lib.rs")
	tomlPath := filepath.Join(root, "Cargo.toml")
	spec := fakeRustE2ESpec{
		Targets: map[string]fakeRustE2ETarget{
			"demo::lib": {
				DepFiles: map[string]string{"demo-1.d": "demo-1.d: src/lib.rs\n"},
				Artifacts: []fakeRustE2EArt{
					{PackageID: "path+file://" + root, ManifestPath: tomlPath, TargetKind: []string{"lib"}, TargetName: "demo", TargetSrc: libPath, ProfileTest: true, RelFilenames: []string{"demo-1"}, HasExe: true},
				},
				ListOutput: "t_add: test\nt_sub: test\n",
			},
		},
		Tests: map[string]fakeRustE2ETest{
			"demo::lib#t_add": {Output: "running 1 test\ntest t_add ... ok\n", CovJSON: rustCovJSON(map[string][][]any{libPath: {{1, 1, 1, true, true, false}, {3, 2, 0, false, false, false}, {4, 1, 0, true, true, false}, {6, 2, 0, false, false, false}}})},
			"demo::lib#t_sub": {Output: "running 1 test\ntest t_sub ... ok\n", CovJSON: rustCovJSON(map[string][][]any{libPath: {{1, 1, 0, true, true, false}, {3, 2, 0, false, false, false}, {4, 1, 1, true, true, false}, {6, 2, 0, false, false, false}}})},
		},
	}
	cargoExe, specFile := setupFakeRustE2E(t, spec)
	t.Setenv("BGRAPH_FAKE_RUST_E2E_SPEC", specFile)
	state := t.TempDir()
	ctx := context.Background()
	open := func(args map[string][]string) *Index {
		t.Helper()
		ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Cargo: cargoExe, RunnerArgs: args})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ix.Close() })
		return ix
	}
	if _, err := open(map[string][]string{"cargo": {"--features", "extra", "-q"}}).Record(ctx, RecordOptions{Eco: "rust", Jobs: 1, Timeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(libPath, []byte("pub fn add(a: i32, b: i32) -> i32 {\n    a + b + 1\n}\npub fn sub(a: i32, b: i32) -> i32 {\n    a - b\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	findLib := func(s Selection) SelectedTest {
		for _, x := range s.Tests {
			if x.Unit == ".::lib" {
				return x
			}
		}
		t.Fatalf(".::lib not found in %+v", s.Tests)
		return SelectedTest{}
	}
	// Matching non-neutral runner args (different neutral flag -v): narrows!
	s1, err := open(map[string][]string{"cargo": {"--features", "extra", "-v"}}).Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if lib1 := findLib(s1); !lib1.ClassFilter || !slices.Equal(lib1.Classes, []string{"t_add"}) {
		t.Fatalf("matching runner_args must narrow: lib=%+v warnings=%+v", lib1, s1.Warnings)
	}
	// Missing runner args: env mismatch, runs whole!
	s2, err := open(nil).Select(ctx, Change{Base: "HEAD", Worktree: true, Dynamic: DynamicOn})
	if err != nil {
		t.Fatal(err)
	}
	if lib2 := findLib(s2); lib2.ClassFilter {
		t.Fatalf("mismatched runner_args must not narrow: lib=%+v", lib2)
	}
	// [runner_env] switching the toolchain: the recording probes the toolchain with it (here one without llvm-tools). PATH holds
	// only git, so a system LLVM (GitHub's Windows runners ship one) cannot stand in for the missing llvm-tools.
	gitExe, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(gitExe))
	ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: t.TempDir(), Cargo: cargoExe,
		RunnerEnv: map[string][]string{"cargo": {"BGRAPH_FAKE_SYSROOT=" + filepath.Join(t.TempDir(), "other-toolchain")}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	if _, err := ix.Record(ctx, RecordOptions{Eco: "rust", Jobs: 1, Timeout: time.Minute, AllowDirty: true}); err == nil || !strings.Contains(err.Error(), "llvm-profdata") {
		t.Fatalf("err = %v, want the runner toolchain's missing llvm-tools", err)
	}
}

func TestRustRealToolchainProbe(t *testing.T) {
	cargoExe, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("no cargo on PATH")
	}
	if _, err := exec.LookPath("rustc"); err != nil {
		t.Skip("no rustc on PATH")
	}
	p, err := rustdyn.RunProbe(context.Background(), cargoExe, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.CargoVersion, "cargo ") || !strings.HasPrefix(p.RustcVersion, "rustc ") || p.Host == "" || p.Sysroot == "" {
		t.Fatalf("unexpected real probe: %+v", p)
	}
	fp1 := rustdyn.Fingerprint(p, nil, nil, nil)
	fp2 := rustdyn.Fingerprint(p, nil, nil, nil)
	if fp1 == "" || fp1 != fp2 {
		t.Fatalf("non-deterministic fingerprint: %q vs %q", fp1, fp2)
	}
}

// TestRecordSkipsUnrequestedRust: Rust picked by default (the repository has Cargo targets) with no usable toolchain is skipped
// with a warning and the other ecosystems are recorded; requested, it fails Record, after the ecosystems recorded before it
// are stored.
func TestRecordSkipsUnrequestedRust(t *testing.T) {
	if testing.Short() {
		t.Skip("builds instrumented test binaries")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go")
	}
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	files := map[string]string{
		"go.mod":           "module example.com/m\n\ngo 1.21\n",
		"m/m.go":           "package m\n\n// One returns 1.\nfunc One() int { return 1 }\n",
		"m/m_test.go":      "package m\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif One() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
		"crate/Cargo.toml": "[package]\nname = \"c\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"crate/src/lib.rs": "pub fn one() -> i32 { 1 }\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn t() { assert_eq!(super::one(), 1); }\n}\n",
	}
	ctx := context.Background()
	missing := filepath.Join(t.TempDir(), "no-cargo", "cargo")
	record := func(t *testing.T, files map[string]string) (RecordSummary, string, error) {
		root := testRepo(t, files)
		state := t.TempDir()
		ix, err := Open(ctx, root, Options{MemoryOnly: true, StateDir: state, Go: goExe, Cargo: missing})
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
		if !slices.Equal(sum.Ecos, []string{"go"}) || !slices.ContainsFunc(sum.Warnings, func(w string) bool { return strings.HasPrefix(w, "rust skipped (not requested") }) {
			t.Fatalf("summary %+v", sum)
		}
		if recs, _ := dynamic.Load(dynamic.StorePath(state, "go")); len(recs) == 0 {
			t.Fatal("go records not stored")
		}
	})
	t.Run("requested", func(t *testing.T) {
		withCfg := maps.Clone(files)
		withCfg["bgraph.toml"] = "[dynamic_layer]\necosystems = [\"go\", \"rust\"]\n"
		_, state, err := record(t, withCfg)
		if err == nil || !strings.Contains(err.Error(), "cargo") {
			t.Fatalf("err = %v, want the cargo failure", err)
		}
		if recs, _ := dynamic.Load(dynamic.StorePath(state, "go")); len(recs) == 0 {
			t.Fatal("go records (recorded before rust failed) not stored")
		}
	})
}
