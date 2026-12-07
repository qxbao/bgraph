package evalkit

import (
	"unicode/utf8"
)

// Token-level mutation generators for Elixir and Zig (T2). Both languages' formatters (`mix format`, `zig fmt`) put spaces around
// binary operators, so a candidate operator is a whitespace-delimited run of code bytes that is exactly the operator; keywords
// (and/or/true/false) are word-bounded. A code mask first blanks out comments, strings, char literals, sigils and heredocs, so
// nothing inside them is mutated.

// binaryOps maps an Elixir operator to its replacement and the report name; zigOps is the Zig subset (Zig has no ===/!==, and its
// `||` merges error sets).
var binaryOps = map[string][2]string{
	"==":  {"!=", "eq-ne"},
	"!=":  {"==", "ne-eq"},
	"===": {"!==", "eq-ne"},
	"!==": {"===", "ne-eq"},
	"<":   {">=", "lt-ge"},
	">":   {"<=", "gt-le"},
	"<=":  {">", "le-gt"},
	">=":  {"<", "ge-lt"},
	"&&":  {"||", "and-or"},
	"||":  {"&&", "or-and"},
	"+":   {"-", "add-sub"},
	"-":   {"+", "sub-add"},
}

var keywordOps = map[string][2]string{
	"and":   {"or", "and-or"},
	"or":    {"and", "or-and"},
	"true":  {"false", "true-false"},
	"false": {"true", "false-true"},
}

func lexIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func lexSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// tokenCands finds the operator and keyword candidates in the code bytes of src. ops: whitespace-delimited exact runs; words:
// word-bounded keywords whose neighbours are not in noBefore / noAfter.
func tokenCands(src []byte, code []bool, ops, words map[string][2]string, noBefore, noAfter string) []rustCand {
	var out []rustCand
	n := len(src)
	for i := 0; i < n; {
		if !code[i] || lexSpace(src[i]) {
			i++
			continue
		}
		j := i
		for j < n && code[j] && !lexSpace(src[j]) {
			j++
		}
		run := string(src[i:j])
		if rep, ok := ops[run]; ok && i > 0 && lexSpace(src[i-1]) && code[i-1] && j < n && lexSpace(src[j]) && code[j] {
			out = append(out, rustCand{Start: i, End: j, Repl: rep[0], Op: rep[1]})
		}
		// keywords inside the run
		for k := i; k < j; {
			if !lexIdentByte(src[k]) {
				k++
				continue
			}
			e := k
			for e < j && lexIdentByte(src[e]) {
				e++
			}
			w := string(src[k:e])
			if rep, ok := words[w]; ok && (k == 0 || !containsByte(noBefore, src[k-1]) && !lexIdentByte(src[k-1])) &&
				(e == n || !containsByte(noAfter, src[e]) && !lexIdentByte(src[e])) {
				out = append(out, rustCand{Start: k, End: e, Repl: rep[0], Op: rep[1]})
			}
			k = e
		}
		i = j
	}
	return out
}

func containsByte(s string, c byte) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return true
		}
	}
	return false
}

// ---- Elixir ----

// elixirCodeMask marks the code bytes of an Elixir source: comments, strings and charlists (with their interpolations), heredocs,
// sigils, quoted atoms and char literals (`?x`) are not code.
func elixirCodeMask(src []byte) []bool {
	code := make([]bool, len(src))
	n := len(src)
	mark := func(a, b int) {
		for k := a; k < b && k < n; k++ {
			code[k] = false
		}
	}
	for k := range code {
		code[k] = true
	}
	for i := 0; i < n; {
		c := src[i]
		switch {
		case c == '#':
			e := i
			for e < n && src[e] != '\n' {
				e++
			}
			mark(i, e)
			i = e
		case c == '"' || c == '\'':
			e := exQuoted(src, i)
			mark(i, e)
			i = e
		case c == '~' && i+1 < n && (src[i+1] >= 'a' && src[i+1] <= 'z' || src[i+1] >= 'A' && src[i+1] <= 'Z'):
			e := exSigil(src, i)
			mark(i, e)
			i = e
		case c == '?' && (i == 0 || !lexIdentByte(src[i-1]) && src[i-1] != '?' && src[i-1] != '!') && i+1 < n && !lexSpace(src[i+1]):
			e := i + 2
			if src[i+1] == '\\' {
				e = i + 3
			} else if _, sz := utf8.DecodeRune(src[i+1:]); sz > 1 {
				e = i + 1 + sz
			}
			mark(i, e)
			i = e
		default:
			i++
		}
	}
	return code
}

// exQuoted returns the end (exclusive) of the string, charlist or heredoc starting at i (src[i] is the quote).
func exQuoted(src []byte, i int) int {
	q := src[i]
	if i+2 < len(src) && src[i+1] == q && src[i+2] == q {
		return exHeredoc(src, i+3, q)
	}
	return exDelimited(src, i+1, q, q, true)
}

// exHeredoc scans a heredoc body from i to the line whose first non-blank characters are the closing triple quote.
func exHeredoc(src []byte, i int, q byte) int {
	n := len(src)
	for i < n {
		if src[i] == '\\' {
			i += 2
			continue
		}
		if src[i] == '#' && i+1 < n && src[i+1] == '{' {
			i = exInterp(src, i+2)
			continue
		}
		if src[i] == q && i+2 < n && src[i+1] == q && src[i+2] == q {
			return i + 3
		}
		i++
	}
	return n
}

