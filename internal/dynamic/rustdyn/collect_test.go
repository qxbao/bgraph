package rustdyn

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/eco/rust"
)

type fakeRustSpec struct {
	CargoVersion string                    `json:"cargo_version"`
	RustcVerbose string                    `json:"rustc_verbose"`
	Sysroot      string                    `json:"sysroot"`
	TestBin      string                    `json:"test_bin"`
	Targets      map[string]fakeTargetSpec `json:"targets"`
	Tests        map[string]fakeTestSpec   `json:"tests"`
	ProfdataFail string                    `json:"profdata_fail"`
	CovFail      string                    `json:"cov_fail"`
}

type fakeTargetSpec struct {
	Artifacts  []fakeArtifact    `json:"artifacts"`
	ListOutput string            `json:"list_output"`
	ListFail   bool              `json:"list_fail"`
	BuildFail  string            `json:"build_fail"`
	DepFiles   map[string]string `json:"dep_files"` // relative to target-dir/debug/deps -> content
	Rebuild    bool              `json:"rebuild"`   // the run (cargo test without --no-run) reports a rebuilt artifact
	// RunEnv: KEY=VALUE pairs a run checks in the test process environment (cargo sets them for the test binary).
	RunEnv []string `json:"run_env"`
}

type fakeArtifact struct {
	PackageID    string   `json:"package_id"`
	ManifestPath string   `json:"manifest_path"`
	TargetKind   []string `json:"target_kind"`
	TargetName   string   `json:"target_name"`
	TargetSrc    string   `json:"target_src"`
	ProfileTest  bool     `json:"profile_test"`
	RelFilenames []string `json:"rel_filenames"` // relative to target-dir/debug/deps
	HasExe       bool     `json:"has_exe"`
}

type fakeTestSpec struct {
	ExitCode     int    `json:"exit_code"`
	Output       string `json:"output"`
	WriteProfraw bool   `json:"write_profraw"`
	SleepMs      int    `json:"sleep_ms"`
	CovJSON      string `json:"cov_json"`
}

// TestMain allows this test binary (symlinked/copied as cargo, rustc, llvm-profdata, llvm-cov, fake-rust-testbin) to act as a
// cross-platform fake Rust + LLVM coverage toolchain during tests without shell scripts or network/rustup dependencies.
func TestMain(m *testing.M) {
	role := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	switch role {
	case "cargo", "rustc", "llvm-profdata", "llvm-cov", "fake-rust-testbin":
		os.Exit(runFakeTool(role, os.Args[1:]))
	}
	// The recording reads Cargo's configuration (rustflags) from CARGO_HOME: the developer's ~/.cargo/config.toml must not
	// change the tests.
	home, err := os.MkdirTemp("", "bgraph-cargo-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("CARGO_HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func runFakeTool(role string, args []string) int {
	specPath := os.Getenv("BGRAPH_FAKE_RUST_SPEC")
	b, err := os.ReadFile(specPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake %s: read spec %q: %v\n", role, specPath, err)
		return 2
	}
	var spec fakeRustSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "fake %s: parse spec: %v\n", role, err)
		return 2
	}
	switch role {
	case "cargo":
		if len(args) > 0 && args[0] == "--version" {
			fmt.Println(spec.CargoVersion)
			return 0
		}
		if len(args) > 0 && args[0] == "test" {
			return runFakeCargoTest(spec, args[1:])
		}
		fmt.Fprintf(os.Stderr, "fake cargo: unsupported args %v\n", args)
		return 2
	case "rustc":
		if slices.Contains(args, "--version") {
			fmt.Println(spec.RustcVerbose)
			return 0
		}
		if slices.Contains(args, "--print") && slices.Contains(args, "sysroot") {
			fmt.Println(spec.Sysroot)
			return 0
		}
		return 2
	case "llvm-profdata":
		if spec.ProfdataFail != "" {
			fmt.Fprintln(os.Stderr, spec.ProfdataFail)
			return 1
		}
		var profraw, outPath string
		for i := 0; i < len(args); i++ {
			if args[i] == "-o" && i+1 < len(args) {
				outPath = args[i+1]
				i++
			} else if strings.HasSuffix(args[i], ".profraw") {
				profraw = args[i]
			}
		}
		data, _ := os.ReadFile(profraw)
		_ = os.WriteFile(outPath, data, 0o644)
		return 0
	case "llvm-cov":
		if spec.CovFail != "" {
			fmt.Fprintln(os.Stderr, spec.CovFail)
			return 1
		}
		var profdata string
		for _, a := range args {
			if p, ok := strings.CutPrefix(a, "--instr-profile="); ok {
				profdata = p
			}
		}
		nameBytes, _ := os.ReadFile(profdata)
		testName := strings.TrimSpace(string(nameBytes))
		ts := spec.Tests[testName]
		fmt.Println(ts.CovJSON)
		return 0
	case "fake-rust-testbin":
		targetKey := os.Getenv("BGRAPH_FAKE_TARGET")
		if targetKey == "" {
			// Infer from sibling marker file written beside symlink/copy.
			if mb, err := os.ReadFile(os.Args[0] + ".target"); err == nil {
				targetKey = strings.TrimSpace(string(mb))
			}
		}
		if slices.Contains(args, "--list") {
			// Verify --list receives a temporary LLVM_PROFILE_FILE so instrumented binaries never drop default_*.profraw in pkgAbs.
			if lp := os.Getenv("LLVM_PROFILE_FILE"); lp == "" {
				fmt.Fprintln(os.Stderr, "missing LLVM_PROFILE_FILE on --list")
				return 1
			}
			tg := spec.Targets[targetKey]
			if tg.ListFail {
				fmt.Fprintln(os.Stderr, "list failed")
				return 1
			}
			fmt.Print(tg.ListOutput)
			return 0
		}
		for _, kv := range spec.Targets[targetKey].RunEnv {
			k, v, _ := strings.Cut(kv, "=")
			if os.Getenv(k) != v {
				fmt.Printf("%s = %q, want %q\n", k, os.Getenv(k), v)
				return 1
			}
		}
		testName := args[len(args)-1]
		ts, ok := spec.Tests[testName]
		if !ok {
			fmt.Println("running 0 tests")
			return 0
		}
		if ts.SleepMs > 0 {
			time.Sleep(time.Duration(ts.SleepMs) * time.Millisecond)
		}
		if ts.WriteProfraw {
			pat := os.Getenv("LLVM_PROFILE_FILE")
			if pat != "" {
				p := strings.ReplaceAll(strings.ReplaceAll(pat, "%p", fmt.Sprintf("%d", os.Getpid())), "%m", "1")
				_ = os.WriteFile(p, []byte(testName+"\n"), 0o644)
			}
		}
		fmt.Print(ts.Output)
		return ts.ExitCode
	}
	return 2
}

