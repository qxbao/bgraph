package noop

import (
	"bytes"
	"strings"
)

// lexJS tokenizes JavaScript/TypeScript/JSX/TSX source with strict fail-closed invariants:
//   - Preserves semantic directive comments (/// <reference ...>, @jest-environment,
//     @vitest-environment, @jsx*, @ts-*, @flow, @preserve, @license, /*! ... */, webpack/vite/istanbul/c8/v8,
//     sourceMappingURL/sourceURL, #! shebang).
//   - Refuses comment edits inside function/class/block/paren/bracket/concise-arrow bodies
//     (Function.prototype.toString() and Class.prototype.toString() safety!) by emitting
//     all non-top-level comments verbatim as tokens.
//   - Handles regex literals vs division, template literals with nested ${...}, and JSX text.
func lexJS(src []byte, jsx bool) ([]tok, bool) {
	src = stripBOM(src)
	l := &jsLexer{src: src, line: 1, rx: true, jsx: jsx}
	if len(src) >= 2 && src[0] == '#' && src[1] == '!' {
		j := 2
		for j < len(src) && src[j] != '\n' {
			j++
		}
		l.out = append(l.out, tok{kind: tkComment, line: 1, text: string(src[:j])})
		l.i = j
	}
	if !l.run(0, false) {
		return nil, false
	}
	if l.err || len(l.stack) != 0 {
		return nil, false
	}
	return l.out, true
}

type jsLexer struct {
	src        []byte
	i          int
	line       int
	rx         bool
	jsx        bool
	seenNL     bool
	err        bool
	depth      int
	stack      []byte // '(', '[', '{', '$' (template/JSX expr sentinel)
	out        []tok
	afterArrow bool // inside top-level concise arrow body `=> expr` (preserve comments for toString)
	funcHeader bool // between `function`/`class` keyword and its body `{`
}

func (l *jsLexer) inBody() bool {
	return len(l.stack) > 0 || l.afterArrow || l.funcHeader
}

// commentMayBeInFuncToString reports whether a comment at the current position could fall inside
// a function's source slice returned by Function.prototype.toString() (e.g. `async /* c */ () => 1`
// or `x /* c */ => 1`).
func (l *jsLexer) commentMayBeInFuncToString() bool {
	if l.inBody() {
		return true
	}
	if len(l.out) > 0 && l.out[len(l.out)-1].kind == tkWord && l.out[len(l.out)-1].text == "async" {
		return true
	}
	j := l.i
	for j < len(l.src) && (l.src[j] == ' ' || l.src[j] == '\t' || l.src[j] == '\r' || l.src[j] == '\n') {
		j++
	}
	return j+1 < len(l.src) && l.src[j] == '=' && l.src[j+1] == '>'
}

func (l *jsLexer) emit(kind uint8, line int, text string) {
	nl := l.seenNL
	l.seenNL = false
	l.out = append(l.out, tok{kind: kind, line: line, nlBefore: nl, text: text})
	if len(l.stack) == 0 && (l.afterArrow || l.funcHeader) {
		if kind == tkPunct && text == ";" {
			l.afterArrow = false
			l.funcHeader = false
		} else if nl && kind == tkWord && isJSTopStmtStart(text) {
			l.afterArrow = false
			l.funcHeader = false
		}
	}
}

func isJSTopStmtStart(w string) bool {
	switch w {
	case "export", "import", "const", "let", "var", "function", "class", "interface", "type", "enum", "declare", "async":
		return true
	}
	return false
}

func isJSRxKeyword(w string) bool {
	switch w {
	case "return", "typeof", "instanceof", "in", "of", "new", "delete", "throw", "case", "do", "else", "yield", "await", "default", "void":
		return true
	}
	return false
}