// exDelimited scans to the closing delimiter (nesting open/close when they differ); escapes and interpolations are skipped.
func exDelimited(src []byte, i int, open, close byte, interp bool) int {
	n := len(src)
	depth := 1
	for i < n {
		c := src[i]
		switch {
		case c == '\\':
			i += 2
			continue
		case interp && c == '#' && i+1 < n && src[i+1] == '{':
			i = exInterp(src, i+2)
			continue
		case c == close:
			depth--
			if depth == 0 || open == close {
				return i + 1
			}
		case c == open:
			depth++
		}
		i++
	}
	return n
}

// exInterp skips an interpolation body (after `#{`) to its closing brace, skipping nested strings.
func exInterp(src []byte, i int) int {
	n := len(src)
	depth := 1
	for i < n {
		switch c := src[i]; {
		case c == '"' || c == '\'':
			i = exQuoted(src, i)
			continue
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
		i++
	}
	return n
}

var sigilClose = map[byte]byte{'(': ')', '[': ']', '{': '}', '<': '>', '/': '/', '|': '|', '"': '"', '\'': '\''}

// exSigil returns the end of the sigil starting at i (`~` + letters + delimited body + modifiers).
func exSigil(src []byte, i int) int {
	n := len(src)
	j := i + 1
	lower := src[j] >= 'a' && src[j] <= 'z'
	for j < n && (src[j] >= 'a' && src[j] <= 'z' || src[j] >= 'A' && src[j] <= 'Z' || src[j] >= '0' && src[j] <= '9') {
		j++
	}
	if j >= n {
		return n
	}
	open := src[j]
	close, ok := sigilClose[open]
	if !ok {
		return j
	}
	var e int
	if (open == '"' || open == '\'') && j+2 < n && src[j+1] == open && src[j+2] == open {
		e = exHeredoc(src, j+3, open)
	} else {
		e = exDelimited(src, j+1, open, close, lower)
	}
	for e < n && (src[e] >= 'a' && src[e] <= 'z' || src[e] >= 'A' && src[e] <= 'Z') {
		e++
	}
	return e
}

// elixirScan returns the mutation candidates of one Elixir source file.
func elixirScan(src []byte) []rustCand {
	return tokenCands(src, elixirCodeMask(src), binaryOps, keywordOps, ":.@?!&", ":?!")
}

// GenElixirMutants deterministically picks up to n mutants spread over the files (see spreadMutants).
func GenElixirMutants(files []RustMutantSource, seed, idPrefix string, n int) []T2Mutant {
	cands := map[string][]rustCand{}
	for _, f := range files {
		cands[f.Path] = elixirScan(f.Data)
	}
	return spreadMutants(files, cands, nil, seed, idPrefix, n)
}

// ---- Zig ----

// zigCodeMask marks the code bytes of a Zig source: comments, string and char literals and `\\` multiline string lines are not
// code; neither are test blocks (`test "name" { ... }`, `test name { ... }`, `test { ... }`), whose bodies are test code.
func zigCodeMask(src []byte) []bool {
	n := len(src)
	code := make([]bool, n)
	for k := range code {
		code[k] = true
	}
	mark := func(a, b int) {
		for k := a; k < b && k < n; k++ {
			code[k] = false
		}
	}
	for i := 0; i < n; {
		c := src[i]
		switch {
		case c == '/' && i+1 < n && src[i+1] == '/', c == '\\' && i+1 < n && src[i+1] == '\\':
			e := i
			for e < n && src[e] != '\n' {
				e++
			}
			mark(i, e)
			i = e
		case c == '"' || c == '\'':
			e := i + 1
			for e < n && src[e] != c && src[e] != '\n' {
				if src[e] == '\\' {
					e++
				}
				e++
			}
			if e < n && src[e] == c {
				e++
			}
			mark(i, e)
			i = e
		default:
			i++
		}
	}
	// test blocks
	for i := 0; i+4 <= n; i++ {
		if !code[i] || string(src[i:i+4]) != "test" || (i > 0 && (lexIdentByte(src[i-1]) || src[i-1] == '.' || src[i-1] == '@')) ||
			(i+4 < n && lexIdentByte(src[i+4])) {
			continue
		}
		j := i + 4
		for j < n && (lexSpace(src[j]) || !code[j]) { // blanks and the test name string
			j++
		}
		if j < n && lexIdentByte(src[j]) { // `test ident {`
			for j < n && lexIdentByte(src[j]) {
				j++
			}
			for j < n && lexSpace(src[j]) {
				j++
			}
		}
		if j >= n || src[j] != '{' {
			continue
		}
		depth, e := 0, j
		for ; e < n; e++ {
			if !code[e] {
				continue
			}
			if src[e] == '{' {
				depth++
			} else if src[e] == '}' {
				depth--
				if depth == 0 {
					e++
					break
				}
			}
		}
		mark(i, e)
		i = e
	}
	return code
}

// zigScan returns the mutation candidates of one Zig source file.
func zigScan(src []byte) []rustCand {
	return tokenCands(src, zigCodeMask(src), zigOps, keywordOps, ".@", "")
}

// GenZigMutants deterministically picks up to n mutants spread over the files (see spreadMutants).
func GenZigMutants(files []RustMutantSource, seed, idPrefix string, n int) []T2Mutant {
	cands := map[string][]rustCand{}
	for _, f := range files {
		cands[f.Path] = zigScan(f.Data)
	}
	return spreadMutants(files, cands, nil, seed, idPrefix, n)
}

var zigOps = map[string][2]string{
	"==": {"!=", "eq-ne"},
	"!=": {"==", "ne-eq"},
	"<":  {">=", "lt-ge"},
	">":  {"<=", "gt-le"},
	"<=": {">", "le-gt"},
	">=": {"<", "ge-lt"},
	"+":  {"-", "add-sub"},
	"-":  {"+", "sub-add"},
}
