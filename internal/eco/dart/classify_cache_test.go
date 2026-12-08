package dart

import (
	"context"
	"path"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

type pubspecCountTree struct {
	tree.Tree
	manifestReads atomic.Int64
}

func (c *pubspecCountTree) Read(p string) ([]byte, error) {
	if path.Base(p) == "pubspec.yaml" {
		c.manifestReads.Add(1)
	}
	return c.Tree.Read(p)
}

func TestClassifyChangeCachesRepoPerTree(t *testing.T) {
	baseMap := map[string]string{
		"pkg_a/pubspec.yaml":          "name: pkg_a\nenvironment:\n  sdk: ^3.0.0\n",
		"pkg_a/test/a_test.dart":      "void main() {}\n",
		"pkg_b/pubspec.yaml":          "name: pkg_b\nenvironment:\n  sdk: ^3.0.0\ndependencies:\n  pkg_a:\n    path: ../pkg_a\n",
		"pkg_b/test/b_test.dart":      "void main() {}\n",
		"pkg_a/pubspec.lock":          "packages: {}\n",
		"pkg_a/dart_test.yaml":        "timeout: 1x\n",
		"pkg_b/build.yaml":            "targets: {}\n",
		"pkg_a/analysis_options.yaml": "linter:\n  rules: []\n",
	}
	headMap := map[string]string{
		"pkg_a/pubspec.yaml":          "name: pkg_a\nversion: 1.0.1\nenvironment:\n  sdk: ^3.0.0\n",
		"pkg_a/test/a_test.dart":      "void main() {}\n",
		"pkg_b/pubspec.yaml":          "name: pkg_b\nenvironment:\n  sdk: ^3.0.0\ndependencies:\n  pkg_a:\n    path: ../pkg_a\n",
		"pkg_b/test/b_test.dart":      "void main() {}\n",
		"pkg_a/pubspec.lock":          "packages: {x: {}}\n",
		"pkg_a/dart_test.yaml":        "timeout: 2x\n",
		"pkg_b/build.yaml":            "targets: {a: {}}\n",
		"pkg_a/analysis_options.yaml": "linter:\n  rules: []\n",
	}
	base := &pubspecCountTree{Tree: tree.NewMapTree(baseMap)}
	head := &pubspecCountTree{Tree: tree.NewMapTree(headMap)}

	e := New(nil)
	changed := []string{"pkg_a/pubspec.yaml", "pkg_a/pubspec.lock", "pkg_a/dart_test.yaml", "pkg_b/build.yaml", "pkg_a/analysis_options.yaml"}
	for _, f := range changed {
		e.ClassifyChange(f, base, head, nil)
	}
	if got := base.manifestReads.Load(); got != 2 {
		t.Fatalf("base pubspec reads = %d, want 2 (1 loadRepo pass)", got)
	}
	if got := head.manifestReads.Load(); got != 2 {
		t.Fatalf("head pubspec reads = %d, want 2 (1 loadRepo pass)", got)
	}

	if _, err := e.Analyze(context.Background(), head, scancache.New()); err != nil {
		t.Fatal(err)
	}
	if got := head.manifestReads.Load(); got != 2 {
		t.Fatalf("Analyze re-read pubspecs on cached tree: reads=%d, want 2", got)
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
		tr := tree.NewMapTree(map[string]string{"pubspec.yaml": "name: p\n"})
		e.repoOf(tr)
	}
	e.mu.Lock()
	n := len(e.cache)
	e.mu.Unlock()
	if n > 8 {
		t.Fatalf("cache size = %d, want <= 8", n)
	}
}