func isJSSemanticComment(lit string) bool {
	if strings.HasPrefix(lit, "///") || strings.HasPrefix(lit, "/*!") {
		return true
	}
	low := strings.ToLower(lit)
	for _, kw := range []string{
		"@jest-", "@vitest-", "@jsx", "@ts-", "@flow", "@noflow",
		"@preserve", "@license", "@__pure__", "@__no_side_effects__",
		"webpack", "vite-", "istanbul", "c8 ", "v8 ",
		"sourcemappingurl", "sourceurl",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func (l *jsLexer) run(base int, sub bool) bool {
	src := l.src
	n := len(src)
	for l.i < n {
		if l.err {
			return false
		}
		c := src[l.i]
		switch c {
		case ' ', '\t', '\r', '\v', '\f':
			l.i++
		case '\n':
			l.line++
			l.seenNL = true
			l.i++
		case '"', '\'':
			if !l.scanString(c) {
				return false
			}
		case '`':
			if !l.scanTemplate() {
				return false
			}
		case '/':
			if !l.scanSlash() {
				return false
			}
		case '(', '[':
			l.emit(tkPunct, l.line, string(src[l.i:l.i+1]))
			l.stack = append(l.stack, c)
			l.rx = true
			l.i++
		case ')':
			if len(l.stack) <= base || l.stack[len(l.stack)-1] != '(' {
				l.err = true
				return false
			}
			l.stack = l.stack[:len(l.stack)-1]
			l.emit(tkPunct, l.line, ")")
			l.rx = false
			l.i++
		case ']':
			if len(l.stack) <= base || l.stack[len(l.stack)-1] != '[' {
				l.err = true
				return false
			}
			l.stack = l.stack[:len(l.stack)-1]
			l.emit(tkPunct, l.line, "]")
			l.rx = false
			l.i++
		case '{':
			if len(l.stack) == 0 {
				l.funcHeader = false
				l.afterArrow = false
			}
			l.emit(tkPunct, l.line, "{")
			l.stack = append(l.stack, '{')
			l.rx = true
			l.i++
		case '}':
			if len(l.stack) <= base {
				if sub {
					l.i++
					return true
				}
				l.err = true
				return false
			}
			if l.stack[len(l.stack)-1] != '{' {
				l.err = true
				return false
			}
			l.stack = l.stack[:len(l.stack)-1]
			l.emit(tkPunct, l.line, "}")
			l.rx = true
			l.i++
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			l.scanNumber()
		case '<':
			if l.jsx && l.rx && l.jsxLooksLikeTag() {
				if !l.scanJSXElement() {
					return false
				}
				l.rx = false
				continue
			}
			l.scanPunct()
		default:
			if isJSIdentStart(c) {
				if c >= 0x80 && isUnicodeSpace(src[l.i:]) > 0 {
					l.i += isUnicodeSpace(src[l.i:])
					continue
				}
				l.scanWord()
			} else {
				l.scanPunct()
			}
		}
	}
	return !sub && !l.err
}

func isJSIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$' || c >= 0x80
}

func isJSIdentPart(c byte) bool {
	return isJSIdentStart(c) || (c >= '0' && c <= '9')
}

func isUnicodeSpace(b []byte) int {
	if len(b) < 2 {
		return 0
	}
	switch b[0] {
	case 0xC2:
		if b[1] == 0xA0 {
			return 2
		}
	case 0xE2:
		if len(b) >= 3 && b[1] == 0x80 {
			if (b[2] >= 0x80 && b[2] <= 0x8A) || b[2] == 0xA8 || b[2] == 0xA9 || b[2] == 0xAF {
				return 3
			}
		}
		if len(b) >= 3 && b[1] == 0x81 && b[2] == 0x9F {
			return 3
		}
	case 0xE3:
		if len(b) >= 3 && b[1] == 0x80 && b[2] == 0x80 {
			return 3
		}
	case 0xEF:
		if len(b) >= 3 && b[1] == 0xBB && b[2] == 0xBF {
			return 3
		}
	}
	return 0
}

func (l *jsLexer) scanWord() {
	src := l.src
	n := len(src)
	start := l.i
	j := start + 1
	for j < n && isJSIdentPart(src[j]) {
		if src[j] >= 0x80 && isUnicodeSpace(src[j:]) > 0 {
			break
		}
		j++
	}
	w := string(src[start:j])
	prevDot := len(l.out) > 0 && l.out[len(l.out)-1].kind == tkPunct && (l.out[len(l.out)-1].text == "." || l.out[len(l.out)-1].text == "?.")
	l.i = j
	l.emit(tkWord, l.line, w)
	if !prevDot {
		if len(l.stack) == 0 && (w == "function" || w == "class") {
			l.funcHeader = true
		}
		l.rx = isJSRxKeyword(w)
	} else {
		l.rx = false
	}
}

func (l *jsLexer) scanNumber() {
	src := l.src
	n := len(src)
	start := l.i
	j := start
	hex := false
	seenDot := false
	if src[j] == '.' {
		seenDot = true
		j++
	} else if src[j] == '0' && j+1 < n {
		switch src[j+1] | 0x20 {
		case 'x', 'o', 'b':
			hex = true
		}
	}
	for j < n {
		c := src[j]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
			j++
			continue
		}
		if c == '.' && !seenDot && !hex {
			seenDot = true
			j++
			continue
		}
		if (c == '+' || c == '-') && !hex && j > start && (src[j-1]|0x20) == 'e' {
			j++
			continue
		}
		break
	}
	l.i = j
	l.emit(tkNum, l.line, string(src[start:j]))
	l.rx = false
}

