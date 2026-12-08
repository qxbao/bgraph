package bgraph

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
)

func TestSelectIndexExcludePathspecsAndRuleSafety(t *testing.T) {
	root := testRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.25\n",
		"bgraph.toml": `[index]
exclude = ["vendor_blob/**"]
reason = "huge untracked vendor tree"
`,
		"pkg/a.go":      "package pkg\nfunc A() int { return 1 }\n",
		"pkg/a_test.go": "package pkg\nimport \"testing\"\nfunc TestA(t *testing.T) { if A() != 1 { t.Fatal() } }\n",
	})
	// Drop untracked files inside [index] exclude dir: git status skips them via :(exclude,glob)vendor_blob/**.
	if err := os.MkdirAll(filepath.Join(root, "vendor_blob", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "vendor_blob", "deep", "huge.dat"), []byte("payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	sel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Scope != model.TierNone || len(sel.Tests) != 0 {
		t.Fatalf("untracked excluded files should select nothing: scope=%s tests=%+v changed=%v", sel.Scope, sel.Tests, sel.Changed)
	}

	// Now add an overlapping [[rule]] targeting vendor_blob/trigger.txt: diskIndexExcludes must fail closed
	// (not pass vendor_blob/** to git status) so the [[rule]] still fires on an untracked vendor_blob/trigger.txt!
	rulesWithOverlap := `[index]
exclude = ["vendor_blob/**"]
reason = "huge untracked vendor tree"

[[rule]]
paths = ["vendor_blob/trigger.txt"]
affects = ["pkg"]
reason = "trigger pkg tests"
`
	if err := os.WriteFile(filepath.Join(root, "bgraph.toml"), []byte(rulesWithOverlap), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "vendor_blob", "trigger.txt"), []byte("go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Commit bgraph.toml first so bgraph.toml itself doesn't widen to full.
	gitRun(t, root, "add", "bgraph.toml")
	gitRun(t, root, "commit", "-q", "-m", "add overlapping rule")

	sel2, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selectedUnits(sel2), []string{"go:pkg"}) {
		t.Fatalf("overlapping [[rule]] on untracked excluded path must still fire: got %v (scope=%s widening=%+v)", selectedUnits(sel2), sel2.Scope, sel2.Widening)
	}
}

func TestIndexExcludeFailClosedOnUntrackedDependentsAndUnresolved(t *testing.T) {
	t.Run("go embed pattern fires on untracked excluded asset", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			"go.mod": "module example.com/emb\n\ngo 1.25\n",
			"bgraph.toml": `[index]
exclude = ["assets/**"]
reason = "large generated assets"
`,
			"assets/seed.txt": "hello\n",
			"emb_test.go": `package emb

import (
	"embed"
	"testing"
)

//go:embed assets/*
var assetsFS embed.FS

func TestEmb(t *testing.T) { _ = assetsFS }
`,
		})
		if err := os.WriteFile(filepath.Join(root, "assets", "untracked.txt"), []byte("new\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		ix, err := Open(ctx, root, Options{MemoryOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()

		sel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(selectedUnits(sel), []string{"go:."}) {
			t.Fatalf("untracked assets/untracked.txt under //go:embed assets/* must select go:., got %v (scope=%s changed=%v)",
				selectedUnits(sel), sel.Scope, sel.Changed)
		}
	})

	t.Run("python dynamic import scope fires on untracked excluded plugin", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			"bgraph.toml": `[index]
exclude = ["app/plugins/**"]
reason = "third-party plugins"
`,
			"app/pyproject.toml":       "[project]\nname = \"app\"\nversion = \"0.1.0\"\n[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n",
			"app/loader.py":            "import importlib\n\ndef load(name):\n    return importlib.import_module(name)\n",
			"app/tests/test_loader.py": "from loader import load\n\ndef test_load():\n    assert callable(load)\n",
		})
		if err := os.MkdirAll(filepath.Join(root, "app", "plugins"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "app", "plugins", "untracked_plugin.py"), []byte("X = 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		ix, err := Open(ctx, root, Options{MemoryOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()

		sel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(selectedUnits(sel), []string{"app/tests/test_loader.py"}) {
			t.Fatalf("untracked app/plugins/untracked_plugin.py inside importlib scope must select app/tests/test_loader.py, got %v (scope=%s changed=%v widening=%+v)",
				selectedUnits(sel), sel.Scope, sel.Changed, sel.Widening)
		}
	})

	t.Run("leaf import resolves untracked file under excluded dir without bogus unknown_import", func(t *testing.T) {
		root := testRepo(t, map[string]string{
			"bgraph.toml": `[index]
exclude = ["upstream/**"]
reason = "vendored upstream"
`,
			"web/package.json": `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`,
			"web/a.test.js":    "const x = 1;\nconsole.log(x);\n",
			"web/b.test.js":    "console.log('b');\n",
		})
		if err := os.MkdirAll(filepath.Join(root, "upstream", "lib"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "upstream", "lib", "untracked.js"), []byte("module.exports = 42;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "web", "a.test.js"), []byte("const u = require('../upstream/lib/untracked.js');\nconsole.log(u);\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		ix, err := Open(ctx, root, Options{MemoryOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()

		sel, err := ix.Select(ctx, Change{Base: "HEAD", Worktree: true})
		if err != nil {
			t.Fatal(err)
		}
		if sel.Scope != model.TierGraph || !slices.Equal(selectedUnits(sel), []string{"web/a.test.js"}) || len(sel.Widening) != 0 {
			t.Fatalf("leaf require into untracked excluded file must resolve cleanly without unknown_import widening: scope=%s tests=%v widening=%+v",
				sel.Scope, selectedUnits(sel), sel.Widening)
		}
	})
}

func TestInitRefusesAutoExcludingDirWithContractSpec(t *testing.T) {
	root := testRepo(t, map[string]string{
		"dist/openapi.json": `{"openapi":"3.1.0","info":{"title":"Demo","version":"1.0"},"paths":{"/orders":{"get":{"operationId":"getOrders"}}}}`,
		"go.mod":            "module example.com/demo\n\ngo 1.25\n",
		"orders/o.go":       "package orders\nfunc getOrders() int { return 1 }\n",
		"orders/o_test.go":  "package orders\nimport \"testing\"\nfunc TestOrders(t *testing.T) { _ = getOrders() }\n",
	})
	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	rep, err := ix.Init(ctx, InitOptions{})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	for _, ex := range rep.IndexExclude {
		if ex == "dist/**" {
			t.Fatalf("Init must not auto-exclude dist/** when dist/openapi.json has matched consumers; got excludes=%v", rep.IndexExclude)
		}
	}
}
