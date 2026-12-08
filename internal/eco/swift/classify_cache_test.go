package swift

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

type packageCountTree struct {
	tree.Tree
	manifestReads atomic.Int64
}

func (c *packageCountTree) Read(p string) ([]byte, error) {
	if isManifest(p) {
		c.manifestReads.Add(1)
	}
	return c.Tree.Read(p)
}

func TestClassifyChangeCachesProjectsPerTree(t *testing.T) {
	pkgA := `// swift-tools-version: 5.9
import PackageDescription
let package = Package(
    name: "PkgA",
    targets: [
        .target(name: "PkgA"),
        .testTarget(name: "PkgATests", dependencies: ["PkgA"]),
    ]
)
`
	pkgB := `// swift-tools-version: 5.9
import PackageDescription
let package = Package(
    name: "PkgB",
    dependencies: [.package(path: "../a")],
    targets: [
        .target(name: "PkgB"),
        .testTarget(name: "PkgBTests", dependencies: ["PkgB"]),
    ]
)
`
	baseMap := map[string]string{
		"a/Package.swift":                pkgA,
		"a/Sources/PkgA/main.swift":      "print(1)\n",
		"a/Sources/PkgA/native.c":        "int f(void){return 1;}\n",
		"a/Tests/PkgATests/ATests.swift": "import PkgA\n",
		"a/Package.resolved":             `{"version":2}`,
		"b/Package.swift":                pkgB,
		"b/Sources/PkgB/B.swift":         "public let b = 1\n",
		"b/Tests/PkgBTests/BTests.swift": "import PkgB\n",
		"b/TestPlan.xctestplan":          `{}`,
	}
	headMap := map[string]string{
		"a/Package.swift":                pkgA + "\n// changed\n",
		"a/Sources/PkgA/main.swift":      "print(2)\n",
		"a/Sources/PkgA/native.c":        "int f(void){return 2;}\n",
		"a/Tests/PkgATests/ATests.swift": "import PkgA\n",
		"a/Package.resolved":             `{"version":3}`,
		"b/Package.swift":                pkgB,
		"b/Sources/PkgB/B.swift":         "public let b = 2\n",
		"b/Tests/PkgBTests/BTests.swift": "import PkgB\n",
		"b/TestPlan.xctestplan":          `{"a":1}`,
	}
	base := &packageCountTree{Tree: tree.NewMapTree(baseMap)}
	head := &packageCountTree{Tree: tree.NewMapTree(headMap)}

	e := New()
	changed := []string{"a/Package.swift", "a/Package.resolved", "b/Package.swift", "b/TestPlan.xctestplan", "a/.swiftpm/xcode/xcshareddata/xcschemes/PkgA.xcscheme"}
	for _, f := range changed {
		e.ClassifyChange(f, base, head, nil)
	}
	if got := base.manifestReads.Load(); got != 2 {
		t.Fatalf("base Package.swift reads = %d, want 2 (1 loadProjects pass)", got)
	}
	if got := head.manifestReads.Load(); got != 2 {
		t.Fatalf("head Package.swift reads = %d, want 2 (1 loadProjects pass)", got)
	}

	// Analyze mutates per-run flags (runtimeTools, native, whole); cloning cached project structs must stay race-free and not re-read manifests.
	if _, err := e.Analyze(context.Background(), head, scancache.New()); err != nil {
		t.Fatal(err)
	}
	if got := head.manifestReads.Load(); got != 2 {
		t.Fatalf("Analyze re-read Package.swift on cached tree: reads=%d, want 2", got)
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
		tr := tree.NewMapTree(map[string]string{"Package.swift": pkgA})
		e.projectsOf(tr)
	}
	e.mu.Lock()
	n := len(e.cache)
	e.mu.Unlock()
	if n > 8 {
		t.Fatalf("cache size = %d, want <= 8", n)
	}
}
