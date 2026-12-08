package node_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/node"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

func runNodeSelect(t *testing.T, base, head map[string]string, editPath string, rf *rules.File) []string {
	t.Helper()
	res := selector.Run(context.Background(), selector.Input{
		Base:     "b",
		Head:     "h",
		BaseTree: tree.NewMapTree(base),
		HeadTree: tree.NewMapTree(head),
		Changed:  []selector.Changed{{Path: editPath, Status: 'M', OldMode: "100644", NewMode: "100644"}},
		Ecos:     []eco.Ecosystem{node.New(rf)},
		Scanner:  scancache.New(),
		Rules:    rf,
	})
	return selectedUnits(res)
}

func make20LeafBarrelRepo(sideEffectsFalse bool) map[string]string {
	pkgJSON := `{"name":"app","devDependencies":{"vitest":"1.0.0"}}`
	if sideEffectsFalse {
		pkgJSON = `{"name":"app","sideEffects":false,"devDependencies":{"vitest":"1.0.0"}}`
	}
	files := map[string]string{
		"package.json": pkgJSON,
	}
	var barrel strings.Builder
	for i := 1; i <= 20; i++ {
		name := fmt.Sprintf("L%02d", i)
		leaf := fmt.Sprintf("src/leaf%02d.ts", i)
		test := fmt.Sprintf("src/leaf%02d.test.ts", i)
		files[leaf] = fmt.Sprintf("export const %s = %d;\nexport type T%02d = { v: number };\n", name, i, i)
		files[test] = fmt.Sprintf("import { %s } from './index';\nexport const r = %s;\n", name, name)
		fmt.Fprintf(&barrel, "export { %s } from './leaf%02d';\nexport type { T%02d } from './leaf%02d';\n", name, i, i, i)
	}
	files["src/index.ts"] = barrel.String()
	return files
}

