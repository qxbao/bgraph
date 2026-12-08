package scancache

import (
	"reflect"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

func TestJSCodecRoundTrip(t *testing.T) {
	r := model.ScanResult{
		Imports: []model.ImportRef{
			{Spec: "./a", Kind: model.ImportReExport, Line: 1},
			{Spec: "./b", Kind: model.ImportTypeOnly, Line: 2},
			{Spec: "./c", Kind: model.ImportStatic, Line: 3},
		},
		JS: &model.JSScan{
			PureBarrel: true,
			ReExports: []model.JSReExport{
				{Spec: "./a", Exported: "Foo", Local: "foo", Line: 1},
				{Spec: "./b", Exported: "BarType", Local: "BarType", TypeOnly: true, Line: 2},
			},
			Bindings: []model.JSImportBinding{
				{Spec: "./c", Names: []string{"baz", "qux"}, Line: 3},
				{Spec: "./d", Names: []string{"default"}, TypeOnly: true, Line: 5},
				{Spec: "./e", Opaque: true, Line: 6},
			},
		},
	}

	got, err := decode(encode(r))
	if err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if !reflect.DeepEqual(got, r) {
		t.Fatalf("round-trip mismatch:\n got: %+v (JS=%+v)\nwant: %+v (JS=%+v)", got, got.JS, r, r.JS)
	}

	// Truncated JSScan payload must fail closed with an error.
	buf := encode(r)
	for cut := len(buf) - 1; cut >= len(buf)-12 && cut >= 0; cut-- {
		if _, err := decode(buf[:cut]); err == nil {
			t.Fatalf("expected error for truncated JS payload at cut=%d (len=%d)", cut, len(buf))
		}
	}
}

func TestJSScanPersistentSQLiteRoundTrip(t *testing.T) {
	dir := t.TempDir()
	tr := tree.NewMapTree(map[string]string{
		"src/index.ts": `
export { alpha as A } from './a'
export type { Beta } from './b'
`,
		"src/consumer.ts": `
import { A } from './index'
import type { Beta } from './index'
export const x = A
export type Y = Beta
`,
	})

	c1, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	wantIdx, err := c1.Scan(tr, "src/index.ts")
	if err != nil {
		t.Fatal(err)
	}
	wantCon, err := c1.Scan(tr, "src/consumer.ts")
	if err != nil {
		t.Fatal(err)
	}
	if wantIdx.JS == nil || !wantIdx.JS.PureBarrel || len(wantIdx.JS.ReExports) != 2 {
		t.Fatalf("unexpected barrel scan: %+v", wantIdx.JS)
	}
	if wantCon.JS == nil || wantCon.JS.PureBarrel || len(wantCon.JS.Bindings) != 2 {
		t.Fatalf("unexpected consumer scan: %+v", wantCon.JS)
	}
	if err := c1.Close(); err != nil {
		t.Fatal(err)
	}

	c2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	ct := &countTree{Tree: tr}
	gotIdx, err := c2.Scan(ct, "src/index.ts")
	if err != nil {
		t.Fatal(err)
	}
	gotCon, err := c2.Scan(ct, "src/consumer.ts")
	if err != nil {
		t.Fatal(err)
	}
	if ct.reads.Load() != 0 {
		t.Fatalf("warm JS scan read %d files, want 0", ct.reads.Load())
	}
	if !reflect.DeepEqual(norm(gotIdx), norm(wantIdx)) {
		t.Fatalf("index mismatch:\n got=%+v (JS=%+v)\nwant=%+v (JS=%+v)", gotIdx, gotIdx.JS, wantIdx, wantIdx.JS)
	}
	if !reflect.DeepEqual(norm(gotCon), norm(wantCon)) {
		t.Fatalf("consumer mismatch:\n got=%+v (JS=%+v)\nwant=%+v (JS=%+v)", gotCon, gotCon.JS, wantCon, wantCon.JS)
	}
}
