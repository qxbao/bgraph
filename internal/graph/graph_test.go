package graph

import (
	"testing"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
)

func TestWalkTainted(t *testing.T) {
	g := Build(&eco.Analysis{Edges: []model.Edge{
		{From: "lib", To: "a.go", Kind: model.EdgeImplicit, Spec: "package file"},
		{From: "u1", To: "lib", Kind: model.EdgeImport},
		{From: "u2", To: "lib", Kind: model.EdgeFixtureData},
		{From: "u3", To: "u2", Kind: model.EdgeImport},
		{From: "u4", To: "lib", Kind: model.EdgeImport},
		{From: "u4", To: "u2", Kind: model.EdgeImport},
		{From: "u5", To: "dir/**", Kind: model.EdgePattern},
		{From: "u6", To: "b.go", Kind: model.EdgeImport},
	}})
	plain := func(e model.Edge) bool { return e.Kind == model.EdgeImport || e.Kind == model.EdgeImplicit }
	got := g.WalkTainted([]string{"a.go", "dir/c.txt"}, plain)
	want := map[string]bool{"u2": true, "u3": true, "u4": true, "u5": true}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k := range want {
		if !got[k] {
			t.Errorf("missing %s in %v", k, got)
		}
	}
}

func TestWalkSkippingAndIncoming(t *testing.T) {
	g := Build(&eco.Analysis{Edges: []model.Edge{
		{From: "<golib:p>", To: "p/a.go", Kind: model.EdgeImplicit, Spec: "package file"},
		{From: "<golib:p>", To: "p/b.go", Kind: model.EdgeImplicit, Spec: "package file"},
		{From: "<go:reader>", To: "p/a.go", Kind: model.EdgeFixtureData, Spec: "../p/a.go"},
		{From: "<golib:emb>", To: "p/*.go", Kind: model.EdgePattern, Spec: "//go:embed"},
		{From: "<golib:q>", To: "<golib:p>", Kind: model.EdgeImport, Spec: "example.com/m/p"},
	}})
	if inc := g.Incoming("p/a.go"); len(inc) != 2 {
		t.Fatalf("Incoming(p/a.go) = %+v, want 2 edges", inc)
	}
	skip := map[EdgeKey]bool{
		{From: "<golib:p>", To: "p/a.go", Kind: model.EdgeImplicit}: true,
	}
	reach := g.WalkSkipping([]Seed{{Path: "p/a.go", Reason: "changed"}}, skip)
	if _, ok := reach["<golib:p>"]; ok {
		t.Fatalf("skipped edge should not reach <golib:p>: %+v", reach)
	}
	if _, ok := reach["<golib:q>"]; ok {
		t.Fatalf("skipped edge should not reach <golib:q>: %+v", reach)
	}
	if _, ok := reach["<go:reader>"]; !ok {
		t.Fatalf("fixture_data edge must still reach <go:reader>: %+v", reach)
	}
	if _, ok := reach["<golib:emb>"]; !ok {
		t.Fatalf("pattern edge must still reach <golib:emb>: %+v", reach)
	}
	// A second non-skipped file in the same package still reaches <golib:p> and <golib:q>.
	reachBoth := g.WalkSkipping([]Seed{
		{Path: "p/a.go", Reason: "changed"},
		{Path: "p/b.go", Reason: "changed"},
	}, skip)
	if _, ok := reachBoth["<golib:q>"]; !ok {
		t.Fatalf("non-skipped p/b.go must still reach <golib:q>: %+v", reachBoth)
	}
}