func (l *jsLexer) scanPunct() {
	src := l.src
	n := len(src)
	i := l.i
	c := src[i]
	var next byte
	if i+1 < n {
		next = src[i+1]
	}
	switch c {
	case '.':
		if next >= '0' && next <= '9' {
			l.scanNumber()
			return
		}
		if next == '.' && i+2 < n && src[i+2] == '.' {
			l.i += 3
			l.emit(tkPunct, l.line, "...")
			l.rx = true
			return
		}
		l.i++
		l.emit(tkPunct, l.line, ".")
		l.rx = false
	case '?':
		if next == '.' && !(i+2 < n && src[i+2] >= '0' && src[i+2] <= '9') {
			l.i += 2
			l.emit(tkPunct, l.line, "?.")
			l.rx = false
			return
		}
		l.i++
		l.emit(tkPunct, l.line, "?")
		l.rx = true
	case '=':
		if next == '>' {
			l.i += 2
			l.emit(tkPunct, l.line, "=>")
			if len(l.stack) == 0 {
				l.afterArrow = true
			}
			l.rx = true
			return
		}
		l.i++
		l.emit(tkPunct, l.line, "=")
		l.rx = true
	case '+', '-':
		if next == c {
			l.i += 2
			l.emit(tkPunct, l.line, string(src[i:i+2]))
			return
		}
		l.i++
		l.emit(tkPunct, l.line, string(src[i:i+1]))
		l.rx = true
	case '!':
		prevVal := !l.rx
		l.i++
		l.emit(tkPunct, l.line, "!")
		if prevVal && next != '=' {
			l.rx = false
		} else {
			l.rx = true
		}
	case ';':
		if len(l.stack) == 0 {
			l.funcHeader = false
			l.afterArrow = false
		}
		l.i++
		l.emit(tkPunct, l.line, ";")
		l.rx = true
	case '\\':
		// Escaped identifier: fail-closed
		l.err = true
	default:
		if c < 0x20 || c == 0x7f {
			l.err = true
			return
		}
		l.i++
		l.emit(tkPunct, l.line, string(src[i:i+1]))
		l.rx = true
	}
}

func (l *jsLexer) scanSlash() bool {
	src := l.src
	n := len(src)
	i := l.i
	if i+1 < n && src[i+1] == '/' {
		start := i
		startLine := l.line
		j := i + 2
		for j < n && src[j] != '\n' {
			j++
		}
		lit := strings.TrimRight(string(src[start:j]), "\r")
		l.i = j
		if l.commentMayBeInFuncToString() || isJSSemanticComment(lit) {
			l.emit(tkComment, startLine, lit)
		}
		return true
	}
	if i+1 < n && src[i+1] == '*' {
		start := i
		startLine := l.line
		k := bytes.Index(src[i+2:], []byte("*/"))
		if k < 0 {
			l.err = true
			return false
		}
		nlCount := bytes.Count(src[i+2:i+2+k], []byte{'\n'})
		lit := string(src[start : i+2+k+2])
		l.line += nlCount
		if nlCount > 0 {
			l.seenNL = true
		}
		l.i = i + k + 4
		if l.commentMayBeInFuncToString() || isJSSemanticComment(lit) {
			l.emit(tkComment, startLine, lit)
		}
		return true
	}
	if l.rx {
		return l.scanRegex()
	}
	l.i++
	l.emit(tkPunct, l.line, "/")
	l.rx = true
	return true
}

