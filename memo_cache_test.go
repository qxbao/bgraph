package bgraph

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
)

func goOnlyRepo(t *testing.T) (root, base, head string) {
	t.Helper()
	root = testRepo(t, map[string]string{
		"go.mod":      "module example.com/demo\n\ngo 1.22\n",
		"a/a.go":      "package a\n\nfunc A() int { return 1 }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { _ = A() }\n",
	})
	base = gitRun(t, root, "rev-parse", "HEAD")
	head = commitFiles(t, root, map[string]string{"a/a.go": "package a\n\nfunc A() int { return 42 }\n"}, "change a")
	return root, base, head
}

// After a reload, empty ecosystems count as cached (their markers), so every ecosystem of a commit is known cached and the
// prefetch is skipped entirely; the reloaded selection matches a memory-only one.
func TestMemoEmptyMarkersMakeEveryEcoCached(t *testing.T) {
	root, base, head := goOnlyRepo(t)
	stateDir := t.TempDir()
	ctx := context.Background()

	ix1, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix1.Select(ctx, Change{Base: base, Head: head}); err != nil {
		t.Fatal(err)
	}
	ix1.Close()

	ix2, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer ix2.Close()
	ct, err := ix2.memo.commitTree(ctx, ix2.repo, base)
	if err != nil {
		t.Fatal(err)
	}
	ecos := Ecosystems(nil)
	cached := ix2.memo.cachedEcos(ct, ecos, "")
	if len(cached) != len(ecos) {
		t.Fatalf("cached ecosystems after reload = %d of %d: %v", len(cached), len(ecos), cached)
	}
	// Only the go analysis takes a .bgs snapshot; the other ecosystems are zero-byte markers.
	if snaps := snapshotFiles(t, stateDir); len(snaps) != 2 {
		t.Fatalf("expected 2 go snapshots, got %v", snaps)
	}
	for _, e := range ecos {
		if e.Name() == "go" {
			continue
		}
		marker := emptyMarkerPath(ix2.memo.snapshotPath(e.Name(), e.Version(), base, ""))
		if info, err := os.Stat(marker); err != nil || info.Size() != 0 {
			t.Errorf("%s: empty marker missing or not empty: %v", e.Name(), err)
		}
	}

	sel, err := ix2.Select(ctx, Change{Base: base, Head: head})
	if err != nil {
		t.Fatal(err)
	}
	ixMem, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ixMem.Close()
	selMem, err := ixMem.Select(ctx, Change{Base: base, Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if len(sel.Tests) != len(selMem.Tests) || sel.Scope != selMem.Scope {
		t.Fatalf("reloaded selection differs from memory-only: %+v vs %+v", sel, selMem)
	}
}

// A snapshot file that exists but cannot be loaded (truncated, old format) does not count as cached, so the caller still
// prefetches; a loadable one is kept in memory for the Analyze that follows.
func TestMemoCachedEcosRequiresLoadableSnapshot(t *testing.T) {
	root, base, head := goOnlyRepo(t)
	stateDir := t.TempDir()
	ctx := context.Background()

	ix1, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix1.Select(ctx, Change{Base: base, Head: head}); err != nil {
		t.Fatal(err)
	}
	ix1.Close()

	ix2, err := Open(ctx, root, Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer ix2.Close()
	ecos := Ecosystems(nil)
	var goEco eco.Ecosystem
	for _, e := range ecos {
		if e.Name() == "go" {
			goEco = e
		}
	}
	baseSnap := ix2.memo.snapshotPath("go", goEco.Version(), base, "")
	if err := os.WriteFile(baseSnap, []byte("truncated"), 0o644); err != nil {
		t.Fatal(err)
	}

	bt, err := ix2.memo.commitTree(ctx, ix2.repo, base)
	if err != nil {
		t.Fatal(err)
	}
	if ix2.memo.cachedEcos(bt, ecos, "")["go"] {
		t.Fatal("a corrupt go snapshot counted as cached")
	}

	ht, err := ix2.memo.commitTree(ctx, ix2.repo, head)
	if err != nil {
		t.Fatal(err)
	}
	if !ix2.memo.cachedEcos(ht, ecos, "")["go"] {
		t.Fatal("a valid go snapshot did not count as cached")
	}
	ix2.memo.mu.Lock()
	_, inMem := ix2.memo.analyses[memoKey{ht, "go", ""}]
	ix2.memo.mu.Unlock()
	if !inMem {
		t.Fatal("the loaded snapshot was not kept in memory")
	}

	// Selection over the corrupt base still works and re-analyzes (prefetching) the base tree.
	misses := ix2.cache.Misses
	if _, err := ix2.Select(ctx, Change{Base: base, Head: head}); err != nil {
		t.Fatal(err)
	}
	if ix2.cache.Misses == misses && ix2.cache.Hits == 0 {
		t.Fatal("the base tree with a corrupt snapshot was not scanned again")
	}
}

// Fetching the base of a selection must not evict the head commit tree fetched just before it.
func TestMemoCommitTreeKeepsPinnedTreeOnEviction(t *testing.T) {
	root := testRepo(t, map[string]string{"a.txt": "0\n"})
	var oids []string
	oids = append(oids, gitRun(t, root, "rev-parse", "HEAD"))
	for i := 1; i <= memoMaxTrees+1; i++ {
		oids = append(oids, commitFiles(t, root, map[string]string{"a.txt": string(rune('0'+i)) + "\n"}, "c"))
	}
	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// Fill the memo: oids[0..memoMaxTrees-1], the last of them is the head.
	for _, o := range oids[:memoMaxTrees] {
		if _, err := ix.memo.commitTree(ctx, ix.repo, o); err != nil {
			t.Fatal(err)
		}
	}
	head := oids[memoMaxTrees-1]
	ht := ix.memo.trees[head]
	ix.memo.analyses = map[memoKey]*eco.Analysis{{ht, "go", ""}: {Roles: map[string]model.Role{}}}

	if _, err := ix.memo.commitTree(ctx, ix.repo, oids[memoMaxTrees], head); err != nil {
		t.Fatal(err)
	}
	if ix.memo.trees[head] != ht || ix.memo.oids[ht] != head {
		t.Fatal("the pinned head tree (or its OID) was evicted")
	}
	if _, ok := ix.memo.analyses[memoKey{ht, "go", ""}]; !ok {
		t.Fatal("the pinned head tree's analysis was evicted")
	}
	if len(ix.memo.trees) != 2 {
		t.Fatalf("expected only the pinned head and the new base after eviction, got %d trees", len(ix.memo.trees))
	}
}

func writeAged(t *testing.T, file string, size int, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(file, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-age)
	if err := os.Chtimes(file, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func exists(file string) bool { _, err := os.Stat(file); return err == nil }

// Pruning keeps snapshots within the byte budget (the newest always survives), caps markers separately, and removes only
// stale temp files, which never take a snapshot slot.
func TestPruneSnapshotsBytesMarkersAndTemps(t *testing.T) {
	dir := t.TempDir()
	f := func(n string) string { return filepath.Join(dir, n) }
	writeAged(t, f("new.bgs"), 100, 1*time.Minute)
	writeAged(t, f("mid.bgs"), 100, 2*time.Minute)
	writeAged(t, f("old.bgs"), 100, 3*time.Minute)
	writeAged(t, f("legacy.gob"), 100, 1*time.Minute)
	writeAged(t, f("a.empty"), 0, 1*time.Minute)
	writeAged(t, f("b.empty"), 0, 2*time.Minute)
	writeAged(t, f("tmp-stale.bgs"), 100, 2*staleTempAge)
	writeAged(t, f("tmp-live.bgs"), 100, time.Second)

	pruneSnapshotsBounded(dir, 2, 250, 1)
	for name, want := range map[string]bool{
		"new.bgs": true, "mid.bgs": true, "old.bgs": false, // count limit 2 (and 300 bytes > 250)
		"legacy.gob": false,                  // legacy .gob snapshots are removed
		"a.empty":    true, "b.empty": false, // marker limit 1
		"tmp-stale.bgs": false, "tmp-live.bgs": true, // an in-progress write is never removed nor counted
	} {
		if exists(f(name)) != want {
			t.Errorf("%s: exists=%v, want %v", name, !want, want)
		}
	}

	// Byte cap below one snapshot: the newest one is kept anyway.
	pruneSnapshotsBounded(dir, 10, 50, 10)
	if !exists(f("new.bgs")) || exists(f("mid.bgs")) {
		t.Errorf("byte cap: want only new.bgs kept (new=%v mid=%v)", exists(f("new.bgs")), exists(f("mid.bgs")))
	}
}
