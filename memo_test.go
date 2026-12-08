package bgraph

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

func gitRun(t testing.TB, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFiles(t testing.TB, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func commitFiles(t testing.TB, root string, files map[string]string, msg string) string {
	t.Helper()
	writeFiles(t, root, files)
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "commit", "-q", "-m", msg)
	return gitRun(t, root, "rev-parse", "HEAD")
}

func snapshotFiles(t testing.TB, stateDir string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(stateDir, "analysis"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() && filepath.Ext(e.Name()) == snapshotExt {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestMemoEmptyAnalysisSkipAndEquivalence(t *testing.T) {
	root := testRepo(t, map[string]string{
		"go.mod":      "module example.com/demo\n\ngo 1.22\n",
		"a/a.go":      "package a\n\nfunc A() int { return 1 }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { _ = A() }\n",
		"b/b.go":      "package b\n\nfunc B() int { return 2 }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { _ = B() }\n",
	})
	base := gitRun(t, root, "rev-parse", "HEAD")
	head := commitFiles(t, root, map[string]string{
		"a/a.go": "package a\n\nfunc A() int { return 42 }\n",
	}, "change a")

	stateDir := t.TempDir()
	ctx := context.Background()

	// Cold durable run: only Go is non-empty, so only 2 .bgs snapshots (base + head) should be written, not 26.
	ix1, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	sel1, err := ix1.Select(ctx, Change{Base: base, Head: head})
	if err != nil {
		t.Fatal(err)
	}
	ix1.Close()

	snaps := snapshotFiles(t, stateDir)
	if len(snaps) != 2 {
		t.Fatalf("expected 2 non-empty go snapshots on disk, got %d: %v", len(snaps), snaps)
	}
	for _, name := range snaps {
		if !strings.HasPrefix(name, "go-") {
			t.Errorf("unexpected non-go snapshot written for empty ecosystem: %s", name)
		}
	}

	// Fresh Index reloading from disk must match a pure MemoryOnly run identically, and skip Prefetch for both cached commits.
	ix2, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	sel2, err := ix2.Select(ctx, Change{Base: base, Head: head})
	if err != nil {
		t.Fatal(err)
	}
	hits2, misses2 := ix2.cache.Hits, ix2.cache.Misses
	ix2.Close()

	ixMem, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	selMem, err := ixMem.Select(ctx, Change{Base: base, Head: head})
	if err != nil {
		t.Fatal(err)
	}
	ixMem.Close()

	if !reflect.DeepEqual(sel1, selMem) {
		t.Fatalf("cold durable != memory-only:\ndurable: %+v\nmemory:  %+v", sel1, selMem)
	}
	if !reflect.DeepEqual(sel2, selMem) {
		t.Fatalf("warm disk reload != memory-only:\nreload: %+v\nmemory: %+v", sel2, selMem)
	}
	if hits2 != 0 || misses2 != 0 {
		t.Errorf("expected cached commit trees to skip Prefetch/Scan on warm reload, got hits=%d misses=%d", hits2, misses2)
	}
}

func TestMemoMultiCommitRetentionNoBaseEviction(t *testing.T) {
	if maxSnapshots < 200 {
		t.Fatalf("maxSnapshots = %d, expected commit-oriented budget >= 200", maxSnapshots)
	}
	root := testRepo(t, map[string]string{
		"go.mod":         "module example.com/poly\n\ngo 1.22\n",
		"go/a.go":        "package a\nfunc A() int { return 1 }\n",
		"go/a_test.go":   "package a\nimport \"testing\"\nfunc TestA(t *testing.T) { _ = A() }\n",
		"package.json":   `{"name":"poly","devDependencies":{"vitest":"^1.0.0"}}`,
		"js/a.ts":        "export const a = 1\n",
		"js/a.test.ts":   "import { a } from './a'\nconsole.log(a)\n",
		"pyproject.toml": "[project]\nname='poly'\n",
		"py/a.py":        "def a(): return 1\n",
		"py/test_a.py":   "from py.a import a\ndef test_a(): assert a() == 1\n",
		"Cargo.toml":     "[package]\nname='poly'\nversion='0.1.0'\nedition='2021'\n",
		"src/lib.rs":     "pub fn a() -> i32 { 1 }\n#[test] fn t() { assert_eq!(a(), 1); }\n",
	})
	base := gitRun(t, root, "rev-parse", "HEAD")

	// Create 4 distinct heads off base (5 commit trees × 4 non-empty ecos = 20 snapshots, and even 11-eco repos stay well under 220).
	var heads []string
	for i := 2; i <= 5; i++ {
		h := commitFiles(t, root, map[string]string{
			"js/a.ts": "export const a = " + string(rune('0'+i)) + "\n",
		}, "head")
		heads = append(heads, h)
	}

	stateDir := t.TempDir()
	ctx := context.Background()

	// Record base snapshot filenames after first Select.
	ix, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Select(ctx, Change{Base: base, Head: heads[0]}); err != nil {
		t.Fatal(err)
	}
	baseFiles := map[string]bool{}
	for _, e := range Ecosystems(nil) {
		f := ix.memo.snapshotPath(e.Name(), e.Version(), base, "")
		if _, err := os.Stat(f); err == nil {
			baseFiles[filepath.Base(f)] = true
		}
	}
	if len(baseFiles) != 4 {
		t.Fatalf("expected 4 non-empty base snapshots (go, node, python, rust), got %d: %v", len(baseFiles), baseFiles)
	}
	ix.Close()

	// Run fresh Index instances across all remaining heads against base.
	for _, h := range heads[1:] {
		ixH, err := Open(ctx, root, Options{StateDir: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		sel, err := ixH.Select(ctx, Change{Base: base, Head: h})
		if err != nil {
			t.Fatal(err)
		}
		if sel.Scope != model.TierGraph {
			t.Fatalf("head %s: scope = %s, want graph", h[:7], sel.Scope)
		}
		ixH.Close()
	}

	// Verify every base snapshot survived on disk without eviction.
	remaining := map[string]bool{}
	for _, f := range snapshotFiles(t, stateDir) {
		remaining[f] = true
	}
	for bf := range baseFiles {
		if !remaining[bf] {
			t.Errorf("base snapshot %s was evicted after 4 heads", bf)
		}
	}
}

func TestMemoLRUMtimeTouchAndPrune(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "analysis")

	// Empty analyses must not be written.
	emptyFile := filepath.Join(dir, "empty.bgs")
	if wrote := saveAnalysis(emptyFile, nil); wrote {
		t.Fatal("saveAnalysis(nil) returned true")
	}
	if wrote := saveAnalysis(emptyFile, &eco.Analysis{Roles: map[string]model.Role{}}); wrote {
		t.Fatal("saveAnalysis(empty) returned true")
	}
	if _, err := os.Stat(emptyFile); !os.IsNotExist(err) {
		t.Fatalf("empty snapshot should not exist, err=%v", err)
	}

	// Verify saveAnalysis itself does not trigger pruneSnapshots.
	var pruneCalls int
	pruneHook = func(string) { pruneCalls++ }
	t.Cleanup(func() { pruneHook = nil })

	sample := &eco.Analysis{
		Projects: []eco.Project{{Eco: "go", Dir: "."}},
		Roles:    map[string]model.Role{"a.go": model.RoleSource},
	}
	names := []string{"base.bgs", "h1.bgs", "h2.bgs", "h3.bgs"}
	now := time.Now()
	for i, name := range names {
		p := filepath.Join(dir, name)
		if wrote := saveAnalysis(p, sample); !wrote {
			t.Fatalf("saveAnalysis(%s) returned false", name)
		}
		// Assign oldest mtime to base.bgs, newer to h1..h3.
		mt := now.Add(time.Duration(i-10) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	if pruneCalls != 0 {
		t.Fatalf("saveAnalysis must not prune directly, got %d prune calls", pruneCalls)
	}

	// Loading base.bgs must refresh its mtime (LRU touch).
	basePath := filepath.Join(dir, "base.bgs")
	beforeInfo, err := os.Stat(basePath)
	if err != nil {
		t.Fatal(err)
	}
	loaded := loadAnalysis(basePath)
	if loaded == nil || loaded.Roles["a.go"] != model.RoleSource {
		t.Fatalf("loadAnalysis failed: %+v", loaded)
	}
	afterInfo, err := os.Stat(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().After(beforeInfo.ModTime()) {
		t.Fatalf("expected loadAnalysis to touch mtime: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}

	// Prune to 3 snapshots: base.bgs (recently loaded) must survive; h1.bgs (now oldest) must be evicted.
	pruneSnapshotsLimit(dir, 3)
	if _, err := os.Stat(basePath); err != nil {
		t.Errorf("LRU-touched base.bgs was evicted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "h1.bgs")); !os.IsNotExist(err) {
		t.Errorf("oldest untouched h1.bgs should have been evicted, err=%v", err)
	}
	for _, keep := range []string{"h2.bgs", "h3.bgs"} {
		if _, err := os.Stat(filepath.Join(dir, keep)); err != nil {
			t.Errorf("recent %s was unexpectedly evicted: %v", keep, err)
		}
	}
}

func TestMemoSinglePrunePerSelectAndAnalyzeRev(t *testing.T) {
	root := testRepo(t, map[string]string{
		"go.mod":         "module example.com/s\n\ngo 1.22\n",
		"go/a.go":        "package a\nfunc A() int { return 1 }\n",
		"go/a_test.go":   "package a\nimport \"testing\"\nfunc TestA(t *testing.T) { _ = A() }\n",
		"package.json":   `{"name":"s","devDependencies":{"vitest":"^1.0.0"}}`,
		"js/a.ts":        "export const a = 1\n",
		"js/a.test.ts":   "import { a } from './a'\nconsole.log(a)\n",
		"pyproject.toml": "[project]\nname='s'\n",
		"py/a.py":        "def a(): return 1\n",
		"py/test_a.py":   "from py.a import a\ndef test_a(): assert a() == 1\n",
	})
	c1 := gitRun(t, root, "rev-parse", "HEAD")
	c2 := commitFiles(t, root, map[string]string{"js/a.ts": "export const a = 2\n"}, "c2")
	c3 := commitFiles(t, root, map[string]string{"js/a.ts": "export const a = 3\n"}, "c3")

	var pruneCalls int
	pruneHook = func(string) { pruneCalls++ }
	t.Cleanup(func() { pruneHook = nil })

	stateDir := t.TempDir()
	ctx := context.Background()

	ix, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// Cold Select writes 6 snapshots (3 ecosystems × 2 commits) but must prune only ONCE.
	if _, err := ix.Select(ctx, Change{Base: c1, Head: c2}); err != nil {
		t.Fatal(err)
	}
	if pruneCalls != 1 {
		t.Fatalf("cold Select pruneCalls = %d, want 1", pruneCalls)
	}

	// Warm in-memory Select writes 0 snapshots → 0 prunes.
	if _, err := ix.Select(ctx, Change{Base: c1, Head: c2}); err != nil {
		t.Fatal(err)
	}
	if pruneCalls != 1 {
		t.Fatalf("warm in-memory Select incremented pruneCalls to %d, want 1", pruneCalls)
	}

	// Cold analyzeRev (Dependents at c3) writes 3 snapshots → 1 prune.
	if _, err := ix.Dependents(ctx, DependentsQuery{Files: []string{"js/a.ts"}, Rev: c3}); err != nil {
		t.Fatal(err)
	}
	if pruneCalls != 2 {
		t.Fatalf("cold analyzeRev pruneCalls = %d, want 2", pruneCalls)
	}

	// Warm analyzeRev at c3 → 0 new prunes.
	if _, err := ix.Dependents(ctx, DependentsQuery{Files: []string{"js/a.ts"}, Rev: c3}); err != nil {
		t.Fatal(err)
	}
	if pruneCalls != 2 {
		t.Fatalf("warm analyzeRev incremented pruneCalls to %d, want 2", pruneCalls)
	}

	// Fresh Index reloading cached c1/c2 from disk → 0 new prunes.
	ix2, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer ix2.Close()
	if _, err := ix2.Select(ctx, Change{Base: c1, Head: c2}); err != nil {
		t.Fatal(err)
	}
	if pruneCalls != 2 {
		t.Fatalf("warm disk-reload Select incremented pruneCalls to %d, want 2", pruneCalls)
	}
}

func TestSelectPrefetchGatedOnEarlyExits(t *testing.T) {
	root := testRepo(t, map[string]string{
		"package.json":  `{"name":"p","devDependencies":{"vitest":"^1.0.0"}}`,
		"src/a.ts":      "export const a = 1\n",
		"src/b.ts":      "export const b = 2\n",
		"src/a.test.ts": "import { a } from './a'\nconsole.log(a)\n",
	})
	base := gitRun(t, root, "rev-parse", "HEAD")
	ctx := context.Background()

	// 1. Empty diff (clean worktree against HEAD): must skip Prefetch completely.
	ix1, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	sel, err := ix1.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Scope != model.TierNone {
		t.Fatalf("empty diff scope = %s, want none", sel.Scope)
	}
	if ix1.cache.Hits != 0 || ix1.cache.Misses != 0 {
		t.Errorf("empty diff ran Prefetch: hits=%d misses=%d", ix1.cache.Hits, ix1.cache.Misses)
	}
	ix1.Close()

	// 2. Broken bgraph.toml: must skip Prefetch and return full/user_rule.
	writeFiles(t, root, map[string]string{
		"bgraph.toml": "not valid = [toml",
		"src/a.ts":    "export const a = 2\n",
	})
	ix2, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	sel, err = ix2.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Scope != model.TierFull || len(sel.Widening) == 0 || sel.Widening[0].Reason != model.ReasonUserRule {
		t.Fatalf("broken rules: %+v", sel)
	}
	if ix2.cache.Hits != 0 || ix2.cache.Misses != 0 {
		t.Errorf("broken rules ran Prefetch: hits=%d misses=%d", ix2.cache.Hits, ix2.cache.Misses)
	}
	ix2.Close()

	// 3. Oversized diff (len(changed) > max_changed): must skip Prefetch and return full/diff_too_large.
	writeFiles(t, root, map[string]string{
		"bgraph.toml": "[options]\nmax_changed = 1\n",
		"src/a.ts":    "export const a = 3\n",
		"src/b.ts":    "export const b = 4\n",
	})
	ix3, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	sel, err = ix3.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Scope != model.TierFull || len(sel.Widening) == 0 || sel.Widening[0].Reason != model.ReasonDiffTooLarge {
		t.Fatalf("oversized diff: %+v", sel)
	}
	if ix3.cache.Hits != 0 || ix3.cache.Misses != 0 {
		t.Errorf("oversized diff ran Prefetch: hits=%d misses=%d", ix3.cache.Hits, ix3.cache.Misses)
	}
	ix3.Close()
}

func TestOpenDefaultDirFailureWarns(t *testing.T) {
	root := testRepo(t, map[string]string{
		"go.mod": "module example.com/w\n\ngo 1.22\n",
		"a.go":   "package w\n",
	})
	// Point cache env vars to a regular file so scancache.DefaultDir's MkdirAll fails cross-platform.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", blocker)
	t.Setenv("HOME", blocker)
	t.Setenv("LOCALAPPDATA", blocker)

	ix, err := Open(context.Background(), root, Options{})
	if err != nil {
		t.Fatalf("Open must degrade non-fatally when DefaultDir fails: %v", err)
	}
	defer ix.Close()
	ws := ix.Warnings()
	if len(ws) == 0 {
		t.Fatal("expected warning in ix.Warnings() when DefaultDir fails")
	}
	if !strings.Contains(ws[0], "in-memory cache") {
		t.Errorf("unexpected warning: %v", ws)
	}
}

func BenchmarkSelectWarmCachedBase(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("no git")
	}
	cfg := filepath.Join(b.TempDir(), "gitconfig")
	os.WriteFile(cfg, nil, 0o644)
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	b.Setenv("GIT_CONFIG_GLOBAL", cfg)
	for _, k := range []string{"AUTHOR", "COMMITTER"} {
		b.Setenv("GIT_"+k+"_NAME", "t")
		b.Setenv("GIT_"+k+"_EMAIL", "t@example.com")
	}
	root := b.TempDir()
	gitRun(b, root, "init", "-q", "-b", "main")
	files := map[string]string{
		"package.json": `{"name":"bench","devDependencies":{"vitest":"^1.0.0"}}`,
	}
	for i := 0; i < 40; i++ {
		id := string(rune('a'+i%26)) + string(rune('0'+i/26))
		files["src/m_"+id+".ts"] = "export const v = 1\n"
		files["src/m_"+id+".test.ts"] = "import { v } from './m_" + id + "'\nconsole.log(v)\n"
	}
	base := commitFiles(b, root, files, "init")
	head := commitFiles(b, root, map[string]string{"src/m_a0.ts": "export const v = 2\n"}, "edit")

	stateDir := b.TempDir()
	ctx := context.Background()
	ix, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		b.Fatal(err)
	}
	defer ix.Close()
	if _, err := ix.Select(ctx, Change{Base: base, Head: head}); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sel, err := ix.Select(ctx, Change{Base: base, Head: head})
		if err != nil || sel.Scope != model.TierGraph {
			b.Fatalf("select failed: scope=%s err=%v", sel.Scope, err)
		}
	}
}

func BenchmarkMemoSnapshots(b *testing.B) {
	dir := filepath.Join(b.TempDir(), "analysis")
	sample := &eco.Analysis{
		Projects: []eco.Project{{Eco: "node", Dir: ".", Name: "bench"}},
		Roles:    map[string]model.Role{"src/a.ts": model.RoleSource, "src/a.test.ts": model.RoleTest},
		Edges:    []model.Edge{{From: "src/a.test.ts", To: "src/a.ts", Kind: model.EdgeImport}},
		Tests:    []model.TestUnit{{ID: "src/a.test.ts", Eco: "node", Project: ".", Runner: "vitest", Files: []string{"src/a.test.ts"}}},
	}
	file := filepath.Join(dir, "node-bench.bgs")
	if !saveAnalysis(file, sample) {
		b.Fatal("saveAnalysis failed")
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if a := loadAnalysis(file); a == nil || len(a.Tests) != 1 {
			b.Fatalf("loadAnalysis failed: %+v", a)
		}
	}
}

// ageRepo backdates mtimes of every file and directory under root (including .git)
// bottom-up so timestamps lie outside the 2-second racy-git window.
func ageRepo(t testing.TB, root string, age time.Duration) {
	t.Helper()
	past := time.Now().Add(-age)
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		return os.Chtimes(p, past, past)
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chtimes(dirs[i], past, past); err != nil {
			t.Fatal(err)
		}
	}
}

type countingEco struct {
	eco.Ecosystem
	calls atomic.Int64
}

func TestOneShotSkipsWorkTreeProbe(t *testing.T) {
	root := testRepo(t, map[string]string{
		"go.mod":      "module example.com/oneshot\n\ngo 1.22\n",
		"a/a.go":      "package a\nfunc A() int { return 1 }\n",
		"a/a_test.go": "package a\nimport \"testing\"\nfunc TestA(t *testing.T) { _ = A() }\n",
		"b/b.go":      "package b\nfunc B() int { return 2 }\n",
		"b/b_test.go": "package b\nimport \"testing\"\nfunc TestB(t *testing.T) { _ = B() }\n",
	})
	base := gitRun(t, root, "rev-parse", "HEAD")
	writeFiles(t, root, map[string]string{"a/a.go": "package a\nfunc A() int { return 3 }\n"})
	ageRepo(t, root, 10*time.Second)
	ctx := context.Background()
	snaps := func(ix *Index) int {
		ix.memo.mu.Lock()
		defer ix.memo.mu.Unlock()
		return len(ix.memo.wtSnaps)
	}

	// A long-lived Index captures the probe and keeps the snapshot for later calls.
	warm, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer warm.Close()
	want, err := warm.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if snaps(warm) == 0 {
		t.Fatal("long-lived Index should cache the probed working-tree snapshot")
	}

	// A one-shot Index never captures the probe: nothing is cached, every snapshot is fresh, the selection is the same.
	ix, err := Open(ctx, root, Options{MemoryOnly: true, OneShot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	got, err := ix.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := snaps(ix); n != 0 {
		t.Fatalf("one-shot Index cached %d working-tree snapshots, want 0", n)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("one-shot selection differs:\ngot:  %+v\nwant: %+v", got, want)
	}
	writeFiles(t, root, map[string]string{"b/b.go": "package b\nfunc B() int { return 4 }\n"})
	again, err := ix.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Tests) != 2 {
		t.Fatalf("one-shot Index must re-snapshot and see the new edit: %+v", again.Tests)
	}
}

func (c *countingEco) Analyze(ctx context.Context, t tree.Tree, sc eco.Scanner) (*eco.Analysis, error) {
	c.calls.Add(1)
	return c.Ecosystem.Analyze(ctx, t, sc)
}

func TestWorkTreeFreshReuseAndPerEcoDigestMemo(t *testing.T) {
	root := testRepo(t, map[string]string{
		"go/go.mod":          "module example.com/poly\n\ngo 1.22\n",
		"go/a/a.go":          "package a\nfunc A() int { return 1 }\n",
		"go/a/a_test.go":     "package a\nimport \"testing\"\nfunc TestA(t *testing.T) { _ = A() }\n",
		"go/b/b.go":          "package b\nfunc B() int { return 2 }\n",
		"go/b/b_test.go":     "package b\nimport \"testing\"\nfunc TestB(t *testing.T) { _ = B() }\n",
		"web/package.json":   `{"name":"poly","devDependencies":{"vitest":"^1.0.0"}}`,
		"web/a.ts":           "export const a = 1\n",
		"web/a.test.ts":      "import { a } from './a'\nconsole.log(a)\n",
		"py/pyproject.toml":  "[project]\nname='poly'\n",
		"py/pkg/__init__.py": "",
		"py/pkg/a.py":        "def a(): return 1\n",
		"py/test_a.py":       "from pkg.a import a\ndef test_a(): assert a() == 1\n",
	})
	base := gitRun(t, root, "rev-parse", "HEAD")
	writeFiles(t, root, map[string]string{
		"go/a/a.go": "package a\nfunc A() int { return 2 }\n",
	})
	ageRepo(t, root, 10*time.Second)

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1. Cold WorkTree Select + DefaultBase.
	def1, err := ix.DefaultBase(ctx)
	if err != nil || def1 != base {
		t.Fatalf("DefaultBase = %q, %v (want %q)", def1, err, base)
	}
	sel1, err := ix.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if sel1.Scope != model.TierGraph || len(sel1.Tests) != 1 {
		t.Fatalf("unexpected cold selection: %+v", sel1)
	}

	// 2. Back-to-back calls on unchanged aged repo must spawn 0 git processes and 0 scancache scans.
	spawnsBefore := ix.repo.Spawns()
	hitsBefore, missesBefore := ix.cache.Hits, ix.cache.Misses

	def2, err := ix.DefaultBase(ctx)
	if err != nil || def2 != base {
		t.Fatalf("warm DefaultBase = %q, %v", def2, err)
	}
	sel2, err := ix.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sel2, sel1) {
		t.Fatalf("warm Select != cold Select:\nwarm: %+v\ncold: %+v", sel2, sel1)
	}
	if got := ix.repo.Spawns() - spawnsBefore; got != 0 {
		t.Fatalf("expected 0 git spawns on warm DefaultBase+Select, got %d", got)
	}
	dep1, err := ix.Dependents(ctx, DependentsQuery{Files: []string{"web/a.ts"}})
	if err != nil || len(dep1.Tests) != 1 {
		t.Fatalf("warm Dependents: %+v, %v", dep1, err)
	}
	spawnsAfterDep1 := ix.repo.Spawns()
	if got := spawnsAfterDep1 - spawnsBefore; got > 1 {
		t.Fatalf("expected at most 1 git spawn (first HEAD rev-parse, 0 Snapshot) on Dependents, got %d", got)
	}
	dep2, err := ix.Dependents(ctx, DependentsQuery{Files: []string{"web/a.ts"}})
	if err != nil || !reflect.DeepEqual(dep2, dep1) {
		t.Fatalf("second warm Dependents mismatch: %+v, %v", dep2, err)
	}
	if got := ix.repo.Spawns() - spawnsAfterDep1; got != 0 {
		t.Fatalf("expected 0 git spawns on repeated warm Dependents, got %d", got)
	}
	if ix.cache.Hits != hitsBefore || ix.cache.Misses != missesBefore {
		t.Fatalf("expected 0 scancache lookups on warm worktree, got delta hits=%d misses=%d",
			ix.cache.Hits-hitsBefore, ix.cache.Misses-missesBefore)
	}

	// 3. Edit 1 .go file (immediately inside the 2s racy window, no aging!):
	//    Verify per-eco content-digest cache hits for all 12 non-Go ecosystems and misses ONLY Go.
	writeFiles(t, root, map[string]string{
		"go/a/a.go": "package a\nimport \"example.com/poly/b\"\nfunc A() int { return b.B() }\n",
	})
	_, wtAfterEdit, err := ix.memo.snapshot(ctx, ix.repo, base)
	if err != nil {
		t.Fatal(err)
	}
	rawEcos := Ecosystems(nil)
	wrapped := make([]*countingEco, len(rawEcos))
	ecoList := make([]eco.Ecosystem, len(rawEcos))
	for i, e := range rawEcos {
		wrapped[i] = &countingEco{Ecosystem: e}
		ecoList[i] = wrapped[i]
	}
	if _, err := ix.analyzeEcos(ctx, wtAfterEdit, ecoList, ""); err != nil {
		t.Fatal(err)
	}
	for _, ce := range wrapped {
		got := ce.calls.Load()
		if ce.Name() == "go" {
			if got != 1 {
				t.Errorf("expected go ecosystem to re-analyze once after .go edit, got %d", got)
			}
		} else if got != 0 {
			t.Errorf("expected unaffected ecosystem %s to hit worktree digest cache (0 Analyze calls), got %d", ce.Name(), got)
		}
	}

	// Verify Select immediately observes the edit inside the 2s racy window and matches a fresh MemoryOnly index.
	sel3, err := ix.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	ixFresh, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ixFresh.Close()
	selFresh, err := ixFresh.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sel3, selFresh) {
		t.Fatalf("post-edit Select != fresh Select:\ncached: %+v\nfresh:  %+v", sel3, selFresh)
	}

	// 4. Editing bgraph.toml immediately invalidates all ecosystems.
	writeFiles(t, root, map[string]string{
		"bgraph.toml": "[index]\nexclude = [\"web/**\"]\nreason = \"test exclusion\"\n",
	})
	depAfterRules, err := ix.Dependents(ctx, DependentsQuery{Files: []string{"web/a.ts"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(depAfterRules.Tests) != 0 {
		t.Fatalf("expected bgraph.toml exclude to invalidate worktree cache, got tests=%+v", depAfterRules.Tests)
	}
	_ = os.Remove(filepath.Join(root, "bgraph.toml"))

	// 5. Creating a new file, deleting a file, and git commit all invalidate immediately inside the 2s racy window.
	writeFiles(t, root, map[string]string{
		"web/new.ts": "export const n = 1\n",
	})
	selCreate, err := ix.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(selCreate.Changed, ","), "web/new.ts") {
		t.Fatalf("created file web/new.ts not observed in Select.Changed: %v", selCreate.Changed)
	}
	if err := os.Remove(filepath.Join(root, "web", "new.ts")); err != nil {
		t.Fatal(err)
	}
	selDelete, err := ix.Select(ctx, Change{Base: base, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(selDelete.Changed, ","), "web/new.ts") {
		t.Fatalf("deleted file web/new.ts still present in Select.Changed: %v", selDelete.Changed)
	}

	newHead := commitFiles(t, root, map[string]string{
		"web/a.ts": "export const a = 99\n",
	}, "advance commit")
	gotHead, err := ix.memo.revParse(ctx, ix.repo, "HEAD")
	if err != nil || gotHead != newHead {
		t.Fatalf("HEAD after commit = %q (%v), want %q", gotHead, err, newHead)
	}
}

type failingEco struct {
	name string
	err  error
	wait time.Duration
}

func (f failingEco) Name() string    { return f.name }
func (f failingEco) Version() string { return "1" }
func (f failingEco) Analyze(ctx context.Context, _ tree.Tree, _ eco.Scanner) (*eco.Analysis, error) {
	if f.wait > 0 {
		select {
		case <-time.After(f.wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	return &eco.Analysis{Projects: []eco.Project{{Eco: f.name, Dir: "."}}, Roles: map[string]model.Role{}}, nil
}
func (f failingEco) ClassifyChange(string, tree.Tree, tree.Tree, *eco.Analysis) ([]model.Widening, bool) {
	return nil, false
}

func TestParallelAnalyzeEcosOrderAndErrorPrecedence(t *testing.T) {
	root := testRepo(t, map[string]string{
		"go.mod":      "module example.com/p\n\ngo 1.22\n",
		"a/a.go":      "package a\nfunc A() int { return 1 }\n",
		"a/a_test.go": "package a\nimport \"testing\"\nfunc TestA(t *testing.T) { _ = A() }\n",
	})
	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1. Deterministic order across parallel ecosystems.
	ecos := []eco.Ecosystem{
		failingEco{name: "first", wait: 15 * time.Millisecond},
		failingEco{name: "second", wait: 5 * time.Millisecond},
		failingEco{name: "third"},
	}
	mt := tree.NewMapTree(map[string]string{"a.txt": "x"})
	res, err := ix.analyzeEcos(ctx, mt, ecos, "")
	if err != nil {
		t.Fatalf("analyzeEcos failed: %v", err)
	}
	if len(res) != 3 || res[0].Projects[0].Eco != "first" || res[1].Projects[0].Eco != "second" || res[2].Projects[0].Eco != "third" {
		t.Fatalf("parallel analyzeEcos broke deterministic order: %+v", res)
	}

	// 2. Deterministic error precedence: earlier ecosystem's real error wins over later error or sibling cancellation.
	errFirst := errors.New("first boom")
	errSecond := errors.New("second boom")
	_, err = ix.analyzeEcos(ctx, mt, []eco.Ecosystem{
		failingEco{name: "e0", err: errFirst},
		failingEco{name: "e1", err: errSecond},
		failingEco{name: "e2", wait: 50 * time.Millisecond},
	}, "")
	if !errors.Is(err, errFirst) {
		t.Fatalf("error precedence got %v, want %v", err, errFirst)
	}
}
