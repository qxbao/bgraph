package rustdyn

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/tree"
)

// A system llvm-profdata on PATH (GitHub's Windows runners ship LLVM) is used only when its LLVM major matches rustc's.
func TestFindLLVMToolPathNeedsMatchingMajor(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "llvm-profdata"+exeSuffix())
	if err := os.WriteFile(tool, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	version := func(out string) func(string) string { return func(string) string { return out } }

	if got := findLLVMTool("llvm-profdata", "", "", "", "19.1.7", version("LLVM (http://llvm.org/):\n  LLVM version 18.1.8\n")); got != "" {
		t.Errorf("LLVM 18 tool for rustc LLVM 19: got %q, want none", got)
	}
	if got := findLLVMTool("llvm-profdata", "", "", "", "", version("LLVM version 19.1.7")); got != "" {
		t.Errorf("unknown rustc LLVM version: got %q, want none", got)
	}
	if got := findLLVMTool("llvm-profdata", "", "", "", "19.1.7", version("Ubuntu LLVM version 19.1.1\n")); got == "" {
		t.Error("matching LLVM 19 tool on PATH was not used")
	}
}

func TestLLVMVersionParsing(t *testing.T) {
	for in, want := range map[string]string{"LLVM version 19.1.7": "19", "  LLVM version 20.0.0git\n": "20", "Homebrew LLVM version 18.1.8": "18", "nothing": ""} {
		if got := llvmMajor(llvmToolVersion(in)); got != want {
			t.Errorf("major(%q) = %q, want %q", in, got, want)
		}
	}
}

// An untracked Cargo.lock on disk keys the environment (libraries often do not commit it); a tracked one is pinned by the records'
// dependencies instead; a package governed by no lockfile at all is not pinned.
func TestLockFiles(t *testing.T) {
	root := t.TempDir()
	write := func(rel, s string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(s), 0o644)
	}
	files := map[string]string{"Cargo.toml": "[workspace]", "crates/a/Cargo.toml": "[package]", "target/package/x/Cargo.toml": "[package]"}
	for k, v := range files {
		write(k, v)
	}
	tr := tree.NewMapTree(files)
	if _, err := LockFiles(root, tr); err == nil || !strings.Contains(err.Error(), "generate-lockfile") {
		t.Fatalf("no lockfile: %v", err)
	}
	write("Cargo.lock", "version = 4\n")
	l1, err := LockFiles(root, tr)
	if err != nil || len(l1) != 1 || l1["Cargo.lock"] == "" {
		t.Fatalf("untracked lock: %v %v", l1, err)
	}
	write("Cargo.lock", "version = 4\n[[package]]\n")
	l2, _ := LockFiles(root, tr)
	if l2["Cargo.lock"] == l1["Cargo.lock"] {
		t.Fatal("the digest must follow the lockfile's content")
	}
	var p Probe
	if Fingerprint(p, nil, nil, l1) == Fingerprint(p, nil, nil, l2) {
		t.Fatal("the fingerprint must follow the untracked lockfile")
	}
	files["Cargo.lock"] = "version = 4\n"
	if l, err := LockFiles(root, tree.NewMapTree(files)); err != nil || len(l) != 0 {
		t.Fatalf("a tracked lockfile is pinned by the records' dependencies: %v %v", l, err)
	}
	if !untrackedLock("crates/Cargo.lock") || untrackedLock("src/lib.rs") || untrackedLock("") {
		t.Fatal("untrackedLock")
	}
}
