package noop

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/qxbao/bgraph/internal/tree"
)

// lexGo tokenizes Go source via go/scanner with strict preservation of all semantic comments:
//   - //go:* compiler/build/embed directives
//   - //+build and // +build legacy build constraints
//   - //line and /*line line directives
//   - //export and //extern directives
//   - #cgo directives and ALL comments in files that import "C" (cgo preamble)
//   - // Output: and // Unordered output: blocks in *_test.go files
func lexGo(filePath string, src []byte) ([]tok, bool) {
	isTest := strings.HasSuffix(path.Base(filePath), "_test.go")

	// If the file imports "C", preserve all comments to guarantee cgo preamble safety.
	preserveAllComments := (bytes.Contains(src, []byte(`"C"`)) || bytes.Contains(src, []byte("`C`"))) && goImportsC(src)

	fset := token.NewFileSet()
	file := fset.AddFile(filePath, fset.Base(), len(src))
	var s scanner.Scanner
	hasErr := false
	s.Init(file, src, func(_ token.Position, _ string) {
		hasErr = true
	}, scanner.ScanComments)

	var out []tok
	inOutputBlock := false
	for {
		pos, tk, lit := s.Scan()
		if hasErr {
			return nil, false
		}
		if tk == token.EOF {
			break
		}
		line := file.Line(pos)
		if tk == token.COMMENT {
			if preserveAllComments || isGoSemanticComment(lit) {
				out = append(out, tok{kind: tkComment, line: line, text: lit})
				continue
			}
			if isTest {
				if inOutputBlock || isGoExampleOutputComment(lit) {
					inOutputBlock = true
					out = append(out, tok{kind: tkComment, line: line, text: lit})
					continue
				}
			}
			continue
		}
		if inOutputBlock {
			inOutputBlock = false
		}
		text := lit
		if text == "" {
			text = tk.String()
		}
		if tk == token.SEMICOLON {
			// Normalize explicit ';' and ASI-inserted "\n" to ";" so removing a redundant
			// trailing semicolon is treated as formatting while ASI presence is preserved.
			text = ";"
		}
		out = append(out, tok{kind: goTokKind(tk), line: line, text: text})
	}
	return out, !hasErr
}

func goTokKind(tk token.Token) uint8 {
	switch {
	case tk == token.IDENT || tk.IsKeyword():
		return tkWord
	case tk == token.STRING || tk == token.CHAR:
		return tkStr
	case tk == token.INT || tk == token.FLOAT || tk == token.IMAG:
		return tkNum
	default:
		return tkPunct
	}
}

func isGoSemanticComment(lit string) bool {
	if strings.HasPrefix(lit, "//go:") ||
		strings.HasPrefix(lit, "//line ") ||
		strings.HasPrefix(lit, "//line\t") ||
		strings.HasPrefix(lit, "/*line ") ||
		strings.HasPrefix(lit, "/*line\t") ||
		strings.HasPrefix(lit, "//export ") ||
		strings.HasPrefix(lit, "//export\t") ||
		strings.HasPrefix(lit, "//extern ") ||
		strings.HasPrefix(lit, "//extern\t") {
		return true
	}
	if strings.HasPrefix(lit, "//") {
		rest := strings.TrimLeft(lit[2:], " \t")
		if strings.HasPrefix(rest, "+build ") || rest == "+build" || strings.HasPrefix(rest, "+build\t") {
			return true
		}
	}
	if strings.Contains(lit, "#cgo") {
		return true
	}
	return false
}

// isGoExampleOutputComment detects Go testable Example output comments (`// Output:` or `// Unordered output:`,
// case-insensitive, matching go/doc.Examples).
func isGoExampleOutputComment(lit string) bool {
	if strings.HasPrefix(lit, "//") {
		rest := strings.TrimLeft(lit[2:], " \t")
		low := strings.ToLower(rest)
		if strings.HasPrefix(low, "output:") {
			return true
		}
		if strings.HasPrefix(low, "unordered") {
			after := strings.TrimLeft(low[len("unordered"):], " \t")
			if strings.HasPrefix(after, "output:") {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(lit, "/*") {
		low := strings.ToLower(lit)
		return strings.Contains(low, "output:")
	}
	return false
}

// goImportsC reports whether a Go source file contains an `import "C"` declaration
// (single or grouped import block).
func goImportsC(src []byte) bool {
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	hasErr := false
	s.Init(file, src, func(_ token.Position, _ string) {
		hasErr = true
	}, 0)

	const (
		stTop = iota
		stAfterImport
		stInImportGroup
	)
	state := stTop
	for {
		_, tk, lit := s.Scan()
		if hasErr {
			return true // fail-closed: preserve all comments if scan errs
		}
		if tk == token.EOF {
			return false
		}
		switch state {
		case stTop:
			if tk == token.IMPORT {
				state = stAfterImport
			}
		case stAfterImport:
			switch tk {
			case token.LPAREN:
				state = stInImportGroup
			case token.STRING:
				if lit == `"C"` || lit == "`C`" {
					return true
				}
				state = stTop
			case token.IDENT, token.PERIOD:
				// optional import alias before path
			default:
				state = stTop
			}
		case stInImportGroup:
			switch tk {
			case token.RPAREN:
				state = stTop
			case token.STRING:
				if lit == `"C"` || lit == "`C`" {
					return true
				}
			}
		}
	}
}

var goSelfReadImports = []string{
	"go/parser", "go/ast", "go/doc", "go/build", "go/format", "go/types", "go/scanner",
	"golang.org/x/tools/go/packages",
}

// GoPackageReadsOwnSources reports whether any *_test.go file in Go package directory dir of tree t
// may inspect the package's own Go source files or comments as data (mirroring godyn.ReadsOwnSources).
// Fails closed if any *_test.go file in dir cannot be read or parsed.
func GoPackageReadsOwnSources(t tree.Tree, dir string) bool {
	if t == nil {
		return false
	}
	for _, f := range t.Files() {
		if path.Dir(f) != dir || !strings.HasSuffix(path.Base(f), "_test.go") {
			continue
		}
		src, err := t.Read(f)
		if err != nil {
			return true
		}
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, f, src, parser.SkipObjectResolution)
		if err != nil {
			return true
		}
		imps := map[string]bool{}
		for _, im := range af.Imports {
			if p, err := strconv.Unquote(im.Path.Value); err == nil {
				imps[p] = true
			}
		}
		for p := range imps {
			if slices.Contains(goSelfReadImports, p) || p == "golang.org/x/tools/go/analysis" || strings.HasPrefix(p, "golang.org/x/tools/go/analysis/") {
				return true
			}
		}
		if imps["go/token"] && imps["go/printer"] {
			return true
		}
		reads := false
		ast.Inspect(af, func(n ast.Node) bool {
			if reads {
				return false
			}
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			v, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			v = strings.ReplaceAll(v, "\\", "/")
			s := strings.TrimPrefix(v, "./")
			switch {
			case v == "." || v == "./" || s == "*.go" || (strings.HasSuffix(s, ".go") && !strings.Contains(s, "/") && strings.ContainsAny(s, "*?[")):
				reads = true
			case strings.HasSuffix(s, ".go") && s != "" && t.Has(path.Join(dir, s)) && path.Dir(path.Join(dir, s)) == dir:
				reads = true
			}
			return !reads
		})
		if reads {
			return true
		}
	}
	return false
}
