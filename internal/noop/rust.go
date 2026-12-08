package noop

import (
	"unicode/utf8"
)

// lexRust tokenizes Rust source with strict preservation of ALL doc comments:
//   - Outer line doc comments: ///...
//   - Inner line doc comments: //!...
//   - Outer block doc comments: /**...*/ (non-empty)
//   - Inner block doc comments: /*! ... */
//
// Supports nested block comments, raw/byte/C strings (r#"..."#, br#"..."#, cr#"..."#),
// raw identifiers (r#ident), char literals vs lifetimes ('a vs 'x'), and fails closed on
// any unterminated literal or block comment.
func lexRust(src []byte) ([]tok, bool) {
	src = stripBOM(src)
	n := len(src)
	i := 0
	line := 1
	var out []tok

	// Preserve line-1 shebang (#!...) except Rust inner attribute #![...].
	if n >= 2 && src[0] == '#' && src[1] == '!' && !(n >= 3 && src[2] == '[') {
		j := 2
		for j < n && src[j] != '\n' {
			j++
		}
		out = append(out, tok{kind: tkComment, line: 1, text: string(src[:j])})
		i = j
	}

	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}
		if c == '\n' {
			line++
			i++
			continue
		}

		// Comments: // and /* (nested)
		if c == '/' && i+1 < n {
			if src[i+1] == '/' {
				start := i
				startLine := line
				i += 2
				for i < n && src[i] != '\n' {
					i++
				}
				lit := string(src[start:i])
				// Preserve all /// and //! doc comments (strict: even //// is preserved conservatively).
				if len(lit) >= 3 && (lit[2] == '/' || lit[2] == '!') {
					out = append(out, tok{kind: tkComment, line: startLine, text: lit})
				}
				continue
			}
			if src[i+1] == '*' {
				start := i
				startLine := line
				depth := 1
				i += 2
				for i < n && depth > 0 {
					if src[i] == '\n' {
						line++
						i++
					} else if src[i] == '/' && i+1 < n && src[i+1] == '*' {
						depth++
						i += 2
					} else if src[i] == '*' && i+1 < n && src[i+1] == '/' {
						depth--
						i += 2
					} else {
						i++
					}
				}
				if depth != 0 {
					return nil, false
				}
				lit := string(src[start:i])
				// Preserve all /**...*/ (excluding empty /**/) and /*! ... */ doc comments.
				if len(lit) > 4 && (lit[2] == '*' || lit[2] == '!') {
					out = append(out, tok{kind: tkComment, line: startLine, text: lit})
				}
				continue
			}
		}

		// Raw strings: r"...", r#"..."#, br"...", br#"..."#, cr"...", cr#"..."#
		if c == 'r' || c == 'b' || c == 'c' {
			if end, ok, matched := scanRustRawOrPrefixedString(src, i, &line); matched {
				if !ok {
					return nil, false
				}
				out = append(out, tok{kind: tkStr, line: lineOfStart(src, i, end, line), text: string(src[i:end])})
				i = end
				continue
			}
			// Byte char literal b'...'
			if c == 'b' && i+1 < n && src[i+1] == '\'' {
				start := i
				end, ok := scanRustChar(src, i+1)
				if !ok {
					return nil, false
				}
				out = append(out, tok{kind: tkStr, line: line, text: string(src[start:end])})
				i = end
				continue
			}
			// Raw identifier r#ident (not raw string, already checked above)
			if c == 'r' && i+2 < n && src[i+1] == '#' && isASCIIIdentStart(src[i+2]) {
				j := i + 3
				for j < n && isASCIIIdentPart(src[j]) {
					j++
				}
				out = append(out, tok{kind: tkWord, line: line, text: string(src[i:j])})
				i = j
				continue
			}
		}

		// Regular string literal "..."
		if c == '"' {
			startLine := line
			end, ok := scanRustString(src, i, &line)
			if !ok {
				return nil, false
			}
			out = append(out, tok{kind: tkStr, line: startLine, text: string(src[i:end])})
			i = end
			continue
		}

		// Char literal vs lifetime ('a / 'static / '_)
		if c == '\'' {
			if end, isChar, ok := scanRustCharOrLifetime(src, i); ok {
				if isChar {
					out = append(out, tok{kind: tkStr, line: line, text: string(src[i:end])})
				} else {
					out = append(out, tok{kind: tkWord, line: line, text: string(src[i:end])})
				}
				i = end
				continue
			}
			return nil, false
		}

		// Identifiers / keywords
		if isASCIIIdentStart(c) {
			j := i + 1
			for j < n && isASCIIIdentPart(src[j]) {
				j++
			}
			out = append(out, tok{kind: tkWord, line: line, text: string(src[i:j])})
			i = j
			continue
		}

		// Numbers
		if c >= '0' && c <= '9' {
			j := i + 1
			for j < n && (isASCIIIdentPart(src[j]) || src[j] == '.' || ((src[j] == '+' || src[j] == '-') && (src[j-1] == 'e' || src[j-1] == 'E'))) {
				// Avoid consuming '..' range operator as part of number
				if src[j] == '.' && j+1 < n && src[j+1] == '.' {
					break
				}
				// Avoid consuming method call like 1.abs()
				if src[j] == '.' && j+1 < n && isASCIIIdentStart(src[j+1]) {
					break
				}
				j++
			}
			out = append(out, tok{kind: tkNum, line: line, text: string(src[i:j])})
			i = j
			continue
		}

		// Punctuation (emit single byte to stay exact and preserve multi-char sequences identically)
		out = append(out, tok{kind: tkPunct, line: line, text: string(src[i : i+1])})
		i++
	}
	return out, true
}