func TestBarrelNarrowing20LeavesPrecisionAndSafety(t *testing.T) {
	t.Run("sideEffects:false narrows 20-leaf barrel to 1 consumer (95% cut)", func(t *testing.T) {
		base := make20LeafBarrelRepo(true)
		head := maps.Clone(base)
		head["src/leaf01.ts"] = "export const L01 = 999;\nexport type T01 = { v: number };\n"
		got := runNodeSelect(t, base, head, "src/leaf01.ts", nil)
		want := []string{"src/leaf01.test.ts"}
		if !slices.Equal(got, want) {
			t.Fatalf("selected = %v, want %v", got, want)
		}
	})

	t.Run("opt-in [precision] barrel_narrowing = true narrows without sideEffects:false", func(t *testing.T) {
		rf, err := rules.Parse(rules.FileName, []byte("[precision]\nbarrel_narrowing = true\n"))
		if err != nil {
			t.Fatal(err)
		}
		base := make20LeafBarrelRepo(false)
		head := maps.Clone(base)
		head["src/leaf01.ts"] = "export const L01 = 999;\nexport type T01 = { v: number };\n"
		got := runNodeSelect(t, base, head, "src/leaf01.ts", rf)
		want := []string{"src/leaf01.test.ts"}
		if !slices.Equal(got, want) {
			t.Fatalf("selected = %v, want %v", got, want)
		}
	})

	t.Run("default without sideEffects:false fails closed for runtime imports but narrows import type", func(t *testing.T) {
		base := map[string]string{
			"package.json":       `{"name":"app","devDependencies":{"vitest":"1.0.0"}}`,
			"src/a.ts":           `export const A = 1; export type TA = { a: number };`,
			"src/b.ts":           `export const B = 2; export type TB = { b: number };`,
			"src/index.ts":       "export { A } from './a';\nexport { B } from './b';\nexport type { TA } from './a';\nexport type { TB } from './b';\n",
			"src/rt_a.test.ts":   `import { A } from './index'; export const x = A;`,
			"src/rt_b.test.ts":   `import { B } from './index'; export const x = B;`,
			"src/type_a.test.ts": `import type { TA } from './index'; export const x: TA = { a: 1 };`,
			"src/type_b.test.ts": `import type { TB } from './index'; export const x: TB = { b: 2 };`,
		}
		head := maps.Clone(base)
		head["src/a.ts"] = `export const A = 9; export type TA = { a: string };`
		got := runNodeSelect(t, base, head, "src/a.ts", nil)
		// Runtime consumers fail closed (both rt_a and rt_b run); pure type consumer type_b is narrowed out!
		want := []string{"src/rt_a.test.ts", "src/rt_b.test.ts", "src/type_a.test.ts"}
		if !slices.Equal(got, want) {
			t.Fatalf("selected = %v, want %v", got, want)
		}
	})

	t.Run("editing the barrel itself selects all consumers", func(t *testing.T) {
		base := make20LeafBarrelRepo(true)
		head := maps.Clone(base)
		head["src/index.ts"] = base["src/index.ts"] + "export { L01 as Extra } from './leaf01';\n"
		got := runNodeSelect(t, base, head, "src/index.ts", nil)
		if len(got) != 20 {
			t.Fatalf("editing barrel selected %d tests, want all 20", len(got))
		}
	})

	t.Run("side-effecting barrel fails closed even with sideEffects:false", func(t *testing.T) {
		base := map[string]string{
			"package.json":  `{"name":"app","sideEffects":false,"devDependencies":{"vitest":"1.0.0"}}`,
			"src/a.ts":      `export const A = 1;`,
			"src/b.ts":      `export const B = 2;`,
			"src/index.ts":  "console.log('side effect');\nexport { A } from './a';\nexport { B } from './b';\n",
			"src/a.test.ts": `import { A } from './index'; export const x = A;`,
			"src/b.test.ts": `import { B } from './index'; export const x = B;`,
		}
		head := maps.Clone(base)
		head["src/a.ts"] = `export const A = 2;`
		got := runNodeSelect(t, base, head, "src/a.ts", nil)
		want := []string{"src/a.test.ts", "src/b.test.ts"}
		if !slices.Equal(got, want) {
			t.Fatalf("impure barrel must fail closed: selected = %v, want %v", got, want)
		}
	})

	t.Run("export star fails closed even with sideEffects:false", func(t *testing.T) {
		base := map[string]string{
			"package.json":  `{"name":"app","sideEffects":false,"devDependencies":{"vitest":"1.0.0"}}`,
			"src/a.ts":      `export const A = 1;`,
			"src/b.ts":      `export const B = 2;`,
			"src/index.ts":  "export * from './a';\nexport { B } from './b';\n",
			"src/a.test.ts": `import { A } from './index'; export const x = A;`,
			"src/b.test.ts": `import { B } from './index'; export const x = B;`,
		}
		head := maps.Clone(base)
		head["src/a.ts"] = `export const A = 2;`
		got := runNodeSelect(t, base, head, "src/a.ts", nil)
		want := []string{"src/a.test.ts", "src/b.test.ts"}
		if !slices.Equal(got, want) {
			t.Fatalf("export * barrel must fail closed: selected = %v, want %v", got, want)
		}
	})

	t.Run("opaque consumers (namespace, require, side-effect, jest.mock) stay fail-closed while named consumers narrow", func(t *testing.T) {
		base := map[string]string{
			"package.json":        `{"name":"app","sideEffects":false,"devDependencies":{"vitest":"1.0.0"}}`,
			"src/a.ts":            `export const A = 1;`,
			"src/b.ts":            `export const B = 2;`,
			"src/index.ts":        "export { A } from './a';\nexport { B as BAlias } from './b';\n",
			"src/named_a.test.ts": `import { A } from './index'; export const x = A;`,
			"src/named_b.test.ts": `import { BAlias } from './index'; export const x = BAlias;`,
			"src/ns.test.ts":      `import * as ns from './index'; export const x = ns;`,
			"src/req.test.ts":     `const m = require('./index'); export const x = m;`,
			"src/side.test.ts":    `import './index'; export const x = 1;`,
			"src/mock.test.ts":    `import { BAlias } from './index'; jest.mock('./index'); export const x = BAlias;`,
		}
		head := maps.Clone(base)
		head["src/a.ts"] = `export const A = 2;`
		got := runNodeSelect(t, base, head, "src/a.ts", nil)
		want := []string{"src/mock.test.ts", "src/named_a.test.ts", "src/ns.test.ts", "src/req.test.ts", "src/side.test.ts"}
		if !slices.Equal(got, want) {
			t.Fatalf("selected = %v, want %v", got, want)
		}
	})

	t.Run("chained pure barrels and aliased re-exports narrow transitively", func(t *testing.T) {
		base := map[string]string{
			"package.json":     `{"name":"app","sideEffects":false,"devDependencies":{"vitest":"1.0.0"}}`,
			"src/a.ts":         `export const origA = 1;`,
			"src/b.ts":         `export const origB = 2;`,
			"src/sub/index.ts": "export { origA as midA } from '../a';\nexport { origB as midB } from '../b';\n",
			"src/index.ts":     "export { midA as pubA, midB as pubB } from './sub/index';\n",
			"src/a.test.ts":    `import { pubA } from './index'; export const x = pubA;`,
			"src/b.test.ts":    `import { pubB } from './index'; export const x = pubB;`,
		}
		head := maps.Clone(base)
		head["src/a.ts"] = `export const origA = 99;`
		got := runNodeSelect(t, base, head, "src/a.ts", nil)
		want := []string{"src/a.test.ts"}
		if !slices.Equal(got, want) {
			t.Fatalf("chained barrel selected = %v, want %v", got, want)
		}
	})
}
