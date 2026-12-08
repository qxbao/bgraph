package gitx

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBuildExcludePathspecs(t *testing.T) {
	// Never hardcodes excludes when input is empty.
	if got := BuildExcludePathspecs(nil); got != nil {
		t.Fatalf("nil input produced %v, want nil", got)
	}
	if got := BuildExcludePathspecs([]string{}); got != nil {
		t.Fatalf("empty input produced %v, want nil", got)
	}

	// Normal globs convert cleanly; unsafe/brace/negation/catch-all patterns are skipped fail-closed.
	got := BuildExcludePathspecs([]string{
		"vendor/upstream/**",
		"./third_party/**",
		"vendor/upstream/**", // deduped
		"gen/{a,b}/**",       // braces skipped fail-closed
		"!keep/**",           // negation skipped fail-closed
		"**",                 // whole-repo skipped fail-closed
		"bad:colon/**",       // colon skipped fail-closed
		"assets/*.bin",
	})
	want := []string{
		":(exclude,glob)vendor/upstream/**",
		":(exclude,glob)third_party/**",
		":(exclude,glob)assets/*.bin",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("BuildExcludePathspecs = %v, want %v", got, want)
	}
}

func TestSnapshotWithExcludesSkipsUntrackedExcludedAndKeepsTrackedEdits(t *testing.T) {
	dir := newRepoDir(t)
	write(t, dir, "src/a.txt", "a1\n")
	write(t, dir, "vendor/tracked.txt", "v1\n")
	base := commitAll(t, dir, "init")
	ctx := context.Background()
	r := open(t, dir)

	// Create untracked files both inside and outside excluded dir, AND edit tracked file inside excluded dir!
	write(t, dir, "src/untracked.txt", "u1\n")
	write(t, dir, "vendor/big/untracked1.txt", "u2\n")
	write(t, dir, "vendor/untracked2.txt", "u3\n")
	write(t, dir, "vendor/tracked.txt", "v2-modified\n")

	// Without excludes: all 4 changes appear.
	chAll, _, err := r.Snapshot(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	var allPaths []string
	for _, f := range chAll.Files {
		allPaths = append(allPaths, f.Path)
	}
	if !slices.Equal(allPaths, []string{"src/untracked.txt", "vendor/big/untracked1.txt", "vendor/tracked.txt", "vendor/untracked2.txt"}) {
		t.Fatalf("without excludes: got %v", allPaths)
	}

	// With explicit [index] exclude "vendor/**": untracked files under vendor/ are skipped by git status,
	// while src/untracked.txt AND tracked modified vendor/tracked.txt ARE preserved with fresh on-disk Key()!
	chEx, wtEx, err := r.SnapshotWithExcludes(ctx, base, []string{"vendor/**"})
	if err != nil {
		t.Fatal(err)
	}
	var exPaths []string
	for _, f := range chEx.Files {
		exPaths = append(exPaths, f.Path)
	}
	if !slices.Equal(exPaths, []string{"src/untracked.txt", "vendor/tracked.txt"}) {
		t.Fatalf("with excludes: got %v, want [src/untracked.txt vendor/tracked.txt]", exPaths)
	}
	// Verify tracked modified file under excluded dir has fresh working-tree content and key (not stale index OID).
	gotBytes, err := wtEx.Read("vendor/tracked.txt")
	if err != nil || string(gotBytes) != "v2-modified\n" {
		t.Fatalf("wtEx.Read(vendor/tracked.txt) = %q, %v", gotBytes, err)
	}
	// Verify deleted tracked file under excluded dir is also removed from wtEx!
	if err := os.Remove(filepath.Join(dir, "vendor", "tracked.txt")); err != nil {
		t.Fatal(err)
	}
	chDel, wtDel, err := r.SnapshotWithExcludes(ctx, base, []string{"vendor/**"})
	if err != nil {
		t.Fatal(err)
	}
	if wtDel.Has("vendor/tracked.txt") {
		t.Error("deleted tracked file under excluded dir still present in WorkTree")
	}
	foundDel := false
	for _, f := range chDel.Files {
		if f.Path == "vendor/tracked.txt" && f.Status == 'D' {
			foundDel = true
		}
	}
	if !foundDel {
		t.Errorf("deleted tracked file under excluded dir missing from Change: %+v", chDel.Files)
	}
}

func TestSnapshotWithExcludesBaseNeqHeadRevertedTrackedKey(t *testing.T) {
	dir := newRepoDir(t)
	write(t, dir, "vendor/tracked.txt", "v1\n")
	base := commitAll(t, dir, "c1")
	write(t, dir, "vendor/tracked.txt", "v2\n")
	commitAll(t, dir, "c2")

	// Revert working tree file back to v1 (matches base, differs from HEAD/index v2!).
	write(t, dir, "vendor/tracked.txt", "v1\n")

	ctx := context.Background()
	r := open(t, dir)
	bt, err := r.CommitTree(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	_, wt, err := r.SnapshotWithExcludes(ctx, base, []string{"vendor/**"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := wt.Key("vendor/tracked.txt"), bt.Key("vendor/tracked.txt"); got != want {
		t.Fatalf("reverted tracked file under excluded dir had stale index key: got %q, want base key %q", got, want)
	}
}