func (l *jsLexer) scanRegex() bool {
	src := l.src
	n := len(src)
	start := l.i
	j := start + 1
	inClass := false
	for j < n {
		c := src[j]
		if c == '\\' {
			if j+1 >= n || src[j+1] == '\n' || src[j+1] == '\r' {
				l.err = true
				return false
			}
			j += 2
			continue
		}
		if c == '\n' || c == '\r' {
			l.err = true
			return false
		}
		if c == '[' {
			inClass = true
		} else if c == ']' {
			inClass = false
		} else if c == '/' && !inClass {
			j++
			for j < n && isJSIdentPart(src[j]) {
				j++
			}
			l.i = j
			l.emit(tkStr, l.line, string(src[start:j]))
			l.rx = false
			return true
		}
		j++
	}
	l.err = true
	return false
}

func (l *jsLexer) scanString(q byte) bool {
	src := l.src
	n := len(src)
	start := l.i
	startLine := l.line
	j := start + 1
	for j < n {
		c := src[j]
		if c == '\\' {
			if j+1 >= n {
				l.err = true
				return false
			}
			if src[j+1] == '\r' && j+2 < n && src[j+2] == '\n' {
				l.line++
				j += 3
			} else {
				if src[j+1] == '\n' {
					l.line++
				}
				j += 2
			}
			continue
		}
		if c == '\n' || c == '\r' {
			l.err = true
			return false
		}
		if c == q {
			l.i = j + 1
			l.emit(tkStr, startLine, string(src[start:j+1]))
			l.rx = false
			return true
		}
		j++
	}
	l.err = true
	return false
}

func (l *jsLexer) scanTemplate() bool {
	src := l.src
	n := len(src)
	startLine := l.line
	segStart := l.i
	l.i++
	for l.i < n {
		c := src[l.i]
		if c == '\\' {
			if l.i+1 >= n {
				l.err = true
				return false
			}
			if src[l.i+1] == '\n' {
				l.line++
			}
			l.i += 2
			continue
		}
		if c == '\n' {
			l.line++
			l.i++
			continue
		}
		if c == '`' {
			l.i++
			l.emit(tkStr, startLine, string(src[segStart:l.i]))
			l.rx = false
			return true
		}
		if c == '$' && l.i+1 < n && src[l.i+1] == '{' {
			l.emit(tkStr, startLine, string(src[segStart:l.i+2]))
			l.i += 2
			if l.depth++; l.depth > 128 {
				l.err = true
				return false
			}
			l.stack = append(l.stack, '$')
			l.rx = true
			ok := l.run(len(l.stack), true)
			l.stack = l.stack[:len(l.stack)-1]
			l.depth--
			if !ok {
				l.err = true
				return false
			}
			l.emit(tkPunct, l.line, "}")
			segStart = l.i
			startLine = l.line
			continue
		}
		l.i++
	}
	l.err = true
	return false
}

// jsxLooksLikeTag checks whether `<` in expression position opens a JSX tag or fragment.
func (l *jsLexer) jsxLooksLikeTag() bool {
	src := l.src
	n := len(src)
	j := l.i + 1
	if j >= n {
		return false
	}
	if src[j] == '>' {
		return true
	}
	if !isJSIdentStart(src[j]) {
		return false
	}
	k := j
	for k < n && (isJSIdentPart(src[k]) || src[k] == '-' || src[k] == '.' || src[k] == ':') {
		k++
	}
	m := k
	for m < n && (src[m] == ' ' || src[m] == '\t' || src[m] == '\n' || src[m] == '\r') {
		m++
	}
	if m < n {
		if src[m] == ',' || src[m] == '=' {
			return false // TSX generic arrow <T,>(...) or <T = ...>
		}
		if bytes.HasPrefix(src[m:], []byte("extends")) && (m+7 >= n || !isJSIdentPart(src[m+7])) {
			return false
		}
	}
	return true
}

