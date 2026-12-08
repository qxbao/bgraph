package noop

import (
	"testing"

	"github.com/qxbao/bgraph/internal/tree"
)

func TestSupportedFastPath(t *testing.T) {
	for _, p := range []string{"a.go", "a.rs", "a.py", "a.ts", "a.tsx", "a.js", "a.jsx", "a.java", "a.kt", "a.cs", "a.dart", "a.php", "a.rb", "a.cpp", "a.swift", "a.zig"} {
		if !Supported(p) {
			t.Errorf("Supported(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"README.md", "config.json", "Makefile", "data.bin", "schema.sql", "a.yaml", "noext"} {
		if Supported(p) {
			t.Errorf("Supported(%q) = true, want false", p)
		}
	}
}

func TestIsNoopGo(t *testing.T) {
	cases := []struct {
		name string
		path string
		base string
		head string
		opt  Options
		want bool
	}{
		{
			name: "ordinary comment edit same line",
			path: "pkg/a.go",
			base: "package pkg\n// old comment\nfunc F() int { return 1 }\n",
			head: "package pkg\n// new comment\nfunc F() int { return 1 }\n",
			want: true,
		},
		{
			name: "whitespace formatting same line",
			path: "pkg/a.go",
			base: "package pkg\nfunc F() int { return 1+2 }\n",
			head: "package pkg\nfunc F() int {   return 1 + 2   }\n",
			want: true,
		},
		{
			name: "line shift rejected by default",
			path: "pkg/a.go",
			base: "package pkg\nfunc F() int { return 1 }\n",
			head: "package pkg\n// added line\nfunc F() int { return 1 }\n",
			want: false,
		},
		{
			name: "line shift allowed with IgnoreLineShifts",
			path: "pkg/a.go",
			base: "package pkg\nfunc F() int { return 1 }\n",
			head: "package pkg\n// added line\nfunc F() int { return 1 }\n",
			opt:  Options{IgnoreLineShifts: true},
			want: true,
		},
		{
			name: "go:embed directive preserved",
			path: "pkg/a.go",
			base: "package pkg\nimport _ \"embed\"\n//go:embed a.txt\nvar s string\n",
			head: "package pkg\nimport _ \"embed\"\n//go:embed b.txt\nvar s string\n",
			want: false,
		},
		{
			name: "go:build directive preserved",
			path: "pkg/a.go",
			base: "//go:build linux\npackage pkg\n",
			head: "//go:build darwin\npackage pkg\n",
			want: false,
		},
		{
			name: "legacy +build directive preserved",
			path: "pkg/a.go",
			base: "// +build linux\npackage pkg\n",
			head: "// +build darwin\npackage pkg\n",
			want: false,
		},
		{
			name: "line directive preserved",
			path: "pkg/a.go",
			base: "package pkg\n//line foo.go:10\nvar X = 1\n",
			head: "package pkg\n//line bar.go:10\nvar X = 1\n",
			want: false,
		},
		{
			name: "cgo preamble comment preserved for double-quoted import C",
			path: "pkg/cgo.go",
			base: "package pkg\n// int cval() { return 1; }\nimport \"C\"\nfunc F() int { return int(C.cval()) }\n",
			head: "package pkg\n// int cval() { return 2; }\nimport \"C\"\nfunc F() int { return int(C.cval()) }\n",
			want: false,
		},
		{
			name: "cgo preamble comment preserved for raw backtick import C",
			path: "pkg/cgo.go",
			base: "package pkg\n// int cval() { return 1; }\nimport `C`\nfunc F() int { return int(C.cval()) }\n",
			head: "package pkg\n// int cval() { return 2; }\nimport `C`\nfunc F() int { return int(C.cval()) }\n",
			want: false,
		},
		{
			name: "Output comment in _test.go preserved",
			path: "pkg/a_test.go",
			base: "package pkg\nimport \"fmt\"\nfunc ExampleF() {\n\tfmt.Println(1)\n\t// Output:\n\t// 1\n}\n",
			head: "package pkg\nimport \"fmt\"\nfunc ExampleF() {\n\tfmt.Println(1)\n\t// Output:\n\t// 2\n}\n",
			want: false,
		},
		{
			name: "Unordered output comment in _test.go preserved",
			path: "pkg/a_test.go",
			base: "package pkg\nimport \"fmt\"\nfunc ExampleF() {\n\tfmt.Println(1)\n\t// Unordered output:\n\t// 1\n}\n",
			head: "package pkg\nimport \"fmt\"\nfunc ExampleF() {\n\tfmt.Println(1)\n\t// Unordered output:\n\t// 2\n}\n",
			want: false,
		},
		{
			name: "ordinary comment in _test.go outside Output is noop",
			path: "pkg/a_test.go",
			base: "package pkg\n// old test comment\nimport \"testing\"\nfunc TestF(t *testing.T) {}\n",
			head: "package pkg\n// new test comment\nimport \"testing\"\nfunc TestF(t *testing.T) {}\n",
			want: true,
		},
		{
			name: "code change rejected",
			path: "pkg/a.go",
			base: "package pkg\nfunc F() int { return 1 }\n",
			head: "package pkg\nfunc F() int { return 2 }\n",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := IsNoop(tc.path, []byte(tc.base), []byte(tc.head), tc.opt)
			if got != tc.want {
				t.Fatalf("IsNoop(%s) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestGoPackageReadsOwnSources(t *testing.T) {
	tr := tree.NewMapTree(map[string]string{
		"lint/lint.go":        "package lint\n// Value returns 1.\nfunc Value() int { return 1 }\n",
		"lint/lint_test.go":   "package lint\nimport \"go/parser\"\nimport \"testing\"\nfunc TestDoc(t *testing.T) { _ = parser.ParseFile }\n",
		"clean/clean.go":      "package clean\nfunc Value() int { return 1 }\n",
		"clean/clean_test.go": "package clean\nimport \"testing\"\nfunc TestV(t *testing.T) { _ = Value() }\n",
	})
	if !GoPackageReadsOwnSources(tr, "lint") {
		t.Fatal("expected GoPackageReadsOwnSources(lint) == true")
	}
	if GoPackageReadsOwnSources(tr, "clean") {
		t.Fatal("expected GoPackageReadsOwnSources(clean) == false")
	}
}

func TestIsNoopRust(t *testing.T) {
	cases := []struct {
		name, base, head string
		want             bool
	}{
		{"regular line comment", "// old\npub fn f() -> i32 { 1 }\n", "// new\npub fn f() -> i32 { 1 }\n", true},
		{"nested block comment", "/* a /* b */ */ pub fn f() {}\n", "/* x /* y */ */ pub fn f() {}\n", true},
		{"outer doc comment /// preserved (doctest)", "/// ```\n/// assert_eq!(1, 1);\n/// ```\npub fn f() {}\n", "/// ```\n/// assert_eq!(1, 2);\n/// ```\npub fn f() {}\n", false},
		{"inner doc comment //! preserved", "//! crate doc v1\npub fn f() {}\n", "//! crate doc v2\npub fn f() {}\n", false},
		{"block doc comment /** preserved", "/** doc v1 */\npub fn f() {}\n", "/** doc v2 */\npub fn f() {}\n", false},
		{"inner block doc comment /*! preserved", "/*! doc v1 */\npub fn f() {}\n", "/*! doc v2 */\npub fn f() {}\n", false},
		{"raw string literal not stripped", "pub fn f() -> &'static str { r#\"// a\"# }\n", "pub fn f() -> &'static str { r#\"// b\"# }\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := IsNoop("src/lib.rs", []byte(tc.base), []byte(tc.head), Options{})
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsNoopPython(t *testing.T) {
	cases := []struct {
		name, base, head string
		want             bool
	}{
		{"regular comment", "# old\ndef f():\n    return 1\n", "# new\ndef f():\n    return 1\n", true},
		{"docstring preserved", "def f():\n    \"\"\"old doc\"\"\"\n    return 1\n", "def f():\n    \"\"\"new doc\"\"\"\n    return 1\n", false},
		{"coding comment preserved", "# -*- coding: utf-8 -*-\nx = 1\n", "# -*- coding: latin-1 -*-\nx = 1\n", false},
		{"type comment preserved", "x = []  # type: list[int]\n", "x = []  # type: list[str]\n", false},
		{"pragma comment preserved", "if x:  # pragma: no cover\n    pass\n", "if x:  # pragma: cover\n    pass\n", false},
		{"indentation change rejected", "def f():\n    if True:\n        return 1\n    return 2\n", "def f():\n    if True:\n        return 1\n        return 2\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := IsNoop("pkg/a.py", []byte(tc.base), []byte(tc.head), Options{})
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsNoopJSAndTS(t *testing.T) {
	cases := []struct {
		name, path, base, head string
		opt                    Options
		want                   bool
	}{
		{
			name: "top-level comment edit is noop",
			path: "src/a.ts",
			base: "// header v1\nexport const x = 1;\n",
			head: "// header v2\nexport const x = 1;\n",
			want: true,
		},
		{
			name: "comment inside function body refused (Function.prototype.toString)",
			path: "src/a.js",
			base: "export function f() {\n  // v1\n  return 1;\n}\n",
			head: "export function f() {\n  // v2\n  return 1;\n}\n",
			want: false,
		},
		{
			name: "comment inside class body refused",
			path: "src/a.js",
			base: "export class C {\n  // v1\n  m() { return 1; }\n}\n",
			head: "export class C {\n  // v2\n  m() { return 1; }\n}\n",
			want: false,
		},
		{
			name: "comment inside concise arrow body refused",
			path: "src/a.js",
			base: "export const f = () => /* v1 */ 1;\n",
			head: "export const f = () => /* v2 */ 1;\n",
			want: false,
		},
		{
			name: "comment between async and arrow refused",
			path: "src/a.js",
			base: "export const f = async /* v1 */ () => 1;\n",
			head: "export const f = async /* v2 */ () => 1;\n",
			want: false,
		},
		{
			name: "comment between arrow param and => refused",
			path: "src/a.js",
			base: "export const f = x /* v1 */ => x;\n",
			head: "export const f = x /* v2 */ => x;\n",
			want: false,
		},
		{
			name: "triple-slash reference preserved",
			path: "src/a.ts",
			base: "/// <reference path=\"a.d.ts\" />\nexport const x = 1;\n",
			head: "/// <reference path=\"b.d.ts\" />\nexport const x = 1;\n",
			want: false,
		},
		{
			name: "@jest-environment preserved",
			path: "src/a.test.ts",
			base: "/** @jest-environment jsdom */\nexport const x = 1;\n",
			head: "/** @jest-environment node */\nexport const x = 1;\n",
			want: false,
		},
		{
			name: "@ts-expect-error preserved",
			path: "src/a.ts",
			base: "// @ts-expect-error old\nexport const x = 1;\n",
			head: "// @ts-ignore new\nexport const x = 1;\n",
			want: false,
		},
		{
			name: "JSX text change rejected",
			path: "src/a.tsx",
			base: "export const C = () => <div>hello</div>;\n",
			head: "export const C = () => <div>world</div>;\n",
			want: false,
		},
		{
			name: "ASI newline removal refused even with IgnoreLineShifts",
			path: "src/a.js",
			base: "export function f() {\n  return\n  1\n}\n",
			head: "export function f() {\n  return 1\n}\n",
			opt:  Options{IgnoreLineShifts: true},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := IsNoop(tc.path, []byte(tc.base), []byte(tc.head), tc.opt)
			if got != tc.want {
				t.Fatalf("IsNoop(%s) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestIsNoopOtherLanguages(t *testing.T) {
	cases := []struct {
		name, path, base, head string
		want                   bool
	}{
		{"Java regular comment", "A.java", "// old\nclass A {}\n", "// new\nclass A {}\n", true},
		{"Java unicode escape in comment fails closed", "A.java", "// \\u000a class A {}\n", "// plain\nclass A {}\n", false},
		{"Java javadoc @tag preserved", "A.java", "/** @param x a */\nclass A {}\n", "/** @param x b */\nclass A {}\n", false},
		{"C# regular comment", "A.cs", "// old\nclass A {}\n", "// new\nclass A {}\n", true},
		{"C# #if directive preserved", "A.cs", "#if DEBUG\nclass A {}\n#endif\n", "#if RELEASE\nclass A {}\n#endif\n", false},
		{"C# /// XML doc preserved", "A.cs", "/// <summary>a</summary>\nclass A {}\n", "/// <summary>b</summary>\nclass A {}\n", false},
		{"Dart regular comment", "a.dart", "// old\nint f() => 1;\n", "// new\nint f() => 1;\n", true},
		{"Dart @dart language override preserved", "a.dart", "// @dart=2.19\nint f() => 1;\n", "// @dart=3.0\nint f() => 1;\n", false},
		{"Dart @pragma preserved", "a.dart", "// @pragma('vm:entry-point')\nint f() => 1;\n", "// plain\nint f() => 1;\n", false},
		{"PHP regular comment", "a.php", "<?php\n// old\n$x = 1;\n", "<?php\n// new\n$x = 1;\n", true},
		{"PHP 8 attribute #[...] not comment", "a.php", "<?php\n#[Route('/a')]\nclass C {}\n", "<?php\n#[Route('/b')]\nclass C {}\n", false},
		{"PHP docblock /** preserved", "a.php", "<?php\n/** @dataProvider p1 */\nclass C {}\n", "<?php\n/** @dataProvider p2 */\nclass C {}\n", false},
		{"Ruby regular comment", "a.rb", "# old\ndef f; 1; end\n", "# new\ndef f; 1; end\n", true},
		{"Ruby frozen_string_literal preserved", "a.rb", "# frozen_string_literal: true\nx = 'a'\n", "# frozen_string_literal: false\nx = 'a'\n", false},
		{"Ruby __END__ data preserved", "a.rb", "x = 1\n__END__\nhello\n", "x = 1\n__END__\nworld\n", false},
		{"C++ regular comment", "a.cpp", "// old\nint f() { return 1; }\n", "// new\nint f() { return 1; }\n", true},
		{"C++ #define preserved", "a.cpp", "#define X 1\nint f() { return X; }\n", "#define X 2\nint f() { return X; }\n", false},
		{"C++ line-continued // comment fails closed", "a.cpp", "// old \\\nint f() { return 1; }\n", "// new\nint f() { return 1; }\n", false},
		{"Zig regular comment", "a.zig", "// old\npub fn f() void {}\n", "// new\npub fn f() void {}\n", true},
		{"Zig /// doc comment preserved", "a.zig", "/// doc 1\npub fn f() void {}\n", "/// doc 2\npub fn f() void {}\n", false},
		{"invalid UTF-8 fails closed", "a.go", "package a\n// \xff\n", "package a\n// ok\n", false},
		{"NUL byte fails closed", "a.go", "package a\n// \x00\n", "package a\n// ok\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := IsNoop(tc.path, []byte(tc.base), []byte(tc.head), Options{})
			if got != tc.want {
				t.Fatalf("IsNoop(%s) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}
