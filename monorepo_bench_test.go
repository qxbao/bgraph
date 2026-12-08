package bgraph_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
)

func buildSyntheticMonorepo(b *testing.B, nNodePkgs, filesPerNode, nGoPkgs, nPyPkgs int) (dir, baseOID, headOID string) {
	b.Helper()
	dir = b.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=bench", "GIT_AUTHOR_EMAIL=bench@example.com",
			"GIT_COMMITTER_NAME=bench", "GIT_COMMITTER_EMAIL=bench@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}

	git("init", "-q", "-b", "main")
	write("package.json", `{"name":"mono","private":true,"workspaces":["packages/*"],"devDependencies":{"jest":"29.0.0"}}`)
	write("__mocks__/global-mock.ts", `export default {}`)

	for p := range nNodePkgs {
		pdir := fmt.Sprintf("packages/p%02d", p)
		write(pdir+"/package.json", fmt.Sprintf(`{"name":"@mono/p%02d","devDependencies":{"jest":"29.0.0"}}`, p))
		write(pdir+"/__mocks__/ext.ts", "export default {}\n")
		for f := range filesPerNode {
			next := (f + 1) % filesPerNode
			if f == filesPerNode-1 {
				write(fmt.Sprintf("%s/src/f%02d.ts", pdir, f), fmt.Sprintf("export const v%d = %d;\n", f, f))
			} else {
				write(fmt.Sprintf("%s/src/f%02d.ts", pdir, f), fmt.Sprintf("import { v%d } from './f%02d';\nexport const v%d = v%d + 1;\n", next, next, f, next))
			}
		}
		write(pdir+"/src/index.test.ts", "import { v0 } from './f00';\nimport ext from 'ext';\nexport { v0, ext };\n")
	}

	write("go/go.mod", "module example.com/mono\n\ngo 1.25\n")
	for p := range nGoPkgs {
		pdir := fmt.Sprintf("go/pkg%02d", p)
		for f := range 10 {
			write(fmt.Sprintf("%s/f%02d.go", pdir, f), fmt.Sprintf("package pkg%02d\nfunc F%02d() int { return %d }\n", p, f, f))
		}
		write(pdir+"/pkg_test.go", fmt.Sprintf("package pkg%02d\nimport \"testing\"\nfunc TestPkg(t *testing.T) { _ = F00() }\n", p))
	}

	write("py/pyproject.toml", "[project]\nname = \"pymono\"\nversion = \"1.0.0\"\n")
	write("py/pkg/__init__.py", "")
	for p := range nPyPkgs {
		write(fmt.Sprintf("py/pkg/m%02d.py", p), fmt.Sprintf("import importlib\nX = %d\ndef load(n): return importlib.import_module(n)\n", p))
		write(fmt.Sprintf("py/tests/test_m%02d.py", p), fmt.Sprintf("import pkg.m%02d\n", p))
	}

	git("add", ".")
	git("commit", "-q", "-m", "base")
	baseOID = strings.TrimSpace(git("rev-parse", "HEAD"))

	// Modify one file in each ecosystem for head commit.
	write("packages/p00/src/f00.ts", "import { v1 } from './f01';\nexport const v0 = v1 + 2;\n")
	write("go/pkg00/f00.go", "package pkg00\nfunc F00() int { return 99 }\n")
	write("py/pkg/m00.py", "import importlib\nX = 99\ndef load(n): return importlib.import_module(n)\n")
	git("add", ".")
	git("commit", "-q", "-m", "head")
	headOID = strings.TrimSpace(git("rev-parse", "HEAD"))
	return dir, baseOID, headOID
}

func BenchmarkSelectMonorepo(b *testing.B) {
	// ~1,800+ files across 40 Node packages, 20 Go packages, and 20 Python packages.
	dir, baseOID, headOID := buildSyntheticMonorepo(b, 40, 35, 20, 20)
	ctx := context.Background()

	b.Run("cold-commit", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			b.StopTimer()
			stateDir := b.TempDir()
			b.StartTimer()
			ix, err := bgraph.Open(ctx, dir, bgraph.Options{StateDir: stateDir})
			if err != nil {
				b.Fatal(err)
			}
			sel, err := ix.Select(ctx, bgraph.Change{Base: baseOID, Head: headOID})
			if err != nil {
				_ = ix.Close()
				b.Fatal(err)
			}
			if len(sel.Tests) == 0 {
				_ = ix.Close()
				b.Fatal("expected selected tests")
			}
			_ = ix.Close()
		}
	})

	b.Run("warm-sqlite", func(b *testing.B) {
		stateDir := b.TempDir()
		ix0, err := bgraph.Open(ctx, dir, bgraph.Options{StateDir: stateDir})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := ix0.Select(ctx, bgraph.Change{Base: baseOID, Head: headOID}); err != nil {
			_ = ix0.Close()
			b.Fatal(err)
		}
		_ = ix0.Close()
		// Remove .bgs snapshots so warm-sqlite specifically measures batched SQLite Prefetch + parallel Analyze.
		_ = os.RemoveAll(filepath.Join(stateDir, "analysis"))

		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			ix, err := bgraph.Open(ctx, dir, bgraph.Options{StateDir: stateDir})
			if err != nil {
				b.Fatal(err)
			}
			sel, err := ix.Select(ctx, bgraph.Change{Base: baseOID, Head: headOID})
			if err != nil {
				_ = ix.Close()
				b.Fatal(err)
			}
			if len(sel.Tests) == 0 {
				_ = ix.Close()
				b.Fatal("expected selected tests")
			}
			_ = ix.Close()
			b.StopTimer()
			_ = os.RemoveAll(filepath.Join(stateDir, "analysis"))
			b.StartTimer()
		}
	})
}
