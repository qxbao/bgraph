package selector_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/eco/node"
	"github.com/qxbao/bgraph/internal/eco/python"
	"github.com/qxbao/bgraph/internal/eco/rust"
	"github.com/qxbao/bgraph/internal/explain"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

func runNoopSelect(t *testing.T, base, head map[string]string, changed string, ecos []eco.Ecosystem, rf *rules.File, skipNoop bool) selector.Result {
	t.Helper()
	return selector.Run(context.Background(), selector.Input{
		Base:     "b",
		Head:     "h",
		BaseTree: tree.NewMapTree(base),
		HeadTree: tree.NewMapTree(head),
		Changed:  []selector.Changed{{Path: changed, Status: 'M', OldMode: "100644", NewMode: "100644"}},
		Ecos:     ecos,
		Scanner:  scancache.New(),
		Rules:    rf,
		SkipNoop: skipNoop,
	})
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func TestSemanticNoopOptInAndExplain(t *testing.T) {
	base := map[string]string{
		"go.mod":        "module example.com/m\n\ngo 1.22\n",
		"pkg/a.go":      "package pkg\n\n// old comment\nfunc Add(a, b int) int { return a + b }\n",
		"pkg/a_test.go": "package pkg\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { _ = Add(1, 2) }\n",
	}
	head := cloneMap(base)
	head["pkg/a.go"] = "package pkg\n\n// updated comment\nfunc Add(a, b int) int { return a + b }\n"

	// 1. Default OFF: comment-only edit STILL selects the test (no NoopFiles).
	resOff := runNoopSelect(t, base, head, "pkg/a.go", []eco.Ecosystem{golang.New(nil)}, nil, false)
	if len(resOff.Selection.Tests) != 1 || resOff.Selection.Tests[0].Unit != "go:pkg" {
		t.Fatalf("default off should select go:pkg, got %+v", resOff.Selection.Tests)
	}
	if len(resOff.Selection.NoopFiles) != 0 {
		t.Fatalf("default off must not report NoopFiles: %v", resOff.Selection.NoopFiles)
	}

	// 2. Opt-in via Input.SkipNoop (--skip-noop): same-line comment edit is skipped.
	resCLI := runNoopSelect(t, base, head, "pkg/a.go", []eco.Ecosystem{golang.New(nil)}, nil, true)
	if len(resCLI.Selection.Tests) != 0 || resCLI.Selection.Scope != model.TierNone {
		t.Fatalf("SkipNoop should skip comment edit, got scope=%s tests=%+v", resCLI.Selection.Scope, resCLI.Selection.Tests)
	}
	if !slices.Equal(resCLI.Selection.NoopFiles, []string{"pkg/a.go"}) {
		t.Fatalf("NoopFiles = %v, want [pkg/a.go]", resCLI.Selection.NoopFiles)
	}
	if len(resCLI.Changes) != 1 || !resCLI.Changes[0].Noop {
		t.Fatalf("ChangeInfo.Noop should be true: %+v", resCLI.Changes)
	}
	lines := explain.Lines(resCLI.Selection, "pkg/a.go")
	if len(lines) == 0 || !strings.Contains(lines[0], "semantic no-op") {
		t.Fatalf("explain.Lines = %v, want semantic no-op message", lines)
	}

	// 3. Opt-in via bgraph.toml [precision] semantic_noop = true.
	rf, err := rules.Parse("bgraph.toml", []byte("[precision]\nsemantic_noop = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	resCfg := runNoopSelect(t, base, head, "pkg/a.go", []eco.Ecosystem{golang.New(nil)}, rf, false)
	if len(resCfg.Selection.Tests) != 0 || !slices.Equal(resCfg.Selection.NoopFiles, []string{"pkg/a.go"}) {
		t.Fatalf("[precision] semantic_noop = true failed: tests=%+v noop=%v", resCfg.Selection.Tests, resCfg.Selection.NoopFiles)
	}

	// 4. Line-shifting comment edit: kept when ignore_line_shifts = false, skipped when true.
	headShift := cloneMap(base)
	headShift["pkg/a.go"] = "package pkg\n\n// line 1\n// line 2\nfunc Add(a, b int) int { return a + b }\n"
	resKeepShift := runNoopSelect(t, base, headShift, "pkg/a.go", []eco.Ecosystem{golang.New(nil)}, rf, false)
	if len(resKeepShift.Selection.Tests) != 1 {
		t.Fatalf("line-shifting comment must NOT be skipped without ignore_line_shifts, got %+v", resKeepShift.Selection.Tests)
	}
	rfShift, err := rules.Parse("bgraph.toml", []byte("[precision]\nsemantic_noop = true\nignore_line_shifts = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	resSkipShift := runNoopSelect(t, base, headShift, "pkg/a.go", []eco.Ecosystem{golang.New(nil)}, rfShift, false)
	if len(resSkipShift.Selection.Tests) != 0 || !slices.Equal(resSkipShift.Selection.NoopFiles, []string{"pkg/a.go"}) {
		t.Fatalf("ignore_line_shifts = true should skip line-shifting comment, got tests=%+v noop=%v", resSkipShift.Selection.Tests, resSkipShift.Selection.NoopFiles)
	}

	// 5. UTF-8 BOM added: fails closed.
	headBOM := cloneMap(base)
	headBOM["pkg/a.go"] = "\xEF\xBB\xBF" + base["pkg/a.go"]
	resBOM := runNoopSelect(t, base, headBOM, "pkg/a.go", []eco.Ecosystem{golang.New(nil)}, rf, false)
	if len(resBOM.Selection.Tests) != 1 {
		t.Fatalf("BOM change must fail closed, got %+v", resBOM.Selection.Tests)
	}
}

func TestSemanticNoopGoFailClosedGuards(t *testing.T) {
	t.Run("ReadsOwnSources_go_parser", func(t *testing.T) {
		base := map[string]string{
			"go.mod": "module example.com/m\n\ngo 1.22\n",
			"lint/a.go": `package lint

// good comment
func F() int { return 1 }
`,
			"lint/a_test.go": `package lint

import (
	"go/parser"
	"go/token"
	"testing"
)

func TestNoForbiddenComments(t *testing.T) {
	_, _ = parser.ParseFile(token.NewFileSet(), "a.go", nil, parser.ParseComments)
}
`,
		}
		head := cloneMap(base)
		head["lint/a.go"] = "package lint\n\n// FORBIDDEN comment\nfunc F() int { return 1 }\n"
		res := runNoopSelect(t, base, head, "lint/a.go", []eco.Ecosystem{golang.New(nil)}, nil, true)
		if len(res.Selection.Tests) != 1 || res.Selection.Tests[0].Unit != "go:lint" {
			t.Fatalf("Go package using go/parser must fail closed, got tests=%+v noop=%v", res.Selection.Tests, res.Selection.NoopFiles)
		}
	})

	t.Run("GoEmbed_EdgePattern", func(t *testing.T) {
		base := map[string]string{
			"go.mod": "module example.com/m\n\ngo 1.22\n",
			"pkg/a.go": `package pkg

// comment v1
func A() int { return 1 }
`,
			"pkg/embed_test.go": `package pkg

import (
	_ "embed"
	"testing"
)

//go:embed a.go
var rawSource string

func TestEmbed(t *testing.T) { _ = rawSource }
`,
		}
		head := cloneMap(base)
		head["pkg/a.go"] = "package pkg\n\n// comment v2\nfunc A() int { return 1 }\n"
		res := runNoopSelect(t, base, head, "pkg/a.go", []eco.Ecosystem{golang.New(nil)}, nil, true)
		if len(res.Selection.Tests) != 1 || res.Selection.Tests[0].Unit != "go:pkg" {
			t.Fatalf("embedded Go source must fail closed, got tests=%+v noop=%v", res.Selection.Tests, res.Selection.NoopFiles)
		}
	})
}

func TestSemanticNoopRustFailClosedGuards(t *testing.T) {
	base := map[string]string{
		"Cargo.toml": "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"build.rs":   "// old build comment\nfn main() { println!(\"cargo:rerun-if-changed=build.rs\"); }\n",
		"src/lib.rs": "// normal comment\n/// doc example\npub fn add(a: i32, b: i32) -> i32 { a + b }\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn t() { assert_eq!(super::add(1, 2), 3); }\n}\n",
	}

	// 1. Regular comment edit in src/lib.rs -> skipped when SkipNoop is on.
	headOk := cloneMap(base)
	headOk["src/lib.rs"] = "// revised comment\n/// doc example\npub fn add(a: i32, b: i32) -> i32 { a + b }\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn t() { assert_eq!(super::add(1, 2), 3); }\n}\n"
	resOk := runNoopSelect(t, base, headOk, "src/lib.rs", []eco.Ecosystem{rust.New(nil)}, nil, true)
	if len(resOk.Selection.Tests) != 0 || !slices.Equal(resOk.Selection.NoopFiles, []string{"src/lib.rs"}) {
		t.Fatalf("regular Rust comment should be skipped, got tests=%+v noop=%v", resOk.Selection.Tests, resOk.Selection.NoopFiles)
	}

	// 2. Doc comment (`///`) edit -> fails closed (doctest could fail).
	headDoc := cloneMap(base)
	headDoc["src/lib.rs"] = "// normal comment\n/// changed doc example\npub fn add(a: i32, b: i32) -> i32 { a + b }\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn t() { assert_eq!(super::add(1, 2), 3); }\n}\n"
	resDoc := runNoopSelect(t, base, headDoc, "src/lib.rs", []eco.Ecosystem{rust.New(nil)}, nil, true)
	if len(resDoc.Selection.Tests) == 0 {
		t.Fatalf("Rust doc comment edit must fail closed, got tests=%+v noop=%v", resDoc.Selection.Tests, resDoc.Selection.NoopFiles)
	}

	// 3. build.rs comment edit -> fails closed.
	headBuild := cloneMap(base)
	headBuild["build.rs"] = "// new build comment\nfn main() { println!(\"cargo:rerun-if-changed=build.rs\"); }\n"
	resBuild := runNoopSelect(t, base, headBuild, "build.rs", []eco.Ecosystem{rust.New(nil)}, nil, true)
	if len(resBuild.Selection.Tests) == 0 {
		t.Fatalf("build.rs edit must fail closed, got tests=%+v noop=%v", resBuild.Selection.Tests, resBuild.Selection.NoopFiles)
	}

	// 4. Custom [package] build = "custom_build.rs" -> fails closed via Graph.IsBuildScript.
	baseCustom := cloneMap(base)
	delete(baseCustom, "build.rs")
	baseCustom["Cargo.toml"] = "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\nbuild = \"custom_build.rs\"\n"
	baseCustom["custom_build.rs"] = "// old\nfn main() {}\n"
	headCustom := cloneMap(baseCustom)
	headCustom["custom_build.rs"] = "// new\nfn main() {}\n"
	resCustom := runNoopSelect(t, baseCustom, headCustom, "custom_build.rs", []eco.Ecosystem{rust.New(nil)}, nil, true)
	if len(resCustom.Selection.Tests) == 0 {
		t.Fatalf("custom Rust build script edit must fail closed, got tests=%+v noop=%v", resCustom.Selection.Tests, resCustom.Selection.NoopFiles)
	}
}

func TestSemanticNoopPythonAndJSGuards(t *testing.T) {
	t.Run("Python_inspect_getcomments_fails_closed", func(t *testing.T) {
		base := map[string]string{
			"pyproject.toml":     "[project]\nname = \"x\"\nversion = \"1\"\n",
			"pkg/__init__.py":    "",
			"pkg/mod.py":         "# comment v1\ndef fn():\n    return 1\n",
			"tests/test_mod.py":  "import inspect\nfrom pkg import mod\ndef test_c():\n    assert 'v1' in inspect.getcomments(mod.fn)\n",
			"tests/test_pure.py": "from pkg import mod\ndef test_p():\n    assert mod.fn() == 1\n",
		}
		head := cloneMap(base)
		head["pkg/mod.py"] = "# comment v2\ndef fn():\n    return 1\n"
		res := runNoopSelect(t, base, head, "pkg/mod.py", []eco.Ecosystem{python.New(nil)}, nil, true)
		if len(res.Selection.Tests) != 2 {
			t.Fatalf("Python inspect.getcomments dependent must fail closed, got tests=%+v noop=%v", res.Selection.Tests, res.Selection.NoopFiles)
		}

		// Without inspect.getcomments, ordinary comment edit is skipped.
		delete(base, "tests/test_mod.py")
		delete(head, "tests/test_mod.py")
		resOk := runNoopSelect(t, base, head, "pkg/mod.py", []eco.Ecosystem{python.New(nil)}, nil, true)
		if len(resOk.Selection.Tests) != 0 || !slices.Equal(resOk.Selection.NoopFiles, []string{"pkg/mod.py"}) {
			t.Fatalf("ordinary Python comment should be skipped, got tests=%+v noop=%v", resOk.Selection.Tests, resOk.Selection.NoopFiles)
		}
	})

	t.Run("Python_line_scoped_dynamic_blocks_line_shift", func(t *testing.T) {
		base := map[string]string{
			"pyproject.toml":    "[project]\nname = \"x\"\nversion = \"1\"\n",
			"pkg/__init__.py":   "",
			"pkg/loader.py":     "# hdr\nimport importlib\ndef load(n):\n    return importlib.import_module(n)\n",
			"tests/test_dyn.py": "from pkg.loader import load\ndef test_x():\n    assert load is not None\n",
		}
		rf, err := rules.Parse("bgraph.toml", []byte(`
[precision]
semantic_noop = true
ignore_line_shifts = true

[[dynamic]]
file = "pkg/loader.py"
lines = [4]
none = true
reason = "external only"
`))
		if err != nil {
			t.Fatal(err)
		}
		// Shifting line numbers in a line-scoped [[dynamic]] file must fail closed even with ignore_line_shifts = true.
		headShift := cloneMap(base)
		headShift["pkg/loader.py"] = "# hdr\n# extra line\nimport importlib\ndef load(n):\n    return importlib.import_module(n)\n"
		resShift := runNoopSelect(t, base, headShift, "pkg/loader.py", []eco.Ecosystem{python.New(rf)}, rf, false)
		if len(resShift.Selection.Tests) == 0 {
			t.Fatalf("line-shifting comment in line-scoped [[dynamic]] file must fail closed, got %+v", resShift.Selection)
		}
		// Same-line comment change still skips safely.
		headSame := cloneMap(base)
		headSame["pkg/loader.py"] = "# hdr updated\nimport importlib\ndef load(n):\n    return importlib.import_module(n)\n"
		resSame := runNoopSelect(t, base, headSame, "pkg/loader.py", []eco.Ecosystem{python.New(rf)}, rf, false)
		if len(resSame.Selection.Tests) != 0 || !slices.Equal(resSame.Selection.NoopFiles, []string{"pkg/loader.py"}) {
			t.Fatalf("same-line comment in line-scoped [[dynamic]] file should skip, got tests=%+v noop=%v", resSame.Selection.Tests, resSame.Selection.NoopFiles)
		}
	})

	t.Run("JS_func_body_comment_fails_closed_top_level_skips", func(t *testing.T) {
		base := map[string]string{
			"package.json":   `{"name":"app","devDependencies":{"vitest":"^2.0.0"}}`,
			"src/fn.ts":      "// top v1\nexport function fn() {\n  /* body v1 */\n  return 1\n}\n",
			"src/fn.test.ts": "import { fn } from './fn'\ntest('fn', () => { expect(fn.toString()).toContain('body v1') })\n",
		}
		// Body comment edit must fail closed (Function.prototype.toString()).
		headBody := cloneMap(base)
		headBody["src/fn.ts"] = "// top v1\nexport function fn() {\n  /* body v2 */\n  return 1\n}\n"
		resBody := runNoopSelect(t, base, headBody, "src/fn.ts", []eco.Ecosystem{node.New(nil)}, nil, true)
		if len(resBody.Selection.Tests) != 1 || resBody.Selection.Tests[0].Unit != "src/fn.test.ts" {
			t.Fatalf("JS function-body comment must fail closed, got tests=%+v noop=%v", resBody.Selection.Tests, resBody.Selection.NoopFiles)
		}
		// Top-level comment edit skips cleanly.
		headTop := cloneMap(base)
		headTop["src/fn.ts"] = "// top v2\nexport function fn() {\n  /* body v1 */\n  return 1\n}\n"
		resTop := runNoopSelect(t, base, headTop, "src/fn.ts", []eco.Ecosystem{node.New(nil)}, nil, true)
		if len(resTop.Selection.Tests) != 0 || !slices.Equal(resTop.Selection.NoopFiles, []string{"src/fn.ts"}) {
			t.Fatalf("JS top-level comment should skip, got tests=%+v noop=%v", resTop.Selection.Tests, resTop.Selection.NoopFiles)
		}
	})
}
