package noop

import (
	"bytes"
	"strings"
)

// lexPython tokenizes Python source with strict fail-closed semantics:
//   - Never strips string literals (so docstrings are ALWAYS preserved verbatim).
//   - Tracks structural indentation (INDENT / DEDENT / NEWLINE) outside brackets and fails closed
//     on mixed tabs/spaces or inconsistent dedents.
//   - Preserves semantic comments: line-1 shebang (#!), # coding:/coding=, # type:, # pragma:,
//     # doctest:, # pyright:, # mypy:.
//   - Fails closed on Python 3.12+ nested quotes inside f-string/t-string interpolations.
func lexPython(src []byte) ([]tok, bool) {
	src = stripBOM(src)
	n := len(src)
	i := 0
	line := 1
	var out []tok

	indentStack := []int{0}
	indentStyle := byte(0) // ' ' or '\t' once observed; mixing fails closed
	parenDepth := 0
	atLineStart := true
	lineHasTokens := false
	seenNL := false

	// Preserve line-1 shebang verbatim.
	if n >= 2 && src[0] == '#' && src[1] == '!' {
		j := 2
		for j < n && src[j] != '\n' {
			j++
		}
		out = append(out, tok{kind: tkComment, line: 1, text: string(src[:j])})
		i = j
		if i < n && src[i] == '\n' {
			line++
			i++
			seenNL = true
		}
	}

	for i < n {
		if atLineStart && parenDepth == 0 {
			// Measure leading indentation of this physical line.
			j := i
			indent := 0
			for j < n && (src[j] == ' ' || src[j] == '\t') {
				if indentStyle == 0 {
					indentStyle = src[j]
				} else if indentStyle != src[j] {
					return nil, false // mixed tabs and spaces: fail-closed
				}
				indent++
				j++
			}
			// Blank line or comment-only line does not affect indentation.
			if j >= n {
				break
			}
			if src[j] == '\r' && j+1 < n && src[j+1] == '\n' {
				j++
			}
			if src[j] == '\n' {
				line++
				i = j + 1
				seenNL = true
				continue
			}
			if src[j] == '#' {
				cStart := j
				for j < n && src[j] != '\n' {
					j++
				}
				lit := strings.TrimRight(string(src[cStart:j]), "\r")
				if isPySemanticComment(lit) {
					out = append(out, tok{kind: tkComment, line: line, nlBefore: seenNL, text: lit})
					seenNL = false
				}
				if j < n && src[j] == '\n' {
					line++
					j++
					seenNL = true
				}
				i = j
				continue
			}
			// Real code starts on this line: reconcile indentation stack.
			i = j
			atLineStart = false
			cur := indentStack[len(indentStack)-1]
			if indent > cur {
				indentStack = append(indentStack, indent)
				out = append(out, tok{kind: tkIndent, line: line, nlBefore: true, text: "INDENT"})
			} else if indent < cur {
				for len(indentStack) > 1 && indentStack[len(indentStack)-1] > indent {
					indentStack = indentStack[:len(indentStack)-1]
					out = append(out, tok{kind: tkDedent, line: line, nlBefore: true, text: "DEDENT"})
				}
				if indentStack[len(indentStack)-1] != indent {
					return nil, false // inconsistent dedent: fail-closed
				}
			}
		}

		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}
		if c == '\\' {
			// Explicit line continuation
			j := i + 1
			if j < n && src[j] == '\r' {
				j++
			}
			if j < n && src[j] == '\n' {
				line++
				i = j + 1
				continue
			}
			return nil, false
		}
		if c == '\n' {
			if parenDepth == 0 {
				if lineHasTokens {
					out = append(out, tok{kind: tkNewline, line: line, text: "\n"})
					lineHasTokens = false
				}
				atLineStart = true
			}
			line++
			i++
			seenNL = true
			continue
		}
		if c == '#' {
			start := i
			for i < n && src[i] != '\n' {
				i++
			}
			lit := strings.TrimRight(string(src[start:i]), "\r")
			if isPySemanticComment(lit) {
				out = append(out, tok{kind: tkComment, line: line, nlBefore: seenNL, text: lit})
				seenNL = false
				lineHasTokens = true
			}
			continue
		}

		// String literals (including prefixed r/u/b/f/t/rb/br/rf/fr/rt/tr strings)
		if c == '\'' || c == '"' || pyStringPrefix(src, i) > 0 {
			prefLen := 0
			if c != '\'' && c != '"' {
				prefLen = pyStringPrefix(src, i)
			}
			startLine := line
			end, ok := scanPyString(src, i, prefLen, &line)
			if !ok {
				return nil, false
			}
			out = append(out, tok{kind: tkStr, line: startLine, nlBefore: seenNL, text: string(src[i:end])})
			seenNL = false
			lineHasTokens = true
			i = end
			continue
		}

		// Identifiers / keywords
		if isASCIIIdentStart(c) {
			j := i + 1
			for j < n && isASCIIIdentPart(src[j]) {
				j++
			}
			out = append(out, tok{kind: tkWord, line: line, nlBefore: seenNL, text: string(src[i:j])})
			seenNL = false
			lineHasTokens = true
			i = j
			continue
		}

		// Numbers
		if c >= '0' && c <= '9' {
			j := i + 1
			for j < n && (isASCIIIdentPart(src[j]) || src[j] == '.' || ((src[j] == '+' || src[j] == '-') && (src[j-1] == 'e' || src[j-1] == 'E'))) {
				j++
			}
			out = append(out, tok{kind: tkNum, line: line, nlBefore: seenNL, text: string(src[i:j])})
			seenNL = false
			lineHasTokens = true
			i = j
			continue
		}

		// Brackets / punctuation
		switch c {
		case '(', '[', '{':
			parenDepth++
		case ')', ']', '}':
			if parenDepth == 0 {
				return nil, false
			}
			parenDepth--
		}
		out = append(out, tok{kind: tkPunct, line: line, nlBefore: seenNL, text: string(src[i : i+1])})
		seenNL = false
		lineHasTokens = true
		i++
	}

	if parenDepth != 0 {
		return nil, false
	}
	if lineHasTokens {
		out = append(out, tok{kind: tkNewline, line: line, text: "\n"})
	}
	for len(indentStack) > 1 {
		indentStack = indentStack[:len(indentStack)-1]
		out = append(out, tok{kind: tkDedent, line: line, nlBefore: true, text: "DEDENT"})
	}
	return out, true
}

