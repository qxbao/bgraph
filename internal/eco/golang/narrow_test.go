package golang_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

func selectGo(t *testing.T, baseFiles, headFiles map[string]string, rf *rules.File) model.Selection {
	t.Helper()
	var changed []selector.Changed
	for p, h := range headFiles {
		b, ok := baseFiles[p]
		if !ok {
			changed = append(changed, selector.Changed{Path: p, Status: 'A', NewMode: "100644"})
		} else if b != h {
			changed = append(changed, selector.Changed{Path: p, Status: 'M', OldMode: "100644", NewMode: "100644"})
		}
	}
	for p := range baseFiles {
		if _, ok := headFiles[p]; !ok {
			changed = append(changed, selector.Changed{Path: p, Status: 'D', OldMode: "100644"})
		}
	}
	var ecos []eco.Ecosystem
	if rf != nil {
		ecos = bgraph.Ecosystems(rf)
	} else {
		ecos = []eco.Ecosystem{golang.New(nil)}
	}
	return selector.Select(context.Background(), selector.Input{
		Base:     "base",
		Head:     "head",
		Changed:  changed,
		BaseTree: tree.NewMapTree(baseFiles),
		HeadTree: tree.NewMapTree(headFiles),
		Ecos:     ecos,
		Scanner:  scancache.New(),
		Rules:    rf,
	})
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func unitIDs(sel model.Selection) []string {
	var out []string
	for _, st := range sel.Tests {
		out = append(out, st.Unit)
	}
	slices.Sort(out)
	return out
}

// baseSharedUtilRepo builds a standard multi-package Go repo:
//   - pkg/util: HelperA, HelperB, helperLeaf (unexported) + util_test.go
//   - pkg/b: imports pkg/util, calls only HelperB + b_test.go
//   - pkg/c: imports pkg/util, calls HelperA + c_test.go
//   - pkg/d: imports pkg/c (transitive downstream of pkg/c) + d_test.go
func baseSharedUtilRepo() map[string]string {
	return map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.25\n",
		"pkg/util/util.go": `package util

func helperLeaf() int {
	return 1
}

func HelperA() int {
	return 10
}

func HelperB() int {
	return 20
}
`,
		"pkg/util/util_test.go": `package util

import "testing"

func TestUtil(t *testing.T) {}
`,
		"pkg/b/b.go": `package b

import "example.com/m/pkg/util"

func UseB() int {
	return util.HelperB()
}
`,
		"pkg/b/b_test.go": `package b

import "testing"

func TestB(t *testing.T) {}
`,
		"pkg/c/c.go": `package c

import "example.com/m/pkg/util"

func UseC() int {
	return util.HelperA()
}
`,
		"pkg/c/c_test.go": `package c

import "testing"

func TestC(t *testing.T) {}
`,
		"pkg/d/d.go": `package d

import "example.com/m/pkg/c"

func UseD() int {
	return c.UseC()
}
`,
		"pkg/d/d_test.go": `package d

import "testing"

func TestD(t *testing.T) {}
`,
	}
}

func TestNarrowFastReturnNonGoAndLeaf(t *testing.T) {
	e := golang.New(nil)
	// Non-Go and _test.go files return immediately even with nil trees and nil Incoming.
	for _, p := range []string{"web/app.ts", "README.md", "go.mod", "pkg/util/util_test.go", "main.py"} {
		if nr := e.NarrowChange(eco.NarrowInput{Path: p}); nr.Narrowed {
			t.Errorf("NarrowChange(%q) unexpectedly narrowed", p)
		}
	}
	// Leaf package with zero EdgeImport dependents short-circuits before reading files.
	tr := tree.NewMapTree(map[string]string{
		"go.mod":    "module example.com/m\n\ngo 1.25\n",
		"leaf/l.go": "package leaf\nfunc L() {}\n",
	})
	nr := e.NarrowChange(eco.NarrowInput{
		Path:     "leaf/l.go",
		BaseTree: tr,
		HeadTree: tr,
		Incoming: func(to string) []model.Edge {
			if to == "leaf/l.go" {
				return []model.Edge{{From: "<golib:leaf>", To: "leaf/l.go", Kind: model.EdgeImplicit}}
			}
			if to == "<golib:leaf>" {
				return []model.Edge{{From: "<go:leaf>", To: "<golib:leaf>", Kind: model.EdgeImplicit}}
			}
			return nil
		},
	})
	if nr.Narrowed {
		t.Fatalf("leaf package with no importers should not report Narrowed=true: %+v", nr)
	}
}