func lineOfStart(src []byte, start, end, endLine int) int {
	nl := 0
	for k := start; k < end; k++ {
		if src[k] == '\n' {
			nl++
		}
	}
	return endLine - nl
}

func scanRustRawOrPrefixedString(src []byte, i int, line *int) (end int, ok bool, matched bool) {
	n := len(src)
	p := i
	// Optional b or c prefix
	if src[p] == 'b' || src[p] == 'c' {
		if p+1 < n && src[p+1] == '"' {
			end, ok = scanRustString(src, p+1, line)
			return end, ok, true
		}
		if p+1 < n && src[p+1] == 'r' {
			p++
		} else {
			return 0, false, false
		}
	}
	if src[p] != 'r' {
		return 0, false, false
	}
	q := p + 1
	hashes := 0
	for q < n && src[q] == '#' {
		hashes++
		q++
	}
	if q >= n || src[q] != '"' {
		return 0, false, false
	}
	// Raw string body until '"' followed by `hashes` '#' characters
	q++
	for q < n {
		if src[q] == '\n' {
			*line++
			q++
			continue
		}
		if src[q] == '"' {
			k := 0
			for k < hashes && q+1+k < n && src[q+1+k] == '#' {
				k++
			}
			if k == hashes {
				return q + 1 + hashes, true, true
			}
		}
		q++
	}
	return 0, false, true
}

func scanRustString(src []byte, i int, line *int) (int, bool) {
	n := len(src)
	j := i + 1
	for j < n {
		c := src[j]
		if c == '\\' {
			if j+1 >= n {
				return 0, false
			}
			if src[j+1] == '\n' {
				*line++
			}
			j += 2
			continue
		}
		if c == '\n' {
			*line++
		}
		if c == '"' {
			return j + 1, true
		}
		j++
	}
	return 0, false
}

func scanRustChar(src []byte, i int) (int, bool) {
	n := len(src)
	j := i + 1
	if j >= n || src[j] == '\n' || src[j] == '\'' {
		return 0, false
	}
	if src[j] == '\\' {
		j++
		if j >= n || src[j] == '\n' {
			return 0, false
		}
		// Skip escape body until closing '\'' on the same line
		for j < n && src[j] != '\'' && src[j] != '\n' {
			j++
		}
		if j < n && src[j] == '\'' {
			return j + 1, true
		}
		return 0, false
	}
	_, sz := utf8.DecodeRune(src[j:])
	if j+sz < n && src[j+sz] == '\'' {
		return j + sz + 1, true
	}
	return 0, false
}

func scanRustCharOrLifetime(src []byte, i int) (end int, isChar bool, ok bool) {
	n := len(src)
	if i+1 >= n {
		return 0, false, false
	}
	// Escaped char literal: '\...'
	if src[i+1] == '\\' {
		end, ok := scanRustChar(src, i)
		return end, true, ok
	}
	// Single-rune char literal: 'x'
	if src[i+1] != '\'' && src[i+1] != '\n' {
		_, sz := utf8.DecodeRune(src[i+1:])
		if i+1+sz < n && src[i+1+sz] == '\'' {
			return i + 1 + sz + 1, true, true
		}
	}
	// Raw lifetime 'r#ident
	if i+3 < n && src[i+1] == 'r' && src[i+2] == '#' && isASCIIIdentStart(src[i+3]) {
		j := i + 4
		for j < n && isASCIIIdentPart(src[j]) {
			j++
		}
		return j, false, true
	}
	// Lifetime: 'ident or '_
	if isASCIIIdentStart(src[i+1]) {
		j := i + 2
		for j < n && isASCIIIdentPart(src[j]) {
			j++
		}
		return j, false, true
	}
	return 0, false, false
}
