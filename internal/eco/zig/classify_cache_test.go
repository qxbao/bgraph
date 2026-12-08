package zig

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

type buildCountTree struct {
	tree.Tree
	manifestReads atomic.Int64
}

func (c *buildCountTree) Read(p string) ([]byte, error) {
	if isManifest(p) {
		c.manifestReads.Add(1)
	}
	return c.Tree.Read(p)
}

func TestClassifyChangeCachesProjectsPerTree(t *testing.T) {
	buildA := `const std = @import("std");
pub fn build(b: *std.Build) void {
    const t = b.addTest(.{ .root_source_file = b.path("src/a.zig") });
    _ = t;
}
`
	zonA := `.{ .name = "a", .version = "0.1.0", .dependencies = .{} }`
	buildB := `const std = @import("std");
pub fn build(b: *std.Build) void {
    const t = b.addTest(.{ .root_source_file = b.path("src/b.zig") });
    _ = t;
}
`
	zonB := `.{ .name = "b", .version = "0.1.0", .dependencies = .{ .a = .{ .path = "../a" } } }`

	baseMap := map[string]string{
		"a/build.zig":     buildA,
		"a/build.zig.zon": zonA,
		"a/src/a.zig":     `test "a" {}`,
		"b/build.zig":     buildB,
		"b/build.zig.zon": zonB,
		"b/src/b.zig":     `test "b" {}`,
	}
	headMap := map[string]string{
		"a/build.zig":     buildA + "\n// tweak\n",
		"a/build.zig.zon": `.{ .name = "a", .version = "0.2.0", .dependencies = .{} }`,
		"a/src/a.zig":     `test "a" {}`,
		"b/build.zig":     buildB,
		"b/build.zig.zon": zonB,
		"b/src/b.zig":     `test "b" {}`,
	}
	base := &buildCountTree{Tree: tree.NewMapTree(baseMap)}
	head := &buildCountTree{Tree: tree.NewMapTree(headMap)}

	e := New()
	changed := []string{"a/build.zig", "a/build.zig.zon", "b/build.zig", "b/build.zig.zon"}
	for _, f := range changed {
		e.ClassifyChange(f, base, head, nil)
	}
	// 2 projects * 2 manifest files (build.zig + build.zig.zon) = 4 reads per tree.
	if got := base.manifestReads.Load(); got != 4 {
		t.Fatalf("base manifest reads = %d, want 4 (1 loadProjects pass)", got)
	}
	if got := head.manifestReads.Load(); got != 4 {
		t.Fatalf("head manifest reads = %d, want 4 (1 loadProjects pass)", got)
	}

	if _, err := e.Analyze(context.Background(), head, scancache.New()); err != nil {
		t.Fatal(err)
	}
	if got := head.manifestReads.Load(); got != 4 {
		t.Fatalf("Analyze re-read manifests on cached tree: reads=%d, want 4", got)
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for _, f := range changed {
				e.ClassifyChange(f, base, head, nil)
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = e.Analyze(context.Background(), base, scancache.New())
		}()
	}
	wg.Wait()

	for i := 0; i < 16; i++ {
		tr := tree.NewMapTree(map[string]string{"build.zig": buildA})
		e.projectsOf(tr)
	}
	e.mu.Lock()
	n := len(e.cache)
	e.mu.Unlock()
	if n > 8 {
		t.Fatalf("cache size = %d, want <= 8", n)
	}
}