func runFakeCargoTest(spec fakeRustSpec, args []string) int {
	// Verify `-C instrument-coverage` was injected into CARGO_ENCODED_RUSTFLAGS and LLVM_PROFILE_FILE is redirected out of repo.
	enc := os.Getenv("CARGO_ENCODED_RUSTFLAGS")
	if !strings.Contains(enc, "instrument-coverage") {
		fmt.Fprintln(os.Stderr, "missing -C instrument-coverage in CARGO_ENCODED_RUSTFLAGS")
		return 1
	}
	if os.Getenv("LLVM_PROFILE_FILE") == "" {
		fmt.Fprintln(os.Stderr, "missing LLVM_PROFILE_FILE during cargo test --no-run")
		return 1
	}
	var targetDir, pkg, kind, name string
	for i := 0; i < len(args); i++ {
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
		fmt.Fprintf(os.Stderr, "unknown fake target %q (have %v)\n", key, spec.Targets)
		return 1
	}
	if tg.BuildFail != "" {
		fmt.Fprintln(os.Stderr, tg.BuildFail)
		return 101
	}
	depsDir := filepath.Join(targetDir, "debug", "deps")
	if !slices.Contains(args, "--no-run") {
		return runFakeCargoRun(key, tg, filepath.Join(depsDir, "fake-rust-testbin"+exeSuffix()), args)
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
		exePath := ""
		if a.HasExe {
			// Create a runnable fake-rust-testbin executable in depsDir and record targetKey in .target marker.
			exePath = filepath.Join(depsDir, "fake-rust-testbin"+exeSuffix())
			if err := linkOrCopy(spec.TestBin, exePath); err != nil {
				fmt.Fprintf(os.Stderr, "link testbin: %v\n", err)
				return 1
			}
			_ = os.WriteFile(exePath+".target", []byte(key), 0o644)
			fns = append(fns, exePath)
		}
		msg := map[string]any{
			"reason":        "compiler-artifact",
			"package_id":    a.PackageID,
			"manifest_path": a.ManifestPath,
			"target": map[string]any{
				"kind":     a.TargetKind,
				"name":     a.TargetName,
				"src_path": a.TargetSrc,
			},
			"profile":    map[string]any{"test": a.ProfileTest},
			"filenames":  fns,
			"executable": exePath,
		}
		if exePath == "" {
			msg["executable"] = nil
		}
		b, _ := json.Marshal(msg)
		fmt.Println(string(b))
	}
	fmt.Println(`{"reason":"build-finished","success":true}`)
	return 0
}

