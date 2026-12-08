package js

import (
	"slices"
	"testing"
)

func TestPureBarrelExtraction(t *testing.T) {
	t.Run("pure named and type re-exports", func(t *testing.T) {
		src := `
// Pure barrel
export { A, B as C } from './a';
export type { T, U as V } from './types';
export { default as D, type E } from './d';
`
		res := Scan("index.ts", []byte(src))
		if res.Uncertain || res.JS == nil || !res.JS.PureBarrel {
			t.Fatalf("expected PureBarrel=true, got %+v (uncertain=%v %q)", res.JS, res.Uncertain, res.UncertainReason)
		}
		if len(res.JS.ReExports) != 6 {
			t.Fatalf("ReExports = %+v, want 6", res.JS.ReExports)
		}
		if res.JS.ReExports[1].Local != "B" || res.JS.ReExports[1].Exported != "C" || res.JS.ReExports[1].Spec != "./a" {
			t.Fatalf("unexpected aliased re-export: %+v", res.JS.ReExports[1])
		}
		if !res.JS.ReExports[2].TypeOnly || !res.JS.ReExports[5].TypeOnly {
			t.Fatalf("expected TypeOnly on type re-exports: %+v", res.JS.ReExports)
		}
	})

	impureCases := []struct {
		name string
		src  string
	}{
		{"export star", "export * from './a';\nexport { B } from './b';\n"},
		{"export star as ns", "export * as ns from './a';\n"},
		{"side effect import", "import './poly';\nexport { A } from './a';\n"},
		{"local const statement", "export { A } from './a';\nexport const X = 1;\n"},
		{"local statement before re-export", "console.log('init');\nexport { A } from './a';\n"},
		{"local export without from", "export { A }\nexport { B } from './b';\n"},
		{"empty export braces", "export {} from './a';\n"},
		{"triple-slash reference", "/// <reference path=\"./env.d.ts\" />\nexport { A } from './a';\n"},
		{"with import attributes", "export { A } from './a' with { type: 'json' };\n"},
		{"ES2022 string export name", "export { 'a-b' as ab } from './a';\n"},
	}
	for _, tc := range impureCases {
		t.Run("impure/"+tc.name, func(t *testing.T) {
			res := Scan("index.ts", []byte(tc.src))
			if res.JS != nil && res.JS.PureBarrel {
				t.Fatalf("expected PureBarrel=false for %s, got %+v", tc.name, res.JS)
			}
		})
	}
}

func TestImportBindingExtraction(t *testing.T) {
	src := `
import { Foo, Bar as Baz } from './barrel';
import type { MyType } from './types';
import Def, { Named } from './mix';
import * as ns from './star';
import './side-effect';
const req = require('./cjs');
jest.mock('./mocked');
`
	res := Scan("consumer.ts", []byte(src))
	if res.Uncertain || res.JS == nil {
		t.Fatalf("scan failed: uncertain=%v js=%+v", res.Uncertain, res.JS)
	}
	bySpec := map[string]struct {
		names    []string
		typeOnly bool
		opaque   bool
	}{}
	for _, bd := range res.JS.Bindings {
		bySpec[bd.Spec] = struct {
			names    []string
			typeOnly bool
			opaque   bool
		}{bd.Names, bd.TypeOnly, bd.Opaque}
	}
	if b := bySpec["./barrel"]; b.opaque || b.typeOnly || !slices.Equal(b.names, []string{"Foo", "Bar"}) {
		t.Fatalf("./barrel binding = %+v", b)
	}
	if b := bySpec["./types"]; b.opaque || !b.typeOnly || !slices.Equal(b.names, []string{"MyType"}) {
		t.Fatalf("./types binding = %+v", b)
	}
	if b := bySpec["./mix"]; b.opaque || !slices.Equal(b.names, []string{"default", "Named"}) {
		t.Fatalf("./mix binding = %+v", b)
	}
	for _, op := range []string{"./star", "./side-effect", "./cjs", "./mocked"} {
		if b, ok := bySpec[op]; !ok || !b.opaque {
			t.Fatalf("%s binding = %+v (ok=%v), want Opaque=true", op, b, ok)
		}
	}
}