func TestNarrowPositiveCases(t *testing.T) {
	t.Run("Case A unexported leaf skips all downstream while running own tests", func(t *testing.T) {
		base := baseSharedUtilRepo()
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 99\n", 1)
		sel := selectGo(t, base, head, nil)
		if sel.Scope != model.TierGraph {
			t.Fatalf("scope = %s, want graph", sel.Scope)
		}
		if got, want := unitIDs(sel), []string{"go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
		if sel.Tests[0].Widened {
			t.Fatalf("go:pkg/util should be precise (Widened=false)")
		}
	})

	t.Run("Case A multi-file unexported chain skips all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/internal.go"] = "package util\n\nfunc helperMid() int {\n\treturn helperLeaf()\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 42\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B exported HelperA skips pkg/b and selects pkg/util, pkg/c, transitive pkg/d", func(t *testing.T) {
		base := baseSharedUtilRepo()
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "x := 11\n\treturn x\n", 1)
		sel := selectGo(t, base, head, nil)
		if sel.Scope != model.TierGraph {
			t.Fatalf("scope = %s, want graph", sel.Scope)
		}
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
		for _, st := range sel.Tests {
			if st.Widened {
				t.Errorf("%s: expected precise (Widened=false)", st.Unit)
			}
		}
	})

	t.Run("Case B unexported helper reached by ExportedA across sibling files", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/helper.go"] = "package util\n\nfunc leafImpl() int {\n\treturn 1\n}\n"
		base["pkg/util/util.go"] = `package util

func HelperA() int {
	return leafImpl()
}

func HelperB() int {
	return 20
}
`
		head := cloneMap(base)
		head["pkg/util/helper.go"] = "package util\n\nfunc leafImpl() int {\n\treturn 2\n}\n"
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B exported HelperB called by HelperA selects both callers", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] = `package util

func HelperA() int {
	return HelperB()
}

func HelperB() int {
	return 20
}

func HelperC() int {
	return 30
}
`
		base["pkg/e/e.go"] = "package e\nimport \"example.com/m/pkg/util\"\nfunc UseE() int { return util.HelperC() }\n"
		base["pkg/e/e_test.go"] = "package e\nimport \"testing\"\nfunc TestE(t *testing.T) {}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 20\n", "return 21\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/b", "go:pkg/c", "go:pkg/d", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B aliased import still catches HelperA and skips HelperB", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/c/c.go"] = "package c\n\nimport u \"example.com/m/pkg/util\"\n\nfunc UseC() int { return u.HelperA() }\n"
		base["pkg/b/b.go"] = "package b\n\nimport u \"example.com/m/pkg/util\"\n\nfunc UseB() int { return u.HelperB() }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "return 12\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B external xtest calling HelperA selects only pkg/c not pkg/d", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/c/c.go"] = "package c\n\nimport \"example.com/m/pkg/util\"\n\nfunc UseC() int { return util.HelperB() }\n"
		base["pkg/c/c_test.go"] = "package c_test\n\nimport (\n\t\"testing\"\n\t\"example.com/m/pkg/util\"\n)\n\nfunc TestC(t *testing.T) { _ = util.HelperA() }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "return 12\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B generic top-level function body edit narrows cleanly", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] = `package util

func HelperA[T any](v T) T {
	return v
}

func HelperB() int {
	return 20
}
`
		base["pkg/c/c.go"] = "package c\n\nimport \"example.com/m/pkg/util\"\n\nfunc UseC() int { return util.HelperA(1) }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "\treturn v\n", "\t_ = v\n\treturn v\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B closure returning unexported helper reaches exported caller", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] = `package util

func helperLeaf() int {
	return 1
}

func HelperA() func() int {
	return func() int { return helperLeaf() }
}

func HelperB() int {
	return 20
}
`
		base["pkg/c/c.go"] = "package c\n\nimport \"example.com/m/pkg/util\"\n\nfunc UseC() int { return util.HelperA()() }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B package without own tests still narrows when downstream caller compiles it", func(t *testing.T) {
		base := baseSharedUtilRepo()
		delete(base, "pkg/util/util_test.go")
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "return 12\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B respects [index] exclude on non-excluded downstream files", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/b/ignored.go"] = "package b\n\nimport \"reflect\"\nvar _ = reflect.TypeOf\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "return 12\n", 1)
		rf, err := rules.Parse("bgraph.toml", []byte("[index]\nexclude = [\"pkg/b/ignored.go\"]\nreason = \"generated artifact not part of build\"\n"))
		if err != nil {
			t.Fatal(err)
		}
		sel := selectGo(t, base, head, rf)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B pure deletion inside function body narrows cleanly", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] = `package util

func HelperA() int {
	x := 10
	_ = x
	return 10
}

func HelperB() int {
	return 20
}
`
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "\t_ = x\n", "", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("Case B single-line function body edit narrows cleanly", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] = "package util\n\nfunc HelperA() int { return 10 }\nfunc HelperB() int { return 20 }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = "package util\n\nfunc HelperA() int { return 11 }\nfunc HelperB() int { return 20 }\n"
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})
}

func TestNarrowFailClosedRefusals(t *testing.T) {
	allUnits := []string{"go:pkg/b", "go:pkg/c", "go:pkg/d", "go:pkg/util"}

	t.Run("interface method body edit selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] += "\ntype Greeter struct{}\nfunc (Greeter) String() string {\n\treturn \"v1\"\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], `"v1"`, `"v2"`, 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("unexported helper called by method selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] += "\ntype hiddenReader struct{}\nfunc (*hiddenReader) Read(p []byte) (int, error) {\n\treturn helperLeaf(), nil\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("init body edit selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] += "\nvar ready int\nfunc init() {\n\tready = 1\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "ready = 1", "ready = 2", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("init calling unexported helper selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/init.go"] = "package util\n\nvar booted int\nfunc init() {\n\tbooted = helperLeaf()\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("package-level var calling unexported helper selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] += "\nvar globalVal = helperLeaf()\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("exported signature change selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "func HelperA() int {", "func HelperA() int64 {", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("type declaration change selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] += "\ntype Mode int\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "type Mode int", "type Mode int64", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("const declaration change selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] += "\nconst MaxRetries = 3\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "MaxRetries = 3", "MaxRetries = 5", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("build constraint change selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] = "//go:build linux\n\n" + base["pkg/util/util.go"]
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "//go:build linux", "//go:build darwin", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("go:embed change selects all downstream", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/a.txt"] = "a"
		base["pkg/util/b.txt"] = "b"
		base["pkg/util/util.go"] = "package util\n\nimport _ \"embed\"\n\n//go:embed a.txt\nvar raw string\n\nfunc HelperA() int {\n\treturn 10\n}\n\nfunc HelperB() int {\n\treturn 20\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "//go:embed a.txt", "//go:embed b.txt", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("dot-import in downstream pkg/b keeps pkg/b", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/b/b.go"] = "package b\n\nimport . \"example.com/m/pkg/util\"\n\nfunc UseB() int {\n\treturn HelperB()\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "return 11\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("reflect in downstream pkg/b keeps pkg/b", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/b/b.go"] = "package b\n\nimport (\n\t\"reflect\"\n\t\"example.com/m/pkg/util\"\n)\n\nfunc UseB() int {\n\t_ = reflect.TypeOf(0)\n\treturn util.HelperB()\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "return 11\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("unsafe in downstream pkg/b keeps pkg/b even for unexported leaf", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/b/b.go"] = "package b\n\nimport (\n\t\"unsafe\"\n\t\"example.com/m/pkg/util\"\n)\n\nfunc UseB() int {\n\t_ = unsafe.Sizeof(0)\n\treturn util.HelperB()\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/b", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("plugin in downstream pkg/b keeps pkg/b", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/b/b.go"] = "package b\n\nimport (\n\t\"plugin\"\n\t\"example.com/m/pkg/util\"\n)\n\nfunc UseB() int {\n\t_, _ = plugin.Open(\"x.so\")\n\treturn util.HelperB()\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "return 11\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("go:linkname in downstream pkg/b keeps pkg/b even for unexported leaf", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/b/b.go"] = "package b\n\nimport _ \"example.com/m/pkg/util\"\n\n//go:linkname sneaky example.com/m/pkg/util.helperLeaf\nfunc sneaky() int\n\nfunc UseB() int {\n\treturn sneaky()\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/b", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("reflect in P itself refuses narrowing", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/reflect.go"] = "package util\n\nimport \"reflect\"\n\nfunc inspect(x any) reflect.Type { return reflect.TypeOf(x) }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("unsafe in P itself refuses narrowing", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/unsafe.go"] = "package util\n\nimport \"unsafe\"\n\nfunc sz() uintptr { return unsafe.Sizeof(0) }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("go:linkname in P itself refuses narrowing", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/util.go"] = "package util\n\n//go:linkname helperLeaf\nfunc helperLeaf() int {\n\treturn 1\n}\n\nfunc HelperA() int { return 10 }\nfunc HelperB() int { return 20 }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("cgo import C in P refuses narrowing", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/cgo.go"] = "package util\n\n/*\nint cval() { return 1; }\n*/\nimport \"C\"\n\nfunc cHelper() int { return int(C.cval()) }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("assembly file in P refuses narrowing", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/fast_amd64.s"] = "TEXT ·fast(SB),$0\n\tRET\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("EdgeFixtureData targeting modified .go file still selects reader", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/reader/reader_test.go"] = "package reader\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestReadUtilSource(t *testing.T) {\n\t_, _ = os.ReadFile(\"../util/util.go\")\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/reader", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("EdgePattern go:embed targeting modified .go file still selects embedder", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/embed_test.go"] = "package pkg\n\nimport (\n\t_ \"embed\"\n\t\"testing\"\n)\n\n//go:embed util/*.go\nvar utilSrc string\n\nfunc TestEmbed(t *testing.T) { _ = utilSrc }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("uncovered hunk outside function body refuses narrowing", func(t *testing.T) {
		base := baseSharedUtilRepo()
		head := cloneMap(base)
		head["pkg/util/util.go"] = "// top comment\n" + strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("parse error in downstream pkg/b keeps pkg/b", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/b/b.go"] = "package b\n\nimport \"example.com/m/pkg/util\"\n\nfunc UseB( {\n\treturn util.HelperB()\n}\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "return 11\n", 1)
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("units = %v, want %v", got, allUnits)
		}
	})

	t.Run("compile-safety guard keeps downstream when P has no own tests and Case A would drop all units", func(t *testing.T) {
		base := baseSharedUtilRepo()
		delete(base, "pkg/util/util_test.go")
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 1\n", "return 2\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/b", "go:pkg/c", "go:pkg/d"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("hidden testdata subpackage import stays kept on parent edit", func(t *testing.T) {
		base := baseSharedUtilRepo()
		base["pkg/util/testdata/sub/sub.go"] = "package sub\n\nimport \"example.com/m/pkg/util\"\n\nfunc Run() int { return util.HelperA() }\n"
		base["pkg/hiddenuser/h_test.go"] = "package hiddenuser\n\nimport (\n\t\"testing\"\n\t\"example.com/m/pkg/util/testdata/sub\"\n)\n\nfunc TestH(t *testing.T) { _ = sub.Run() }\n"
		head := cloneMap(base)
		head["pkg/util/util.go"] = strings.Replace(base["pkg/util/util.go"], "return 10\n", "return 11\n", 1)
		sel := selectGo(t, base, head, nil)
		if got, want := unitIDs(sel), []string{"go:pkg/c", "go:pkg/d", "go:pkg/hiddenuser", "go:pkg/util"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("units = %v, want %v", got, want)
		}
	})

	t.Run("giant diff exceeding Myers bound fails closed", func(t *testing.T) {
		base := baseSharedUtilRepo()
		var b1, b2 strings.Builder
		b1.WriteString("package util\n\nfunc helperLeaf() int {\n")
		b2.WriteString("package util\n\nfunc helperLeaf() int {\n")
		for i := range 600 {
			fmt.Fprintf(&b1, "\tx%d := %d\n\t_ = x%d\n", i, i, i)
			fmt.Fprintf(&b2, "\ty%d := %d\n\t_ = y%d\n", i, i+1, i)
		}
		b1.WriteString("\treturn 1\n}\n\nfunc HelperA() int { return 10 }\nfunc HelperB() int { return 20 }\n")
		b2.WriteString("\treturn 2\n}\n\nfunc HelperA() int { return 10 }\nfunc HelperB() int { return 20 }\n")
		base["pkg/util/util.go"] = b1.String()
		head := cloneMap(base)
		head["pkg/util/util.go"] = b2.String()
		sel := selectGo(t, base, head, nil)
		if got := unitIDs(sel); !reflect.DeepEqual(got, allUnits) {
			t.Fatalf("giant diff should fail closed: units = %v, want %v", got, allUnits)
		}
	})
}