// runFakeCargoRun is `cargo test <selection> -- <libtest>`: like cargo, it reports the (fresh) artifact as JSON, sets the
// runtime environment of the test binary and runs it with the arguments after `--`.
func runFakeCargoRun(key string, tg fakeTargetSpec, exe string, args []string) int {
	i := slices.Index(args, "--")
	if i < 0 {
		fmt.Fprintln(os.Stderr, "fake cargo: run without --")
		return 2
	}
	fmt.Printf("{\"reason\":\"compiler-artifact\",\"fresh\":%v,\"target\":{\"name\":%q}}\n", !tg.Rebuild, key)
	cmd := exec.Command(exe, args[i+1:]...)
	cmd.Env = append(os.Environ(), "BGRAPH_FAKE_TARGET="+key, "CARGO_PKG_VERSION=0.1.0")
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

func linkOrCopy(src, dst string) error {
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

func setupFakeToolchain(t *testing.T, spec fakeRustSpec, withLLVM bool) (cargoExe, specFile string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(t.TempDir(), "bin")
	sysroot := filepath.Join(t.TempDir(), "sysroot")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	spec.Sysroot = sysroot
	spec.TestBin = self
	if spec.CargoVersion == "" {
		spec.CargoVersion = "cargo 1.85.0 (fake)"
	}
	if spec.RustcVerbose == "" {
		spec.RustcVerbose = "rustc 1.85.0 (fake)\nbinary: rustc\ncommit-hash: abc123\nhost: x86_64-unknown-linux-gnu\nrelease: 1.85.0\nLLVM version: 19.1.7\n"
	}
	cargoExe = filepath.Join(binDir, "cargo"+exeSuffix())
	rustcExe := filepath.Join(binDir, "rustc"+exeSuffix())
	if err := linkOrCopy(self, cargoExe); err != nil {
		t.Fatal(err)
	}
	if err := linkOrCopy(self, rustcExe); err != nil {
		t.Fatal(err)
	}
	if withLLVM {
		llvmDir := filepath.Join(sysroot, "lib", "rustlib", "x86_64-unknown-linux-gnu", "bin")
		if err := os.MkdirAll(llvmDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"llvm-profdata", "llvm-cov"} {
			if err := linkOrCopy(self, filepath.Join(llvmDir, tool+exeSuffix())); err != nil {
				t.Fatal(err)
			}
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

func TestProbeFingerprintAndFlags(t *testing.T) {
	// Missing llvm-tools: RunProbe succeeds (selection time only needs cargo/rustc), Check reports actionable hint.
	cargoNoLLVM, specNoLLVM := setupFakeToolchain(t, fakeRustSpec{}, false)
	envNoLLVM := []string{"BGRAPH_FAKE_RUST_SPEC=" + specNoLLVM}
	pNo, err := RunProbe(context.Background(), cargoNoLLVM, t.TempDir(), envNoLLVM)
	if err != nil {
		t.Fatal(err)
	}
	if pNo.Host != "x86_64-unknown-linux-gnu" || pNo.RustcMeta["LLVM version"] != "19.1.7" {
		t.Fatalf("unexpected probe: %+v", pNo)
	}
	if pNo.LLVMProfdata == "" || pNo.LLVMCov == "" {
		if msg := Check(pNo); !strings.Contains(msg, "llvm-tools-preview") {
			t.Fatalf("expected llvm-tools-preview hint, got %q", msg)
		}
	}

	// With llvm-tools in sysroot: Check succeeds, and Fingerprint is invariant to Sysroot path but sensitive to RUSTFLAGS/CARGO_PROFILE_*.
	cargo1, spec1 := setupFakeToolchain(t, fakeRustSpec{}, true)
	cargo2, spec2 := setupFakeToolchain(t, fakeRustSpec{}, true)
	var cache ProbeCache
	p1, err := cache.Get(context.Background(), cargo1, t.TempDir(), []string{"BGRAPH_FAKE_RUST_SPEC=" + spec1})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := cache.Get(context.Background(), cargo2, t.TempDir(), []string{"BGRAPH_FAKE_RUST_SPEC=" + spec2})
	if err != nil {
		t.Fatal(err)
	}
	if msg := Check(p1); msg != "" {
		t.Fatalf("Check failed: %s", msg)
	}
	if p1.Sysroot == p2.Sysroot {
		t.Fatal("expected distinct sysroots")
	}
	if Fingerprint(p1, nil, nil, nil) != Fingerprint(p2, nil, nil, nil) {
		t.Fatal("Fingerprint must not depend on Sysroot installation path")
	}
	if Fingerprint(p1, nil, []string{"RUSTFLAGS=-C opt-level=2"}, nil) == Fingerprint(p1, nil, nil, nil) {
		t.Fatal("Fingerprint must reflect RUSTFLAGS")
	}
	if Fingerprint(p1, nil, []string{"CARGO_PROFILE_TEST_OPT_LEVEL=1"}, nil) == Fingerprint(p1, nil, nil, nil) {
		t.Fatal("Fingerprint must reflect CARGO_PROFILE_*")
	}
	if Fingerprint(p1, []string{"--features", "serde"}, nil, nil) == Fingerprint(p1, nil, nil, nil) {
		t.Fatal("Fingerprint must reflect BuildArgs")
	}

	// CheckFlags refuses conflicting build args and coverage RUSTFLAGS.
	for _, tc := range []struct {
		args []string
		env  []string
	}{
		{[]string{"--no-run"}, nil},
		{[]string{"--lib"}, nil},
		{[]string{"--target-dir=/tmp/x"}, nil},
		{nil, []string{"RUSTFLAGS=-C instrument-coverage"}},
		{nil, []string{"CARGO_ENCODED_RUSTFLAGS=-C\x1fprofile-generate=/tmp"}},
	} {
		if why := CheckFlags(tc.args, tc.env); why == "" {
			t.Errorf("CheckFlags(%v, %v) must refuse", tc.args, tc.env)
		}
	}
	if why := CheckFlags([]string{"--features", "serde"}, []string{"RUSTFLAGS=-D warnings"}); why != "" {
		t.Errorf("valid flags refused: %s", why)
	}

	// coverageEnv preserves prior flags and strips RUSTFLAGS.
	merged, why := coverageEnv([]string{"RUSTFLAGS=-D warnings", "LLVM_PROFILE_FILE=/old.profraw", "HOME=/h", "CARGO_HOME=" + t.TempDir()}, t.TempDir(), nil, "x86_64-unknown-linux-gnu")
	if why != "" {
		t.Fatal(why)
	}
	var gotEnc string
	for _, kv := range merged {
		if strings.HasPrefix(kv, "RUSTFLAGS=") || strings.HasPrefix(kv, "LLVM_PROFILE_FILE=") {
			t.Errorf("unexpected leftover env %s", kv)
		}
		if v, ok := strings.CutPrefix(kv, "CARGO_ENCODED_RUSTFLAGS="); ok {
			gotEnc = v
		}
	}
	if gotEnc != "-D\x1fwarnings\x1f-C\x1finstrument-coverage" {
		t.Fatalf("merged CARGO_ENCODED_RUSTFLAGS = %q", gotEnc)
	}
}

func TestCollectEndToEndFakeToolchain(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) string {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	wsToml := write("Cargo.toml", "[workspace]\nmembers = [\"crates/a\", \"crates/b\"]\n")
	aToml := write("crates/a/Cargo.toml", "[package]\nname = \"a\"\nversion = \"0.1.0\"\n")
	aLib := write("crates/a/src/lib.rs", "pub fn add(x: i32) -> i32 {\n    x + 1\n}\npub fn sub(x: i32) -> i32 {\n    x - 1\n}\n")
	bToml := write("crates/b/Cargo.toml", "[package]\nname = \"b\"\nversion = \"0.1.0\"\n[dependencies]\na = { path = \"../a\" }\n")
	bLib := write("crates/b/src/lib.rs", "pub fn call_add() -> i32 {\n    a::add(1)\n}\n")
	_ = wsToml

	covAdd, _ := json.Marshal(map[string]any{
		"type": "llvm.coverage.json.export",
		"data": []any{map[string]any{"files": []any{
			map[string]any{"filename": aLib, "segments": [][]any{{1, 1, 1, true, true, false}, {3, 2, 0, false, false, false}, {4, 1, 0, true, true, false}, {6, 2, 0, false, false, false}}},
			map[string]any{"filename": bLib, "segments": [][]any{{1, 1, 1, true, true, false}, {3, 2, 0, false, false, false}}},
		}}},
	})
	covSub, _ := json.Marshal(map[string]any{
		"type": "llvm.coverage.json.export",
		"data": []any{map[string]any{"files": []any{
			map[string]any{"filename": aLib, "segments": [][]any{{1, 1, 0, true, true, false}, {3, 2, 0, false, false, false}, {4, 1, 1, true, true, false}, {6, 2, 0, false, false, false}}},
			map[string]any{"filename": bLib, "segments": [][]any{{1, 1, 0, true, true, false}, {3, 2, 0, false, false, false}}},
		}}},
	})

	spec := fakeRustSpec{
		Targets: map[string]fakeTargetSpec{
			"b::lib": {
				DepFiles: map[string]string{
					"a-111.d": "a-111.d: crates/a/src/lib.rs\n",
					"b-222.d": "b-222.d: crates/b/src/lib.rs\n",
				},
				Artifacts: []fakeArtifact{
					{PackageID: "path+file://" + filepath.Dir(aToml), ManifestPath: aToml, TargetKind: []string{"lib"}, TargetName: "a", TargetSrc: aLib, ProfileTest: false, RelFilenames: []string{"liba-111.rlib"}},
					{PackageID: "path+file://" + filepath.Dir(bToml), ManifestPath: bToml, TargetKind: []string{"lib"}, TargetName: "b", TargetSrc: bLib, ProfileTest: true, RelFilenames: []string{"b-222"}, HasExe: true},
				},
				ListOutput: "tests::t_add: test\ntests::t_sub: test\ntests::t_ign: test\ntests::t_fail: test\n",
			},
		},
		Tests: map[string]fakeTestSpec{
			"tests::t_add":  {ExitCode: 0, Output: "running 1 test\ntest tests::t_add ... ok\n", WriteProfraw: true, CovJSON: string(covAdd)},
			"tests::t_sub":  {ExitCode: 0, Output: "running 1 test\ntest tests::t_sub ... ok\n", WriteProfraw: true, CovJSON: string(covSub)},
			"tests::t_ign":  {ExitCode: 0, Output: "running 1 test\ntest tests::t_ign ... ignored\n", WriteProfraw: true, CovJSON: string(covSub)},
			"tests::t_fail": {ExitCode: 101, Output: "running 1 test\ntest tests::t_fail ... FAILED\n", WriteProfraw: true, CovJSON: string(covSub)},
		},
	}
	cargoExe, specFile := setupFakeToolchain(t, spec, true)
	extra := []string{"BGRAPH_FAKE_RUST_SPEC=" + specFile}
	probe, err := RunProbe(context.Background(), cargoExe, root, extra)
	if err != nil {
		t.Fatal(err)
	}
	u := Unit{ID: "crates/b::lib", Dir: "crates/b", Package: "b", Kind: rust.KindLib}
	targets, outs, err := Collect(context.Background(), RunOptions{
		Cargo: cargoExe, Probe: probe, Root: root, TmpDir: t.TempDir(), Timeout: 30 * time.Second, Jobs: 2, Env: extra,
	}, []Unit{u})
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Err != "" || len(targets[0].Names) != 4 {
		t.Fatalf("targets: %+v", targets)
	}
	// Verify liba-111.rlib's a-111.d resolved crates/a/src/lib.rs into target.Files!
	if !slices.Contains(targets[0].Files, slash(aLib)) || !slices.Contains(targets[0].Files, slash(bLib)) {
		t.Fatalf("compiled files missing dep-info sources: %v", targets[0].Files)
	}
	tr := memTree(map[string]string{
		"Cargo.toml":          "[workspace]\nmembers = [\"crates/a\", \"crates/b\"]\n",
		"crates/a/Cargo.toml": "[package]\nname = \"a\"\nversion = \"0.1.0\"\n",
		"crates/a/src/lib.rs": "pub fn add(x: i32) -> i32 {\n    x + 1\n}\npub fn sub(x: i32) -> i32 {\n    x - 1\n}\n",
		"crates/b/Cargo.toml": "[package]\nname = \"b\"\nversion = \"0.1.0\"\n[dependencies]\na = { path = \"../a\" }\n",
		"crates/b/src/lib.rs": "pub fn call_add() -> i32 {\n    a::add(1)\n}\n",
	})
	byUnit := map[string]Outcome{}
	for _, o := range outs {
		byUnit[o.Unit] = o
	}
	rAdd := RecordOf(byUnit["crates/b::lib#tests::t_add"], tr, root, "env", "head", time.Now(), nil)
	if !rAdd.Complete || !rAdd.Pass || rAdd.LineCov["crates/a/src/lib.rs"] != "1-3|4-6" {
		t.Fatalf("t_add record: %+v", rAdd)
	}
	rIgn := RecordOf(byUnit["crates/b::lib#tests::t_ign"], tr, root, "env", "head", time.Now(), nil)
	if rIgn.Complete || !strings.Contains(rIgn.Incomplete, "test ignored") {
		t.Fatalf("t_ign record must be incomplete: %+v", rIgn)
	}
	rFail := RecordOf(byUnit["crates/b::lib#tests::t_fail"], tr, root, "env", "head", time.Now(), nil)
	if rFail.Pass {
		t.Fatalf("t_fail record must have Pass=false: %+v", rFail)
	}
	lRec := ListRecordOf(targets[0], tr, root, "env", "head", time.Now(), nil)
	if !lRec.Complete || !slices.Equal(lRec.Classes, []string{"tests::t_add", "tests::t_fail", "tests::t_ign", "tests::t_sub"}) {
		t.Fatalf("list record: %+v", lRec)
	}
}

func TestCollectTimeoutsAndToolErrors(t *testing.T) {
	root := t.TempDir()
	toml := filepath.Join(root, "Cargo.toml")
	lib := filepath.Join(root, "src", "lib.rs")
	_ = os.MkdirAll(filepath.Dir(lib), 0o755)
	_ = os.WriteFile(toml, []byte("[package]\nname = \"demo\"\n"), 0o644)
	_ = os.WriteFile(lib, []byte("pub fn f() -> i32 { 1 }\n"), 0o644)

	// 1. Timeout kills test and sets TimedOut=true.
	spec := fakeRustSpec{
		Targets: map[string]fakeTargetSpec{
			"demo::lib": {
				Artifacts:  []fakeArtifact{{PackageID: "path+file://" + root, ManifestPath: toml, TargetKind: []string{"lib"}, TargetName: "demo", TargetSrc: lib, ProfileTest: true, HasExe: true}},
				ListOutput: "t_slow: test\n",
			},
		},
		Tests: map[string]fakeTestSpec{
			"t_slow": {SleepMs: 5000, Output: "running 1 test\n", WriteProfraw: false},
		},
	}
	cargoExe, specFile := setupFakeToolchain(t, spec, true)
	extra := []string{"BGRAPH_FAKE_RUST_SPEC=" + specFile}
	probe, err := RunProbe(context.Background(), cargoExe, root, extra)
	if err != nil {
		t.Fatal(err)
	}
	_, outs, err := Collect(context.Background(), RunOptions{
		Cargo: cargoExe, Probe: probe, Root: root, TmpDir: t.TempDir(), Timeout: 400 * time.Millisecond, Jobs: 1, Env: extra,
	}, []Unit{{ID: ".::lib", Dir: ".", Package: "demo", Kind: rust.KindLib}})
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 1 || !outs[0].TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", outs)
	}

	// 2. llvm-profdata failure marks outcome incomplete cleanly.
	spec.ProfdataFail = "version mismatch"
	spec.Tests["t_slow"] = fakeTestSpec{Output: "running 1 test\ntest t_slow ... ok\n", WriteProfraw: true}
	cargoExe2, specFile2 := setupFakeToolchain(t, spec, true)
	extra2 := []string{"BGRAPH_FAKE_RUST_SPEC=" + specFile2}
	probe2, _ := RunProbe(context.Background(), cargoExe2, root, extra2)
	_, outs2, err := Collect(context.Background(), RunOptions{
		Cargo: cargoExe2, Probe: probe2, Root: root, TmpDir: t.TempDir(), Timeout: 10 * time.Second, Jobs: 1, Env: extra2,
	}, []Unit{{ID: ".::lib", Dir: ".", Package: "demo", Kind: rust.KindLib}})
	if err != nil || len(outs2) != 1 || len(outs2[0].Incomplete) == 0 || !strings.Contains(outs2[0].Incomplete[0], "llvm-profdata merge") {
		t.Fatalf("expected llvm-profdata incomplete, got err=%v outs=%+v", err, outs2)
	}

	// 3. Custom harness --list output fails target cleanly with error message.
	spec.ProfdataFail = ""
	tgSpec := spec.Targets["demo::lib"]
	tgSpec.ListOutput = "custom test runner: 3 tests\n"
	spec.Targets["demo::lib"] = tgSpec
	cargoExe3, specFile3 := setupFakeToolchain(t, spec, true)
	extra3 := []string{"BGRAPH_FAKE_RUST_SPEC=" + specFile3}
	probe3, _ := RunProbe(context.Background(), cargoExe3, root, extra3)
	tgs3, outs3, err := Collect(context.Background(), RunOptions{
		Cargo: cargoExe3, Probe: probe3, Root: root, TmpDir: t.TempDir(), Timeout: 10 * time.Second, Jobs: 1, Env: extra3,
	}, []Unit{{ID: ".::lib", Dir: ".", Package: "demo", Kind: rust.KindLib}})
	if err != nil || len(outs3) != 0 || len(tgs3) != 1 || !strings.Contains(tgs3[0].Err, "custom test harness") {
		t.Fatalf("expected custom harness error, got err=%v tgs=%+v outs=%+v", err, tgs3, outs3)
	}
}

func TestCollectMissingDepInfoLegacyPathIDAndLargeOutput(t *testing.T) {
	root := t.TempDir()
	toml := filepath.Join(root, "Cargo.toml")
	lib := filepath.Join(root, "src", "lib.rs")
	_ = os.MkdirAll(filepath.Dir(lib), 0o755)
	_ = os.WriteFile(toml, []byte("[package]\nname = \"demo\"\n"), 0o644)
	_ = os.WriteFile(lib, []byte("pub fn f() -> i32 {\n    1\n}\n"), 0o644)

	covOK, _ := json.Marshal(map[string]any{
		"type": "llvm.coverage.json.export",
		"data": []any{map[string]any{"files": []any{
			map[string]any{"filename": lib, "segments": [][]any{{1, 1, 1, true, true, false}, {3, 2, 0, false, false, false}}},
		}}},
	})
	tr := memTree(map[string]string{
		"Cargo.toml": "[package]\nname = \"demo\"\n",
		"src/lib.rs": "pub fn f() -> i32 {\n    1\n}\n",
	})

	// 1. Missing .d dep-info for an in-repo non-custom-build artifact + pre-1.77 external path package_id must mark records incomplete.
	specMissing := fakeRustSpec{
		Targets: map[string]fakeTargetSpec{
			"demo::lib": {
				Artifacts: []fakeArtifact{
					{PackageID: "ext 0.1.0 (path+file:///outside/ext)", ManifestPath: "/outside/ext/Cargo.toml", TargetKind: []string{"lib"}, TargetName: "ext", TargetSrc: "/outside/ext/src/lib.rs"},
					{PackageID: "demo 0.1.0 (path+file://" + root + ")", ManifestPath: toml, TargetKind: []string{"lib"}, TargetName: "demo", TargetSrc: lib, ProfileTest: true, RelFilenames: []string{"demo-999"}, HasExe: true},
				},
				ListOutput: "t_one: test\n",
			},
		},
		Tests: map[string]fakeTestSpec{
			"t_one": {Output: "running 1 test\ntest t_one ... ok\n", WriteProfraw: true, CovJSON: string(covOK)},
		},
	}
	cargo1, specFile1 := setupFakeToolchain(t, specMissing, true)
	extra1 := []string{"BGRAPH_FAKE_RUST_SPEC=" + specFile1}
	probe1, err := RunProbe(context.Background(), cargo1, root, extra1)
	if err != nil {
		t.Fatal(err)
	}
	tgs1, outs1, err := Collect(context.Background(), RunOptions{
		Cargo: cargo1, Probe: probe1, Root: root, TmpDir: t.TempDir(), Timeout: 10 * time.Second, Jobs: 1, Env: extra1,
	}, []Unit{{ID: ".::lib", Dir: ".", Package: "demo", Kind: rust.KindLib}})
	if err != nil || len(outs1) != 1 || len(tgs1) != 1 {
		t.Fatalf("collect: err=%v tgs=%+v outs=%+v", err, tgs1, outs1)
	}
	r1 := RecordOf(outs1[0], tr, root, "env", "head", time.Now(), nil)
	if r1.Complete || !strings.Contains(r1.Incomplete, "missing dep-info (.d)") || !strings.Contains(r1.Incomplete, "outside the repository") {
		t.Fatalf("expected missing dep-info and legacy path+ outside incomplete reasons, got %+v", r1)
	}
	l1 := ListRecordOf(tgs1[0], tr, root, "env", "head", time.Now(), nil)
	if l1.Complete || !strings.Contains(l1.Incomplete, "missing dep-info (.d)") || !strings.Contains(l1.Incomplete, "outside the repository") {
		t.Fatalf("list record must also reflect missing dep-info and outside dep, got %+v", l1)
	}

	// 2. Test emitting >256 KiB before libtest's trailing verdict line keeps its verdict via o.Tail.
	noisyOut := strings.Repeat("log line padding 0123456789abcdef\n", 9000) + "running 1 test\ntest t_noisy ... ok\n"
	specNoisy := fakeRustSpec{
		Targets: map[string]fakeTargetSpec{
			"demo::lib": {
				DepFiles: map[string]string{"demo-1.d": "demo-1.d: src/lib.rs\n"},
				Artifacts: []fakeArtifact{
					{PackageID: "path+file://" + root, ManifestPath: toml, TargetKind: []string{"lib"}, TargetName: "demo", TargetSrc: lib, ProfileTest: true, RelFilenames: []string{"demo-1"}, HasExe: true},
				},
				ListOutput: "t_noisy: test\n",
			},
		},
		Tests: map[string]fakeTestSpec{
			"t_noisy": {Output: noisyOut, WriteProfraw: true, CovJSON: string(covOK)},
		},
	}
	cargo2, specFile2 := setupFakeToolchain(t, specNoisy, true)
	extra2 := []string{"BGRAPH_FAKE_RUST_SPEC=" + specFile2}
	probe2, _ := RunProbe(context.Background(), cargo2, root, extra2)
	_, outs2, err := Collect(context.Background(), RunOptions{
		Cargo: cargo2, Probe: probe2, Root: root, TmpDir: t.TempDir(), Timeout: 10 * time.Second, Jobs: 1, Env: extra2,
	}, []Unit{{ID: ".::lib", Dir: ".", Package: "demo", Kind: rust.KindLib}})
	if err != nil || len(outs2) != 1 || !outs2[0].Ran {
		t.Fatalf("expected Ran=true after >256 KiB stdout, got err=%v outs=%+v", err, outs2)
	}
	r2 := RecordOf(outs2[0], tr, root, "env", "head", time.Now(), nil)
	if !r2.Complete || !r2.Pass {
		t.Fatalf("noisy test must produce complete passing record, got %+v", r2)
	}
}

// TestRealRustcInstrumentCoverageNoRepoPollution compiles a real `-C instrument-coverage` Rust test binary (skipped when rustc
// is absent) and verifies that running `--list --format=terse` with LLVM_PROFILE_FILE=<discard> writes zero .profraw
// files into the repository working directory.
func TestRealRustcInstrumentCoverageNoRepoPollution(t *testing.T) {
	rustc, err := exec.LookPath("rustc")
	if err != nil {
		t.Skip("no rustc on PATH")
	}
	repoDir := t.TempDir()
	tmpDir := t.TempDir()
	scratchDir := filepath.Join(tmpDir, "scratch")
	if err := os.MkdirAll(scratchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(repoDir, "lib.rs")
	if err := os.WriteFile(src, []byte("pub fn add(a: i32, b: i32) -> i32 { a + b }\n#[test] fn t_add() { assert_eq!(add(1, 2), 3); }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(tmpDir, "real-testbin"+exeSuffix())
	build := exec.Command(rustc, "--test", "-C", "instrument-coverage", src, "-o", bin)
	build.Dir = repoDir
	build.Env = append(rustEnv(nil), "LLVM_PROFILE_FILE="+filepath.Join(scratchDir, "build-%p-%m.profraw"))
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("rustc --test -C instrument-coverage: %v\n%s", err, out)
	}
	discard := filepath.Join(scratchDir, "discard-%p-%m.profraw")
	list := exec.Command(bin, "--list", "--format=terse")
	list.Dir = repoDir
	list.Env = append(rustEnv(nil), "LLVM_PROFILE_FILE="+discard)
	out, err := list.CombinedOutput()
	if err != nil {
		t.Fatalf("--list failed: %v\n%s", err, out)
	}
	names, err := ParseTestList(string(out))
	if err != nil || !slices.Equal(names, []string{"t_add"}) {
		t.Fatalf("ParseTestList = %v, %v", names, err)
	}
	ents, err := os.ReadDir(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".profraw") {
			t.Fatalf("repo working directory polluted with %s", e.Name())
		}
	}
	scratchEnts, err := os.ReadDir(scratchDir)
	if err != nil {
		t.Fatal(err)
	}
	foundScratch := false
	for _, e := range scratchEnts {
		if strings.HasPrefix(e.Name(), "discard-") && strings.HasSuffix(e.Name(), ".profraw") {
			foundScratch = true
		}
	}
	if !foundScratch {
		t.Fatalf("expected discard-*.profraw in scratch dir, found %v", scratchEnts)
	}
}

// Test functions run through `cargo test <selection> -- --exact <name>`: the test process gets the environment Cargo gives it
// (here CARGO_PKG_VERSION, which a bare run of the binary lacks), and a run in which Cargo rebuilt an artifact is not used.
func TestCollectRunsThroughCargo(t *testing.T) {
	root := t.TempDir()
	toml := filepath.Join(root, "Cargo.toml")
	lib := filepath.Join(root, "src", "lib.rs")
	_ = os.MkdirAll(filepath.Dir(lib), 0o755)
	_ = os.WriteFile(toml, []byte("[package]\nname = \"demo\"\n"), 0o644)
	_ = os.WriteFile(lib, []byte("pub fn f() -> i32 {\n    1\n}\n"), 0o644)
	covOK, _ := json.Marshal(map[string]any{
		"type": "llvm.coverage.json.export",
		"data": []any{map[string]any{"files": []any{
			map[string]any{"filename": lib, "segments": [][]any{{1, 1, 1, true, true, false}, {3, 2, 0, false, false, false}}},
		}}},
	})
	collect := func(t *testing.T, tg fakeTargetSpec) ([]*Target, []Outcome) {
		tg.DepFiles = map[string]string{"demo-1.d": "demo-1.d: src/lib.rs\n"}
		tg.Artifacts = []fakeArtifact{{PackageID: "path+file://" + root, ManifestPath: toml, TargetKind: []string{"lib"}, TargetName: "demo", TargetSrc: lib, ProfileTest: true, RelFilenames: []string{"demo-1"}, HasExe: true}}
		tg.ListOutput = "t_env: test\n"
		spec := fakeRustSpec{
			Targets: map[string]fakeTargetSpec{"demo::lib": tg},
			Tests:   map[string]fakeTestSpec{"t_env": {Output: "running 1 test\ntest t_env ... ok\n", WriteProfraw: true, CovJSON: string(covOK)}},
		}
		cargo, specFile := setupFakeToolchain(t, spec, true)
		extra := []string{"BGRAPH_FAKE_RUST_SPEC=" + specFile}
		probe, err := RunProbe(context.Background(), cargo, root, extra)
		if err != nil {
			t.Fatal(err)
		}
		tgs, outs, err := Collect(context.Background(), RunOptions{
			Cargo: cargo, Probe: probe, Root: root, TmpDir: t.TempDir(), Timeout: 10 * time.Second, Jobs: 1, Env: extra,
		}, []Unit{{ID: ".::lib", Dir: ".", Package: "demo", Kind: rust.KindLib}})
		if err != nil {
			t.Fatal(err)
		}
		return tgs, outs
	}
	t.Run("cargo environment", func(t *testing.T) {
		_, outs := collect(t, fakeTargetSpec{RunEnv: []string{"CARGO_PKG_VERSION=0.1.0"}})
		if len(outs) != 1 || !outs[0].Ran || outs[0].Exit != 0 || outs[0].Err != "" {
			t.Fatalf("outcomes %+v", outs)
		}
	})
	t.Run("rebuilt", func(t *testing.T) {
		tgs, outs := collect(t, fakeTargetSpec{Rebuild: true})
		if len(tgs) != 1 || !strings.Contains(tgs[0].Err, "cargo rebuilt") || len(outs) != 0 {
			t.Fatalf("targets %+v outcomes %+v", tgs, outs)
		}
	})
}

func TestCargoRunOutput(t *testing.T) {
	out := "{\"reason\":\"compiler-artifact\",\"fresh\":true,\"target\":{\"name\":\"demo\"}}\nrunning 1 test\ntest a ... ok\n{\"reason\":\"build-finished\",\"success\":true}\n"
	got, why := cargoRunOutput(out)
	if why != "" || got != "running 1 test\ntest a ... ok\n" {
		t.Fatalf("got %q, %q", got, why)
	}
	if _, why := cargoRunOutput("{\"reason\":\"compiler-artifact\",\"fresh\":false,\"target\":{\"name\":\"demo\"}}\n"); !strings.Contains(why, "rebuilt demo") {
		t.Fatalf("why = %q", why)
	}
}

func TestRepoSourceFile(t *testing.T) {
	for _, tc := range []struct {
		p    string
		want bool
	}{
		{"/home/u/target/repo/src/lib.rs", true}, // repository checked out under a directory named target
		{"/home/u/target/repo/crates/a/src/x.rs", true},
		{"/home/u/target/repo/vendor/dep/src/lib.rs", false},
		{"/home/u/target/repo/target/debug/build/x/out/gen.rs", false},
		{"/home/u/target/repo/Cargo.toml", false},
		{"/elsewhere/src/lib.rs", false},
	} {
		if got := repoSourceFile(tc.p, "/home/u/target/repo"); got != tc.want {
			t.Errorf("repoSourceFile(%q) = %v, want %v", tc.p, got, tc.want)
		}
	}
	if !repoSourceFile("/real/vendor/repo/src/lib.rs", "/link/repo", "/real/vendor/repo") {
		t.Error("real root under vendor/ must keep its sources")
	}
}
