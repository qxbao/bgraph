package gitx

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// ageTree backdates mtimes of all files and directories under root (including .git)
// bottom-up so parent directory mtimes stay aged past the 2-second racy window.
func ageTree(t testing.TB, root string, age time.Duration) {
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

func TestLazyFoldLookupZeroWorkUntilCalled(t *testing.T) {
	dir := newRepoDir(t)
	write(t, dir, "src/Main.ts", "main")
	write(t, dir, "pkg/Other.go", "package pkg\n")
	base := commitAll(t, dir, "init")

	r := open(t, dir)
	ct, err := r.CommitTree(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	if ct.fold != nil {
		t.Fatal("CommitTree eagerly built fold map before FoldLookup was called")
	}

	_, wt := snap(t, r, base)
	if wt.fold != nil {
		t.Fatal("WorkTree eagerly built fold map before FoldLookup was called")
	}

	wantMain := []string{"src/Main.ts"}
	wantOther := []string{"pkg/Other.go"}
	eq(t, ct.FoldLookup("SRC/MAIN.TS"), wantMain)
	eq(t, ct.FoldLookup("PKG/OTHER.GO"), wantOther)
	if ct.fold == nil {
		t.Fatal("CommitTree fold map should be populated after FoldLookup")
	}
	eq(t, wt.FoldLookup("SRC/MAIN.TS"), wantMain)
	eq(t, wt.FoldLookup("PKG/OTHER.GO"), wantOther)
	if wt.fold == nil {
		t.Fatal("WorkTree fold map should be populated after FoldLookup")
	}

	// Verify multi-entry case collisions deterministically on case-insensitive filesystems too.
	var ps pathSet
	entries := []string{"src/Main.ts", "src/main.ts", "pkg/Other.go"}
	entrySet := map[string]bool{"src/Main.ts": true, "src/main.ts": true, "pkg/Other.go": true}
	initPathSet(&ps, entries, nil, func(p string) bool { return entrySet[p] })
	if ps.fold != nil {
		t.Fatal("pathSet eagerly built fold map before FoldLookup was called")
	}
	eq(t, ps.FoldLookup("SRC/MAIN.TS"), []string{"src/Main.ts", "src/main.ts"})
	if ps.fold == nil {
		t.Fatal("pathSet fold map should be populated after FoldLookup")
	}
}

func TestLazyFoldLookupConcurrentRace(t *testing.T) {
	dir := newRepoDir(t)
	write(t, dir, "src/Main.ts", "main")
	write(t, dir, "src/Util.ts", "util")
	base := commitAll(t, dir, "init")

	r := open(t, dir)
	ct, err := r.CommitTree(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	_, wt := snap(t, r, base)

	var collisionPS pathSet
	collisionEntries := []string{"src/Main.ts", "src/main.ts", "src/Util.ts"}
	collisionSet := map[string]bool{"src/Main.ts": true, "src/main.ts": true, "src/Util.ts": true}
	initPathSet(&collisionPS, collisionEntries, nil, func(p string) bool { return collisionSet[p] })

	wantUtil := []string{"src/Util.ts"}

	for _, tc := range []struct {
		name     string
		ps       *pathSet
		wantMain []string
	}{
		{"CommitTree", &ct.pathSet, []string{"src/Main.ts"}},
		{"WorkTree", &wt.pathSet, []string{"src/Main.ts"}},
		{"CaseCollision", &collisionPS, []string{"src/Main.ts", "src/main.ts"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const goroutines = 16
			start := make(chan struct{})
			var wg sync.WaitGroup
			errs := make(chan string, goroutines)
			for range goroutines {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for range 50 {
						if got := tc.ps.FoldLookup("SRC/MAIN.TS"); !slices.Equal(got, tc.wantMain) {
							errs <- "main mismatch"
							return
						}
						if got := tc.ps.FoldLookup("src/util.ts"); !slices.Equal(got, wantUtil) {
							errs <- "util mismatch"
							return
						}
						if got := tc.ps.FoldLookup("missing.ts"); len(got) != 0 {
							errs <- "missing mismatch"
							return
						}
					}
				}()
			}
			close(start)
			wg.Wait()
			close(errs)
			for msg := range errs {
				t.Fatal(msg)
			}
		})
	}
}

func TestWorkTreeProbeWarmHitAndInvalidations(t *testing.T) {
	dir := newRepoDir(t)
	write(t, dir, "a.go", "package p\nfunc A() int { return 1 }\n")
	write(t, dir, "sub/b.go", "package sub\nfunc B() int { return 2 }\n")
	base := commitAll(t, dir, "init")
	if err := os.MkdirAll(filepath.Join(dir, "empty", "nested", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}

	r := open(t, dir)
	captureFresh := func(t *testing.T) *FreshProbe {
		t.Helper()
		ageTree(t, dir, 10*time.Second)
		capturedAt := time.Now()
		ch, wt := snap(t, r, base)
		probe := r.CaptureWorkTreeProbe(wt, ch, capturedAt)
		if probe == nil {
			t.Fatal("CaptureWorkTreeProbe returned nil")
		}
		if now := time.Now(); !probe.Fresh(now) {
			for _, w := range append(append([]watchedPath(nil), probe.fast...), probe.bulk...) {
				if !checkWatched(w, probe.capturedAt, now) {
					cur, ok := lstatStamp(w.path)
					t.Fatalf("aged repo probe stale on %q: racy=%v ok=%v rec=%+v cur=%+v cap=%d now=%d",
						w.path, isRacy(w.stamp, probe.capturedAt, now), ok, w.stamp, cur, probe.capturedAt.UnixNano(), now.UnixNano())
				}
			}
			t.Fatal("aged repo probe should be fresh immediately after capture")
		}
		return probe
	}

	t.Run("warm_hit", func(t *testing.T) {
		p := captureFresh(t)
		if !p.Fresh(time.Now()) {
			t.Fatal("unchanged aged worktree must remain fresh")
		}
	})

	t.Run("edit_file", func(t *testing.T) {
		p := captureFresh(t)
		write(t, dir, "a.go", "package p\nfunc A() int { return 9 }\n")
		if p.Fresh(time.Now()) {
			t.Fatal("probe stayed fresh after file edit")
		}
	})

	t.Run("create_untracked_in_subdir", func(t *testing.T) {
		p := captureFresh(t)
		write(t, dir, "sub/new.go", "package sub\n")
		if p.Fresh(time.Now()) {
			t.Fatal("probe stayed fresh after creating untracked file in subdir")
		}
		_ = os.Remove(filepath.Join(dir, "sub", "new.go"))
	})

	t.Run("create_untracked_in_empty_dir", func(t *testing.T) {
		p := captureFresh(t)
		write(t, dir, "empty/new.go", "package empty\n")
		if p.Fresh(time.Now()) {
			t.Fatal("probe stayed fresh after creating file in pre-existing empty dir")
		}
		_ = os.Remove(filepath.Join(dir, "empty", "new.go"))
	})

	t.Run("create_untracked_in_nested_empty_dir", func(t *testing.T) {
		p := captureFresh(t)
		write(t, dir, "empty/nested/deep/new.go", "package deep\n")
		if p.Fresh(time.Now()) {
			t.Fatal("probe stayed fresh after creating file in nested pre-existing empty dir")
		}
		_ = os.Remove(filepath.Join(dir, "empty", "nested", "deep", "new.go"))
	})

	t.Run("delete_file", func(t *testing.T) {
		p := captureFresh(t)
		if err := os.Remove(filepath.Join(dir, "sub", "b.go")); err != nil {
			t.Fatal(err)
		}
		if p.Fresh(time.Now()) {
			t.Fatal("probe stayed fresh after deleting file")
		}
		write(t, dir, "sub/b.go", "package sub\nfunc B() int { return 2 }\n")
	})

	t.Run("bgraph_toml_create", func(t *testing.T) {
		p := captureFresh(t)
		write(t, dir, "bgraph.toml", "[options]\nmax_changed = 100\n")
		if p.Fresh(time.Now()) {
			t.Fatal("probe stayed fresh after creating bgraph.toml")
		}
		_ = os.Remove(filepath.Join(dir, "bgraph.toml"))
	})

	t.Run("gitignore_create", func(t *testing.T) {
		p := captureFresh(t)
		write(t, dir, ".gitignore", "*.log\n")
		if p.Fresh(time.Now()) {
			t.Fatal("probe stayed fresh after creating .gitignore")
		}
		_ = os.Remove(filepath.Join(dir, ".gitignore"))
	})

	t.Run("git_add", func(t *testing.T) {
		write(t, dir, "a.go", "package p\nfunc A() int { return 3 }\n")
		p := captureFresh(t)
		git(t, dir, "add", "a.go")
		if p.Fresh(time.Now()) {
			t.Fatal("probe stayed fresh after git add")
		}
	})

	t.Run("git_commit", func(t *testing.T) {
		write(t, dir, "a.go", "package p\nfunc A() int { return 4 }\n")
		git(t, dir, "add", "a.go")
		p := captureFresh(t)
		git(t, dir, "commit", "-q", "-m", "advance head")
		if p.Fresh(time.Now()) {
			t.Fatal("probe stayed fresh after git commit")
		}
	})
}

func TestWorkTreeProbeRacyWindowFailClosed(t *testing.T) {
	dir := newRepoDir(t)
	write(t, dir, "a.go", "package p\nfunc A() int { return 1 }\n")
	base := commitAll(t, dir, "init")
	r := open(t, dir)

	// Without aging timestamps, freshly written files lie inside the 2s racy window:
	// the probe MUST fail closed immediately.
	capturedAt := time.Now()
	ch, wt := snap(t, r, base)
	probe := r.CaptureWorkTreeProbe(wt, ch, capturedAt)
	if probe == nil {
		t.Fatal("CaptureWorkTreeProbe returned nil")
	}
	if probe.Fresh(time.Now()) {
		t.Fatal("racy probe (<2s old mtimes) must fail closed and return false")
	}

	// Same-length rapid edit within the 2s window also must never appear fresh.
	write(t, dir, "a.go", "package p\nfunc A() int { return 2 }\n")
	if probe.Fresh(time.Now()) {
		t.Fatal("probe must return false after same-length edit inside racy window")
	}

	// Staging an edit inside the 2s racy window must invalidate the index hash immediately.
	ageTree(t, dir, 10*time.Second)
	capturedAt = time.Now()
	ch, wt = snap(t, r, base)
	indexProbe := r.CaptureWorkTreeProbe(wt, ch, capturedAt)
	if indexProbe == nil {
		t.Fatal("CaptureWorkTreeProbe returned nil")
	}
	git(t, dir, "add", "a.go")
	if indexProbe.Fresh(time.Now()) {
		t.Fatal("probe must return false immediately after git add inside racy window")
	}
}

func TestWorkTreeProbeLargeDirCountAndParallelFresh(t *testing.T) {
	dir := newRepoDir(t)
	const numDirs = 1200 // > legacy 1024 cap, < 4096 cap; forces parallel fast & bulk paths (> 256)
	for i := range numDirs {
		rel := fmt.Sprintf("pkg/d%04d/f.go", i)
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("package d\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	base := commitAll(t, dir, "init 1200 dirs")
	if err := os.MkdirAll(filepath.Join(dir, "untracked_empty", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}

	r := open(t, dir)
	capture := func(t *testing.T) *FreshProbe {
		t.Helper()
		ageTree(t, dir, 10*time.Second)
		capturedAt := time.Now()
		ch, wt := snap(t, r, base)
		if len(wt.dirs) <= 1024 {
			t.Fatalf("expected >1024 tracked dirs, got %d", len(wt.dirs))
		}
		probe := r.CaptureWorkTreeProbe(wt, ch, capturedAt)
		if probe == nil {
			t.Fatalf("CaptureWorkTreeProbe returned nil for %d dirs", len(wt.dirs))
		}
		if len(probe.fast) <= numDirs || len(probe.bulk) < numDirs-1 {
			t.Fatalf("unexpected probe sizes: fast=%d bulk=%d", len(probe.fast), len(probe.bulk))
		}
		if !probe.Fresh(time.Now()) {
			t.Fatal("aged 1200-dir probe must be fresh immediately after capture")
		}
		return probe
	}

	probe := capture(t)

	// Concurrent Fresh calls must be race-free and return true on unchanged tree.
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if !probe.Fresh(time.Now()) {
					errs <- "concurrent Fresh returned false on unchanged tree"
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}

	// Tail bulk tracked file modification must invalidate parallel bulk check.
	write(t, dir, "pkg/d1199/f.go", "package d\nvar X = 1\n")
	if probe.Fresh(time.Now()) {
		t.Fatal("probe stayed fresh after editing pkg/d1199/f.go")
	}

	// Tail tracked directory untracked-file creation must invalidate parallel fast check.
	probe = capture(t)
	write(t, dir, "pkg/d1199/extra.go", "package d\n")
	if probe.Fresh(time.Now()) {
		t.Fatal("probe stayed fresh after creating untracked file in pkg/d1199")
	}
	_ = os.Remove(filepath.Join(dir, "pkg", "d1199", "extra.go"))

	// Untracked nested empty directory file creation must invalidate parallel fast check.
	probe = capture(t)
	write(t, dir, "untracked_empty/nested/new.txt", "hi\n")
	if probe.Fresh(time.Now()) {
		t.Fatal("probe stayed fresh after creating file in untracked_empty/nested")
	}
	_ = os.Remove(filepath.Join(dir, "untracked_empty", "nested", "new.txt"))

	// Exceeding maxProbeScanDirs still fails closed (returns nil).
	_, wt := snap(t, r, base)
	oversizeDirs := make(map[string]bool, maxProbeScanDirs+2)
	for i := range maxProbeScanDirs + 2 {
		oversizeDirs[fmt.Sprintf("over/%d", i)] = true
	}
	oversize := &WorkTree{
		pathSet: pathSet{LinkView: wt.LinkView, entries: wt.entries, dirs: oversizeDirs},
		root:    wt.root,
		ents:    wt.ents,
	}
	if r.CaptureWorkTreeProbe(oversize, Change{}, time.Now()) != nil {
		t.Fatal("expected nil probe when tracked directory count exceeds maxProbeScanDirs")
	}
}
