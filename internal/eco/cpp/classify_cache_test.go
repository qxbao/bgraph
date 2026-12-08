package cpp

import (
	"context"
	"path"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

type manifestCountTree struct {
	tree.Tree
	manifestReads atomic.Int64
}

func (c *manifestCountTree) Read(p string) ([]byte, error) {
	if manifestSystem(p) != "" {
		c.manifestReads.Add(1)
	}
	return c.Tree.Read(p)
}

func TestClassifyChangeCachesProjectsPerTree(t *testing.T) {
	baseMap := map[string]string{
		"a/CMakeLists.txt": "cmake_minimum_required(VERSION 3.16)\nproject(a)\nenable_testing()\nadd_executable(ta main.cpp)\nadd_test(NAME ta COMMAND ta)\n",
		"a/main.cpp":       "int main(){return 0;}\n",
		"b/CMakeLists.txt": "cmake_minimum_required(VERSION 3.16)\nproject(b)\nenable_testing()\nadd_executable(tb main.cpp)\nadd_test(NAME tb COMMAND tb)\n",
		"b/main.cpp":       "int main(){return 0;}\n",
	}
	headMap := map[string]string{
		"a/CMakeLists.txt": "cmake_minimum_required(VERSION 3.16)\nproject(a)\nenable_testing()\nadd_executable(ta main.cpp extra.cpp)\nadd_test(NAME ta COMMAND ta)\n",
		"a/main.cpp":       "int main(){return 0;}\n",
		"a/extra.cpp":      "int f(){return 1;}\n",
		"b/CMakeLists.txt": "cmake_minimum_required(VERSION 3.16)\nproject(b)\nenable_testing()\nadd_executable(tb main.cpp)\nadd_test(NAME tb COMMAND tb)\n",
		"b/main.cpp":       "int main(){return 0;}\n",
	}
	base := &manifestCountTree{Tree: tree.NewMapTree(baseMap)}
	head := &manifestCountTree{Tree: tree.NewMapTree(headMap)}

	e := New()
	// Calling ClassifyChange across multiple changed files must discover each tree only once (2 manifests per tree).
	changed := []string{"a/CMakeLists.txt", "b/CMakeLists.txt", "a/CMakePresets.json", "b/foo.cmake", "a/conan.lock"}
	for _, f := range changed {
		e.ClassifyChange(f, base, head, nil)
	}
	if got := base.manifestReads.Load(); got != 2 {
		t.Fatalf("base manifest reads = %d, want 2 (1 discovery pass)", got)
	}
	if got := head.manifestReads.Load(); got != 2 {
		t.Fatalf("head manifest reads = %d, want 2 (1 discovery pass)", got)
	}

	// Analyze on an already-cached tree must reuse the cached discovery with 0 extra manifest reads.
	if _, err := e.Analyze(context.Background(), head, scancache.New()); err != nil {
		t.Fatal(err)
	}
	if got := head.manifestReads.Load(); got != 2 {
		t.Fatalf("Analyze re-read manifests on cached tree: reads=%d, want 2", got)
	}

	// Concurrent Analyze + ClassifyChange must be race-free.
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

	// Cache remains bounded when many distinct trees are queried.
	for i := 0; i < 16; i++ {
		tr := tree.NewMapTree(map[string]string{
			path.Join("p", "CMakeLists.txt"): "cmake_minimum_required(VERSION 3.16)\nproject(p)\n",
		})
		e.projectsOf(tr)
	}
	e.mu.Lock()
	n := len(e.cache)
	e.mu.Unlock()
	if n > 8 {
		t.Fatalf("cache size = %d, want <= 8", n)
	}
}