// scanJSXElement scans a JSX element tree, preserving JSX text verbatim and scanning `{expr}`
// interpolations recursively (where len(stack) > 0 ensures comments are preserved verbatim).
func (l *jsLexer) scanJSXElement() bool {
	if l.depth++; l.depth > 128 {
		l.err = true
		return false
	}
	defer func() { l.depth-- }()

	depth := 0
	for {
		kind, ok := l.scanJSXTag()
		if !ok {
			return false
		}
		switch kind {
		case 1: // open tag <Tag ...>
			depth++
		case 2: // self-closing <Tag ... />
			if depth == 0 {
				return true
			}
		case 3: // closing </Tag>
			depth--
			if depth <= 0 {
				return depth == 0
			}
		}
		// Scan JSX children until next `<`
		textStart := l.i
		textLine := l.line
		for l.i < len(l.src) {
			c := l.src[l.i]
			if c == '<' {
				if l.i > textStart {
					l.emit(tkJSXText, textLine, string(l.src[textStart:l.i]))
				}
				break
			}
			if c == '{' {
				if l.i > textStart {
					l.emit(tkJSXText, textLine, string(l.src[textStart:l.i]))
				}
				l.emit(tkPunct, l.line, "{")
				l.i++
				l.stack = append(l.stack, '$')
				l.rx = true
				ok := l.run(len(l.stack), true)
				l.stack = l.stack[:len(l.stack)-1]
				if !ok {
					l.err = true
					return false
				}
				l.emit(tkPunct, l.line, "}")
				textStart = l.i
				textLine = l.line
				continue
			}
			if c == '\n' {
				l.line++
			}
			l.i++
		}
		if l.i >= len(l.src) {
			l.err = true
			return false
		}
	}
}

// scanJSXTag scans a single JSX tag starting at '<'. Returns (1=open, 2=self-closing, 3=close).
func (l *jsLexer) scanJSXTag() (int, bool) {
	src := l.src
	n := len(src)
	if l.i >= n || src[l.i] != '<' {
		l.err = true
		return 0, false
	}
	l.emit(tkPunct, l.line, "<")
	l.i++
	closing := false
	if l.i < n && src[l.i] == '/' {
		closing = true
		l.emit(tkPunct, l.line, "/")
		l.i++
	}
	for l.i < n {
		c := src[l.i]
		switch c {
		case ' ', '\t', '\r':
			l.i++
		case '\n':
			l.line++
			l.seenNL = true
			l.i++
		case '>':
			l.emit(tkPunct, l.line, ">")
			l.i++
			if closing {
				return 3, true
			}
			return 1, true
		case '<':
			// Generic type arguments on JSX tags (<Comp<T> />) or malformed tag: fail-closed.
			l.err = true
			return 0, false
		case '/':
			if l.i+1 < n && src[l.i+1] == '>' && !closing {
				l.emit(tkPunct, l.line, "/>")
				l.i += 2
				return 2, true
			}
			if l.i+1 < n && (src[l.i+1] == '/' || src[l.i+1] == '*') {
				// Comment inside JSX tag: preserve verbatim (may be inside component function body)
				if !l.scanSlash() {
					return 0, false
				}
				continue
			}
			l.err = true
			return 0, false
		case '"', '\'':
			if !l.scanString(c) {
				return 0, false
			}
		case '{':
			l.emit(tkPunct, l.line, "{")
			l.i++
			l.stack = append(l.stack, '$')
			l.rx = true
			ok := l.run(len(l.stack), true)
			l.stack = l.stack[:len(l.stack)-1]
			if !ok {
				l.err = true
				return 0, false
			}
			l.emit(tkPunct, l.line, "}")
		default:
			if isJSIdentStart(c) {
				j := l.i + 1
				for j < n && (isJSIdentPart(src[j]) || src[j] == '-' || src[j] == ':' || src[j] == '.') {
					j++
				}
				l.emit(tkWord, l.line, string(src[l.i:j]))
				l.i = j
			} else {
				l.emit(tkPunct, l.line, string(src[l.i:l.i+1]))
				l.i++
			}
		}
	}
	l.err = true
	return 0, false
}
