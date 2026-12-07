// Package rustdyn is the Rust part of the dynamic layer: per-test-function records of what each test function of a Cargo target
// executed (one instrumented test binary built once per target with `cargo test --no-run` and `-C instrument-coverage`, each test
// function run alone in a fresh process tree with `LLVM_PROFILE_FILE`, merged with `llvm-profdata` and exported with `llvm-cov`),
// a test-list record per target, and the guards and narrowing that run only the test functions of a selected Cargo target that
// executed a changed function. Compilation is never narrowed: a target with no kept test function still runs `cargo test --no-run`.
package rustdyn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/tree"
)

// Eco is the ecosystem name of the records (internal/eco/rust.Name).
const Eco = "rust"

// CollectorID identifies the collector and its record format: bump it whenever what the collector observes or writes changes
// (records of other versions are not used).
const CollectorID = "rust-llvm-cov-2"

// ResolveCargo turns the configured cargo command into an executable path: a name without separator is looked up on PATH,
// anything else is relative to the repo root. Empty: "cargo".
func ResolveCargo(root, configured string) (string, error) {
	if configured == "" {
		configured = "cargo"
	}
	return resolveTool(root, configured)
}

func resolveTool(root, configured string) (string, error) {
	if !strings.ContainsAny(configured, `/\`) {
		return exec.LookPath(configured)
	}
	p := configured
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, filepath.FromSlash(p))
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("%s is a directory", p)
	}
	return p, nil
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// resolveRustc finds the rustc executable matching cargoExe: RUSTC env var first (as Cargo itself honours), then a sibling of
// cargoExe, then PATH.
func resolveRustc(cargoExe, root string, extra []string) (string, error) {
	if v, ok := lookupEnv("RUSTC", extra); ok && strings.TrimSpace(v) != "" {
		return resolveTool(root, strings.TrimSpace(v))
	}
	if dir := filepath.Dir(cargoExe); dir != "" && dir != "." {
		cand := filepath.Join(dir, "rustc"+exeSuffix())
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	return exec.LookPath("rustc")
}

// findLLVMTool finds llvm-profdata or llvm-cov: rustc's sysroot llvm-tools directory first (guaranteed LLVM version match), then
// alongside cargoExe, then PATH. A tool from PATH (a system LLVM install, as on GitHub's Windows runners) is used only when its
// LLVM major version equals rustc's (llvmVersion, from `rustc -vV`): the raw profile format changes across LLVM majors, so a
// mismatched llvm-profdata fails to merge or misreads the counters. versionOf runs `<tool> --version`.
func findLLVMTool(name, cargoDir, sysroot, host, llvmVersion string, versionOf func(string) string) string {
	suf := exeSuffix()
	var cands []string
	if sysroot != "" && host != "" {
		cands = append(cands, filepath.Join(sysroot, "lib", "rustlib", host, "bin", name+suf))
	}
	if cargoDir != "" && cargoDir != "." {
		cands = append(cands, filepath.Join(cargoDir, name+suf))
	}
	for _, p := range cands {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		want := llvmMajor(llvmVersion)
		if want != "" && versionOf != nil && llvmMajor(llvmToolVersion(versionOf(p))) == want {
			return p
		}
	}
	return ""
}

// llvmToolVersion extracts the version from `llvm-profdata --version` / `llvm-cov --version` output ("LLVM version 19.1.7").
func llvmToolVersion(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if _, v, ok := strings.Cut(strings.TrimSpace(l), "LLVM version "); ok {
			if f := strings.Fields(v); len(f) > 0 {
				return f[0]
			}
		}
	}
	return ""
}

// llvmMajor returns the major component of an LLVM version ("19.1.7" -> "19"; "" when absent).
func llvmMajor(v string) string {
	major, _, _ := strings.Cut(strings.TrimSpace(v), ".")
	for _, r := range major {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return major
}

// Probe describes the Cargo and rustc toolchain probed from the repository root.
type Probe struct {
	CargoVersion string
	RustcVersion string
	RustcMeta    map[string]string
	Host         string
	Sysroot      string // not fingerprinted: where the toolchain is installed, not what it is
	Rustc        string // resolved executable path (not fingerprinted)
	LLVMProfdata string // resolved llvm-profdata path (empty when llvm-tools is absent)
	LLVMCov      string // resolved llvm-cov path (empty when llvm-tools is absent)
}

// Lines returns the deterministic fingerprint lines of the probe. Installation paths (Sysroot, Rustc, LLVM*) are left out so
// that the same toolchain installed elsewhere (CI versus developer machine) produces the same fingerprint.
func (p Probe) Lines() []string {
	out := []string{
		"cargo " + p.CargoVersion,
		"rustc " + p.RustcVersion,
	}
	for _, k := range []string{"commit-hash", "host", "release", "LLVM version"} {
		if v := p.RustcMeta[k]; v != "" {
			out = append(out, "rustc "+k+"="+v)
		}
	}
	return out
}

// Check reports whether p has the LLVM coverage tools required for recording (`llvm-profdata` and `llvm-cov`). Selection time
// does not need them (imported records only need the fingerprint from cargo/rustc).
func Check(p Probe) string {
	var missing []string
	if p.LLVMProfdata == "" {
		missing = append(missing, "llvm-profdata")
	}
	if p.LLVMCov == "" {
		missing = append(missing, "llvm-cov")
	}
	if len(missing) == 0 {
		return ""
	}
	where := "PATH"
	if p.Sysroot != "" && p.Host != "" {
		where = filepath.Join(p.Sysroot, "lib", "rustlib", p.Host, "bin") + " or PATH"
	}
	return fmt.Sprintf("missing %s (looked in %s): install with `rustup component add llvm-tools-preview`",
		strings.Join(missing, " and "), where)
}

// RunProbe probes cargoExe and its matching rustc from dir, in the process environment plus extra (KEY=VALUE, last wins).
func RunProbe(ctx context.Context, cargoExe, dir string, extra []string) (Probe, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	env := rustEnv(extra)
	run := func(exe string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Dir = dir
		cmd.Env = env
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("%s %s: %v %s", exe, strings.Join(args, " "), err, firstN(strings.TrimSpace(errb.String()+" "+out.String()), 300))
		}
		return strings.TrimSpace(out.String()), nil
	}
	cargoVer, err := run(cargoExe, "--version")
	if err != nil {
		return Probe{}, err
	}
	if cargoVer == "" {
		return Probe{}, fmt.Errorf("%s --version: empty output", cargoExe)
	}
	rustcExe, err := resolveRustc(cargoExe, dir, extra)
	if err != nil {
		return Probe{}, fmt.Errorf("rustc: %w", err)
	}
	verbose, err := run(rustcExe, "--version", "--verbose")
	if err != nil {
		return Probe{}, err
	}
	verLine, meta := parseRustcVerbose(verbose)
	if verLine == "" || meta["host"] == "" {
		return Probe{}, fmt.Errorf("%s --version --verbose: unexpected output %q", rustcExe, firstN(verbose, 200))
	}
	sysroot, err := run(rustcExe, "--print", "sysroot")
	if err != nil {
		return Probe{}, err
	}
	cargoDir := filepath.Dir(cargoExe)
	toolVersion := func(p string) string { out, _ := run(p, "--version"); return out }
	host := meta["host"]
	return Probe{
		CargoVersion: firstLine(cargoVer),
		RustcVersion: verLine,
		RustcMeta:    meta,
		Host:         host,
		Sysroot:      firstLine(sysroot),
		Rustc:        rustcExe,
		LLVMProfdata: findLLVMTool("llvm-profdata", cargoDir, firstLine(sysroot), host, meta["LLVM version"], toolVersion),
		LLVMCov:      findLLVMTool("llvm-cov", cargoDir, firstLine(sysroot), host, meta["LLVM version"], toolVersion),
	}, nil
}

func parseRustcVerbose(s string) (first string, meta map[string]string) {
	meta = map[string]string{}
	for _, raw := range strings.Split(s, "\n") {
		l := strings.TrimSpace(raw)
		if l == "" {
			continue
		}
		if first == "" {
			first = l
			continue
		}
		if k, v, ok := strings.Cut(l, ":"); ok {
			meta[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return first, meta
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(l)
}

func firstN(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ProbeCache caches RunProbe per executable path, modification time, directory and extra environment.
type ProbeCache struct {
	mu sync.Mutex
	m  map[string]Probe
}

// Get returns the probe of cargoExe run from dir with extra, running it when its path, mtime or toolchain selectors change.
func (c *ProbeCache) Get(ctx context.Context, cargoExe, dir string, extra []string) (Probe, error) {
	st, err := os.Stat(cargoExe)
	if err != nil {
		return Probe{}, err
	}
	rustcVar, _ := lookupEnv("RUSTC", extra)
	tcVar, _ := lookupEnv("RUSTUP_TOOLCHAIN", extra)
	key := cargoExe + "\x00" + st.ModTime().UTC().Format(time.RFC3339Nano) + "\x00" + dir + "\x00" +
		rustcVar + "\x00" + tcVar + "\x00" + strings.Join(extra, "\x00")
	c.mu.Lock()
	if v, ok := c.m[key]; ok {
		c.mu.Unlock()
		return v, nil
	}
	c.mu.Unlock()
	v, err := RunProbe(ctx, cargoExe, dir, extra)
	if err != nil {
		return Probe{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]Probe{}
	}
	c.m[key] = v
	return v, nil
}

// fixedEnvVars are the environment variables that change how Cargo or rustc builds or links a test binary.
var fixedEnvVars = []string{
	"RUSTFLAGS", "CARGO_ENCODED_RUSTFLAGS", "CARGO_BUILD_TARGET", "CARGO_BUILD_RUSTFLAGS",
	"RUSTUP_TOOLCHAIN", "RUSTC", "RUSTC_WRAPPER", "RUSTC_WORKSPACE_WRAPPER", "CARGO_INCREMENTAL",
	"CC", "CXX", "CFLAGS", "CXXFLAGS", "LDFLAGS", "PKG_CONFIG", "PKG_CONFIG_PATH", "PKG_CONFIG_SYSROOT_DIR",
	"TARGET",
}

func isBuildEnvKey(k string) bool {
	u := k
	if runtime.GOOS == "windows" {
		u = strings.ToUpper(k)
	}
	for _, f := range fixedEnvVars {
		if u == f {
			return true
		}
	}
	if strings.HasPrefix(u, "CARGO_PROFILE_") || strings.HasPrefix(u, "CARGO_CFG_") || strings.HasPrefix(u, "CARGO_UNSTABLE_") {
		return true
	}
	if strings.HasPrefix(u, "CARGO_TARGET_") && u != "CARGO_TARGET_DIR" &&
		(strings.HasSuffix(u, "_RUSTFLAGS") || strings.HasSuffix(u, "_LINKER") || strings.HasSuffix(u, "_RUNNER")) {
		return true
	}
	return false
}

// lookupEnv returns the value of k in the process environment plus extra (the last setting wins; names ignore case on Windows).
func lookupEnv(k string, extra []string) (string, bool) {
	v, ok := os.LookupEnv(k)
	for _, kv := range extra {
		if n, val, found := strings.Cut(kv, "="); found && (n == k || runtime.GOOS == "windows" && strings.EqualFold(n, k)) {
			v, ok = val, true
		}
	}
	return v, ok
}

// envVarLines returns the sorted build-affecting environment variables visible to Cargo and test processes.
func envVarLines(extra []string) []string {
	merged := map[string]string{}
	add := func(kv string) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !isBuildEnvKey(k) {
			return
		}
		if runtime.GOOS == "windows" {
			k = strings.ToUpper(k)
		}
		merged[k] = v
	}
	for _, kv := range os.Environ() {
		add(kv)
	}
	for _, kv := range extra {
		add(kv)
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, "env "+k+"="+v)
	}
	sort.Strings(out)
	return out
}

// Fingerprint is the environment fingerprint of the Rust layer: the collector, the cargo/rustc probe, the build-affecting
// environment variables, the recording's extra build arguments, and the untracked lockfiles (LockFiles). Selection uses no extra
// build arguments (bgraph's `cargo test` commands carry none beyond runner_args, which are mixed via mixEnv), so records made with
// --build-args are usable only when recorded under matching flags. Crate dependency state is pinned in each record's dependencies
// (Cargo.toml, a tracked Cargo.lock, .cargo/config.toml), whose changes the guard refuses; an untracked Cargo.lock, which no diff
// shows, is pinned here instead.
func Fingerprint(p Probe, buildArgs, extra []string, locks map[string]string) string {
	lines := append(p.Lines(), envVarLines(extra)...)
	if len(buildArgs) > 0 {
		lines = append(lines, "build-args "+strings.Join(buildArgs, "\x1f"))
	}
	return dynamic.Fingerprint(CollectorID, lines, locks)
}

// LockFiles returns the digests of the untracked Cargo.lock files on disk under root that govern the packages of t (the nearest
// Cargo.lock in a package's directory or an ancestor; manifests under a target/ directory are build output). Libraries often do
// not commit Cargo.lock: their tests run with the dependency versions resolved on disk, which a change of the lockfile alters
// without any diff, so its content keys the environment. A package governed by neither a tracked nor an on-disk lockfile is an
// error: its dependency versions are not pinned until cargo resolves them (`cargo generate-lockfile`); Unpinned lists them.
func LockFiles(root string, t tree.Tree) (map[string]string, error) {
	locks, unpinned := lockFiles(root, t)
	if len(unpinned) > 0 {
		return nil, fmt.Errorf("%s: no Cargo.lock tracked or on disk (run cargo generate-lockfile): the dependency versions of its tests are not pinned", unpinned[0])
	}
	return locks, nil
}

// Unpinned returns the manifests of t's packages that no tracked or on-disk Cargo.lock governs.
func Unpinned(root string, t tree.Tree) []string {
	_, unpinned := lockFiles(root, t)
	return unpinned
}

func lockFiles(root string, t tree.Tree) (map[string]string, []string) {
	var unpinned []string
	out := map[string]string{}
	seen := map[string]bool{}
	for _, f := range t.Files() {
		if path.Base(f) != "Cargo.toml" || slices.Contains(strings.Split(path.Dir(f), "/"), "target") {
			continue
		}
		d := path.Dir(f)
		if seen[d] {
			continue
		}
		seen[d] = true
		found := false
		for dir := d; ; dir = path.Dir(dir) {
			rel := path.Join(dir, "Cargo.lock")
			if t.Has(rel) {
				found = true // tracked: pinned by the records' dependencies, and a change is refused by the guard
				break
			}
			if b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))); err == nil {
				h := sha256.Sum256(b)
				out[rel] = hex.EncodeToString(h[:])
				found = true
				break
			}
			if dir == "." {
				break
			}
		}
		if !found {
			unpinned = append(unpinned, f)
		}
	}
	slices.Sort(unpinned)
	return out, unpinned
}

// rustEnv returns the environment of cargo/rustc/test processes, stripping LLVM_PROFILE_FILE so the collector controls where
// each isolated test writes its coverage profile.
func rustEnv(extra []string) []string {
	var out []string
	for _, kv := range append(os.Environ(), extra...) {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "LLVM_PROFILE_FILE") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// forbiddenBuildFlags are flags the collector sets itself or that conflict with per-target building.
var forbiddenBuildFlags = map[string]bool{
	"--no-run":         true,
	"--message-format": true,
	"--target-dir":     true,
	"--doc":            true,
	"--lib":            true,
	"--bin":            true,
	"--bins":           true,
	"--test":           true,
	"--tests":          true,
	"--bench":          true,
	"--benches":        true,
	"--example":        true,
	"--examples":       true,
	"--all-targets":    true,
	"--workspace":      true,
	"--all":            true,
	"-p":               true,
	"--package":        true,
	"--manifest-path":  true,
	"--list":           true,
	"--exact":          true,
	"--":               true,
}

func hasCoverageRustflag(flags []string) string {
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		val := ""
		switch {
		case f == "-C" && i+1 < len(flags):
			val = flags[i+1]
		case strings.HasPrefix(f, "-C"):
			val = strings.TrimPrefix(f, "-C")
		default:
			val = f
		}
		for _, bad := range []string{"instrument-coverage", "profile-generate", "profile-use"} {
			if strings.Contains(val, bad) {
				return bad
			}
		}
	}
	return ""
}

// CheckFlags returns why the recording cannot run with these build arguments and environment ("" when it can): the collector
// sets target selectors, --no-run, --message-format, --target-dir and -C instrument-coverage itself.
func CheckFlags(buildArgs, extra []string) string {
	for _, a := range buildArgs {
		name, _, _ := strings.Cut(a, "=")
		if forbiddenBuildFlags[name] {
			return "--build-args sets " + a + ": the collector controls target selection, --no-run, --message-format and --target-dir itself"
		}
	}
	if v, ok := lookupEnv("CARGO_ENCODED_RUSTFLAGS", extra); ok && v != "" {
		if bad := hasCoverageRustflag(strings.Split(v, "\x1f")); bad != "" {
			return "CARGO_ENCODED_RUSTFLAGS sets " + bad + ": the collector sets -C instrument-coverage itself"
		}
	}
	for _, k := range []string{"RUSTFLAGS", "CARGO_BUILD_RUSTFLAGS"} {
		if v, ok := lookupEnv(k, extra); ok && v != "" {
			if bad := hasCoverageRustflag(strings.Fields(v)); bad != "" {
				return k + " sets " + bad + ": the collector sets -C instrument-coverage itself"
			}
		}
	}
	return ""
}