func isPySemanticComment(lit string) bool {
	if strings.HasPrefix(lit, "#!") {
		return true
	}
	low := strings.ToLower(lit)
	for _, kw := range []string{"coding:", "coding=", "type:", "pragma:", "doctest:", "pyright:", "mypy:"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func pyStringPrefix(src []byte, i int) int {
	n := len(src)
	if i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') {
		switch src[i] | 0x20 {
		case 'r', 'u', 'b', 'f', 't':
			return 1
		}
	}
	if i+2 < n && (src[i+2] == '\'' || src[i+2] == '"') {
		a, b := src[i]|0x20, src[i+1]|0x20
		switch {
		case (a == 'r' && (b == 'b' || b == 'f' || b == 't')) ||
			((a == 'b' || a == 'f' || a == 't') && b == 'r'):
			return 2
		}
	}
	return 0
}

func scanPyString(src []byte, i, prefLen int, line *int) (int, bool) {
	n := len(src)
	isRaw := false
	isInterp := false
	for k := 0; k < prefLen; k++ {
		switch src[i+k] | 0x20 {
		case 'r':
			isRaw = true
		case 'f', 't':
			isInterp = true
		}
	}
	qStart := i + prefLen
	q := src[qStart]
	triple := qStart+2 < n && src[qStart+1] == q && src[qStart+2] == q
	j := qStart + 1
	if triple {
		j = qStart + 3
	}
	braceDepth := 0
	for j < n {
		c := src[j]
		if c == '\\' {
			if j+1 >= n {
				return 0, false
			}
			if src[j+1] == '\n' {
				*line++
			}
			if isRaw && src[j+1] == q {
				j += 2
				continue
			}
			j += 2
			continue
		}
		if isInterp {
			if c == '{' {
				if j+1 < n && src[j+1] == '{' {
					j += 2
					continue
				}
				braceDepth++
				j++
				continue
			}
			if c == '}' {
				if braceDepth > 0 {
					braceDepth--
					j++
					continue
				}
				if j+1 < n && src[j+1] == '}' {
					j += 2
					continue
				}
			}
			// Python 3.12+ permits nested same-quote strings or '#' comments inside f-string {...};
			// fail closed rather than risk mis-terminating the outer f-string.
			if braceDepth > 0 && (c == q || c == '#') {
				return 0, false
			}
		}
		if c == '\n' {
			if !triple {
				return 0, false
			}
			*line++
			j++
			continue
		}
		if c == q {
			if triple {
				if j+2 < n && src[j+1] == q && src[j+2] == q {
					return j + 3, true
				}
				j++
				continue
			}
			return j + 1, true
		}
		j++
	}
	return 0, false
}

// PythonInspectsSource reports whether Python source src references inspect.getcomments,
// inspect.getsource, inspect.getsourcelines, or inspect.getsourcefile.
func PythonInspectsSource(src []byte) bool {
	return bytes.Contains(src, []byte("getcomments")) || bytes.Contains(src, []byte("getsource"))
}
