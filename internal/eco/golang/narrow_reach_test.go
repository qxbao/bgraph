package golang_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/graph"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// countingNarrower delegates to the Go ecosystem and counts NarrowChange calls.
type countingNarrower struct {
	*golang.Eco
	calls *int
}

func (c countingNarrower) NarrowChange(in eco.NarrowInput) eco.NarrowResult {
	*c.calls++
	return c.Eco.NarrowChange(in)
}

// plainEco hides NarrowChange: the selector never narrows (the pre-narrowing reference selection).
type plainEco struct{ eco.Ecosystem }

func runGoSel(base, head map[string]string, e eco.Ecosystem) model.Selection {
	var changed []selector.Changed
	for p, h := range head {
		if b, ok := base[p]; !ok {
			changed = append(changed, selector.Changed{Path: p, Status: 'A', NewMode: "100644"})
		} else if b != h {
			changed = append(changed, selector.Changed{Path: p, Status: 'M', OldMode: "100644", NewMode: "100644"})
		}
	}
	return selector.Select(context.Background(), selector.Input{
		Base: "base", Head: "head", Changed: changed,
		BaseTree: tree.NewMapTree(base), HeadTree: tree.NewMapTree(head),
		Ecos: []eco.Ecosystem{e}, Scanner: scancache.New(),
	})
}

func TestNarrowSkipsWorkWhenPackageAlreadyReached(t *testing.T) {
	base := baseSharedUtilRepo()
	leafEdit := strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 99\n", 1)
	allUnits := []string{"go:pkg/b", "go:pkg/c", "go:pkg/d", "go:pkg/util"}

	t.Run("sibling file already reaches the package: no NarrowChange call, selection identical to no narrowing", func(t *testing.T) {
		head := cloneMap(base)
		head["pkg/util/util.go"] = leafEdit
		head["pkg/util/extra.go"] = "package util\n\nfunc Extra() int {\n\treturn 3\n}\n"
		calls := 0
		sel := runGoSel(base, head, countingNarrower{golang.New(nil), &calls})
		if calls != 0 {
			t.Fatalf("NarrowChange called %d times although <golib:pkg/util> is reached by the added sibling file", calls)
		}
		ref := runGoSel(base, head, plainEco{golang.New(nil)})
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
		if !reflect.DeepEqual(sel.Tests, ref.Tests) || sel.Scope != ref.Scope {
			t.Fatalf("selection differs from the un-narrowed reference:\ngot: %+v\nref: %+v", sel.Tests, ref.Tests)
		}
	})

	t.Run("package not otherwise reached: narrowing still prunes downstream", func(t *testing.T) {
		head := cloneMap(base)
		head["pkg/util/util.go"] = leafEdit
		calls := 0
		sel := runGoSel(base, head, countingNarrower{golang.New(nil), &calls})
		if calls != 1 {
			t.Fatalf("NarrowChange called %d times, want 1", calls)
		}
		if got, want := unitIDs(sel), []string{"go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("every importer already reached: selection identical to no narrowing", func(t *testing.T) {
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 20\n", "return 21\n", 1)
		head["pkg/b/extra.go"] = "package b\n\nfunc ExtraB() int {\n\treturn 1\n}\n"
		head["pkg/c/extra.go"] = "package c\n\nfunc ExtraC() int {\n\treturn 1\n}\n"
		sel := runGoSel(base, head, golang.New(nil))
		ref := runGoSel(base, head, plainEco{golang.New(nil)})
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
		if !reflect.DeepEqual(sel.Tests, ref.Tests) || sel.Scope != ref.Scope {
			t.Fatalf("selection differs from the un-narrowed reference:\ngot: %+v\nref: %+v", sel.Tests, ref.Tests)
		}
	})
}

// readCounter counts reads of one path.
type readCounter struct {
	tree.Tree
	path string
	n    *int
}

func (r readCounter) Read(p string) ([]byte, error) {
	if p == r.path {
		*r.n++
	}
	return r.Tree.Read(p)
}

func TestNarrowChangeAlreadyReachedReturnsBeforeParsing(t *testing.T) {
	const target = "pkg/util/util.go"
	baseFiles := baseSharedUtilRepo()
	headFiles := cloneMap(baseFiles)
	headFiles[target] = strings.Replace(baseFiles[target], "return 20\n", "return 21\n", 1) // HelperB body: prunes pkg/c
	bt, ht := tree.NewMapTree(baseFiles), tree.NewMapTree(headFiles)
	e := golang.New(nil)
	sc := scancache.New()
	ba, err := e.Analyze(context.Background(), bt, sc)
	if err != nil {
		t.Fatal(err)
	}
	ha, err := e.Analyze(context.Background(), ht, sc)
	if err != nil {
		t.Fatal(err)
	}
	g := graph.Build(ba, ha)
	reads := 0
	input := func(reached func(string) bool) eco.NarrowInput {
		return eco.NarrowInput{
			Path: target, BaseTree: readCounter{bt, target, &reads}, HeadTree: readCounter{ht, target, &reads},
			Base: ba, Head: ha, Scanner: sc, Incoming: g.Incoming, Unresolved: g.Unresolved, AlreadyReached: reached,
		}
	}

	if nr := e.NarrowChange(input(nil)); !nr.Narrowed {
		t.Fatalf("HelperB body edit should narrow without reach information: %+v", nr)
	}
	for name, reached := range map[string]func(string) bool{
		"owner reached":         func(n string) bool { return n == golang.LibNode("pkg/util") },
		"all importers reached": func(n string) bool { return n == golang.LibNode("pkg/b") || n == golang.LibNode("pkg/c") },
	} {
		reads = 0
		if nr := e.NarrowChange(input(reached)); nr.Narrowed {
			t.Errorf("%s: NarrowChange narrowed although narrowing cannot shrink the selection: %+v", name, nr)
		}
		if reads != 0 {
			t.Errorf("%s: NarrowChange read %s %d times; it must return before parsing", name, target, reads)
		}
	}
}
