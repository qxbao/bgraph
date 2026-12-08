package node_test

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/eco/node"
	"github.com/qxbao/bgraph/internal/eco/python"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

func TestWorkspacePackageJSONSelectsDownstreamConsumers(t *testing.T) {
	base := map[string]string{
		"package.json":                 `{"name":"mono","private":true,"workspaces":["packages/*"]}`,
		"packages/lib/package.json":    `{"name":"@mono/lib","version":"1.0.0","exports":{".":"./src/v1.ts"},"devDependencies":{"vitest":"1.0.0"}}`,
		"packages/lib/src/v1.ts":       `export const v = 1`,
		"packages/lib/src/v2.ts":       `export const v = 2`,
		"packages/lib/src/lib.test.ts": `import { v } from "./v1"; export const t = v`,
		"packages/app/package.json":    `{"name":"@mono/app","version":"1.0.0","dependencies":{"@mono/lib":"workspace:*"},"devDependencies":{"vitest":"1.0.0"}}`,
		"packages/app/src/app.test.ts": `import { v } from "@mono/lib"; export const t = v`,
		"packages/other/package.json":  `{"name":"@mono/other","version":"1.0.0","devDependencies":{"vitest":"1.0.0"}}`,
		"packages/other/src/o.test.ts": `export const ok = true`,
	}

	t.Run("modifying exports selects both lib and downstream app tests", func(t *testing.T) {
		head := maps.Clone(base)
		head["packages/lib/package.json"] = `{"name":"@mono/lib","version":"1.0.0","exports":{".":"./src/v2.ts"},"devDependencies":{"vitest":"1.0.0"}}`
		res := selector.Run(context.Background(), selector.Input{
			Base:     "b",
			Head:     "h",
			BaseTree: tree.NewMapTree(base),
			HeadTree: tree.NewMapTree(head),
			Changed:  []selector.Changed{{Path: "packages/lib/package.json", Status: 'M', OldMode: "100644", NewMode: "100644"}},
			Ecos:     []eco.Ecosystem{node.New(nil)},
			Scanner:  scancache.New(),
		})
		got := selectedUnits(res)
		want := []string{"packages/app/src/app.test.ts", "packages/lib/src/lib.test.ts"}
		if !slices.Equal(got, want) {
			t.Fatalf("selected = %v, want %v (widening=%+v)", got, want, res.Selection.Widening)
		}
	})

	t.Run("deleting workspace package.json still selects downstream app tests", func(t *testing.T) {
		head := maps.Clone(base)
		delete(head, "packages/lib/package.json")
		res := selector.Run(context.Background(), selector.Input{
			Base:     "b",
			Head:     "h",
			BaseTree: tree.NewMapTree(base),
			HeadTree: tree.NewMapTree(head),
			Changed:  []selector.Changed{{Path: "packages/lib/package.json", Status: 'D', OldMode: "100644"}},
			Ecos:     []eco.Ecosystem{node.New(nil)},
			Scanner:  scancache.New(),
		})
		got := selectedUnits(res)
		if !slices.Contains(got, "packages/app/src/app.test.ts") {
			t.Fatalf("downstream consumer packages/app/src/app.test.ts missed on package.json delete: got=%v widening=%+v", got, res.Selection.Widening)
		}
	})
}

func TestRootNodeManifestAndConfigDoNotWidenOtherEcosystems(t *testing.T) {
	base := map[string]string{
		"package.json":          `{"name":"poly","private":true,"devDependencies":{"vitest":"1.0.0"}}`,
		"tsconfig.json":         `{"compilerOptions":{"strict":false}}`,
		"vitest.config.ts":      `export default {}`,
		"src/app.test.ts":       `export const ok = true`,
		"pyproject.toml":        "[project]\nname = \"poly\"\nversion = \"1.0.0\"\n",
		"tests/test_py.py":      "def test_ok():\n    assert True\n",
		"backend/go.mod":        "module example.com/poly\n\ngo 1.25\n",
		"backend/pkg/a.go":      "package pkg\nfunc A() int { return 1 }\n",
		"backend/pkg/a_test.go": "package pkg\nimport \"testing\"\nfunc TestA(t *testing.T) { _ = A() }\n",
	}

	cases := []struct {
		name string
		path string
		body string
	}{
		{"root package.json", "package.json", `{"name":"poly","private":true,"type":"module","devDependencies":{"vitest":"1.0.0"}}`},
		{"root tsconfig.json", "tsconfig.json", `{"compilerOptions":{"strict":true}}`},
		{"root vitest.config.ts", "vitest.config.ts", `export default { test: { globals: true } }`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			head := maps.Clone(base)
			head[tc.path] = tc.body
			res := selector.Run(context.Background(), selector.Input{
				Base:     "b",
				Head:     "h",
				BaseTree: tree.NewMapTree(base),
				HeadTree: tree.NewMapTree(head),
				Changed:  []selector.Changed{{Path: tc.path, Status: 'M', OldMode: "100644", NewMode: "100644"}},
				Ecos:     []eco.Ecosystem{node.New(nil), python.New(nil), golang.New(nil)},
				Scanner:  scancache.New(),
			})
			got := selectedUnits(res)
			want := []string{"src/app.test.ts"}
			if !slices.Equal(got, want) {
				t.Fatalf("selected = %v, want only Node tests %v (widening=%+v)", got, want, res.Selection.Widening)
			}
			for _, w := range res.Selection.Widening {
				if w.Path == tc.path && w.Eco != node.Name {
					t.Errorf("widening for %s has Eco=%q, want %q", tc.path, w.Eco, node.Name)
				}
			}
			if res.Selection.Scope == model.TierFull {
				t.Fatalf("unexpected TierFull for %s", tc.path)
			}
		})
	}
}
