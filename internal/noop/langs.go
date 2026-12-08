package noop

import (
	"bytes"
	"strings"
)

// lexJava tokenizes Java source, preserving:
//   - JLS §3.3 Unicode escapes (\u) inside comments (translated before lexing!)
//   - Doc/annotation comments (/** with @, //@, /*@)
//   - Text blocks ("""..."""), regular strings, char literals.
func lexJava(src []byte) ([]tok, bool) {
	return lexCLike(src, cLikeCfg{
		tripleQuote:          true,
		failUnicodeEscInComm: true,
		keepComment: func(lit string) bool {
			if strings.HasPrefix(lit, "/**") && strings.Contains(lit, "@") {
				return true
			}
			return hasPragmaOrAtComment(lit)
		},
	})
}

// lexKotlin tokenizes Kotlin source with nested block comments, raw """ strings,
// and fail-closed handling of nested quotes inside string templates (${...}).
func lexKotlin(src []byte) ([]tok, bool) {
	return lexCLike(src, cLikeCfg{
		nestedBlock:     true,
		tripleQuote:     true,
		dollarTemplate:  true,
		preserveShebang: true,
		keepComment: func(lit string) bool {
			if strings.HasPrefix(lit, "/**") && strings.Contains(lit, "@") {
				return true
			}
			return hasPragmaOrAtComment(lit) || containsFold(lit, "@file")
		},
	})
}

// lexCSharp tokenizes C# source, emitting #preprocessor lines (#if, #pragma, #line,
// #nullable, #define...) as tokens and preserving /// XML documentation comments.
func lexCSharp(src []byte) ([]tok, bool) {
	return lexCLike(src, cLikeCfg{
		csharpStrings: true,
		hashPreproc:   true,
		keepComment: func(lit string) bool {
			return strings.HasPrefix(lit, "///") || hasPragmaOrAtComment(lit)
		},
	})
}

// lexDart tokenizes Dart source with nested block comments, single/double/triple/raw strings,
// preserving // @dart= language version overrides, @pragma, and /// doc comments.
func lexDart(src []byte) ([]tok, bool) {
	return lexCLike(src, cLikeCfg{
		nestedBlock:     true,
		singleStr:       true,
		tripleQuote:     true,
		tripleSingle:    true,
		dartRawStr:      true,
		dollarTemplate:  true,
		preserveShebang: true,
		keepComment: func(lit string) bool {
			return strings.HasPrefix(lit, "///") || containsFold(lit, "@dart") || hasPragmaOrAtComment(lit)
		},
	})
}

// lexCPP tokenizes C/C++ source, emitting #preprocessor lines (with \-continuations) as tokens,
// supporting C++ R"delim(...)delim" raw strings, and failing closed on \-continued // comments.
func lexCPP(src []byte) ([]tok, bool) {
	return lexCLike(src, cLikeCfg{
		hashPreproc:     true,
		cppRawStr:       true,
		failSlashContLC: true,
		keepComment:     hasPragmaOrAtComment,
	})
}

// lexSwift tokenizes Swift source with nested block comments, multiline """ strings,
// raw #"..."# strings, and fail-closed handling of nested quotes in \(...) interpolations.
func lexSwift(src []byte) ([]tok, bool) {
	return lexCLike(src, cLikeCfg{
		nestedBlock:     true,
		tripleQuote:     true,
		swiftRawStr:     true,
		swiftInterp:     true,
		preserveShebang: true,
		keepComment:     hasPragmaOrAtComment,
	})
}

// lexZig tokenizes Zig source: // line comments only (no /* */), \\ multiline strings emitted
// verbatim, and /// / //! doc comments preserved.
func lexZig(src []byte) ([]tok, bool) {
	src = stripBOM(src)
	n := len(src)
	i := 0
	line := 1
	var out []tok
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
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			startLine := line
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			lit := strings.TrimRight(string(src[start:i]), "\r")
			if len(lit) >= 3 && (lit[2] == '/' || lit[2] == '!') {
				out = append(out, tok{kind: tkComment, line: startLine, text: lit})
			}
			continue
		}
		if c == '\\' && i+1 < n && src[i+1] == '\\' {
			// Zig multiline string literal line: preserve verbatim
			start := i
			startLine := line
			for i < n && src[i] != '\n' {
				i++
			}
			out = append(out, tok{kind: tkStr, line: startLine, text: string(src[start:i])})
			continue
		}
		if c == '"' || c == '\'' {
			start := i
			startLine := line
			i++
			for i < n && src[i] != c {
				if src[i] == '\\' {
					if i+1 >= n {
						return nil, false
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					return nil, false
				}
				i++
			}
			if i >= n {
				return nil, false
			}
			i++
			out = append(out, tok{kind: tkStr, line: startLine, text: string(src[start:i])})
			continue
		}
		if isASCIIIdentStart(c) {
			j := i + 1
			for j < n && isASCIIIdentPart(src[j]) {
				j++
			}
			out = append(out, tok{kind: tkWord, line: line, text: string(src[i:j])})
			i = j
			continue
		}
		if c >= '0' && c <= '9' {
			j := i + 1
			for j < n && (isASCIIIdentPart(src[j]) || src[j] == '.' || ((src[j] == '+' || src[j] == '-') && (src[j-1]|0x20 == 'e' || src[j-1]|0x20 == 'p'))) {
				j++
			}
			out = append(out, tok{kind: tkNum, line: line, text: string(src[i:j])})
			i = j
			continue
		}
		out = append(out, tok{kind: tkPunct, line: line, text: string(src[i : i+1])})
		i++
	}
	return out, true
}

// lexPHP tokenizes PHP source with strict preservation of:
//   - Raw HTML/text outside <?php / <?= tags (emitted verbatim as tkPreproc)
//   - PHP 8 attributes #[...] (NEVER mistaken for # line comments!)
//   - All /** ... */ docblocks (readable via Reflection::getDocComment(), PHPUnit @dataProvider/@test)
//   - Fails closed on heredoc/nowdoc (<<<).
func lexPHP(src []byte) ([]tok, bool) {
	src = stripBOM(src)
	n := len(src)
	i := 0
	line := 1
	inPHP := false
	var out []tok

	for i < n {
		if !inPHP {
			start := i
			startLine := line
			for i < n {
				if src[i] == '<' && i+1 < n && src[i+1] == '?' {
					if i+5 <= n && strings.EqualFold(string(src[i:i+5]), "<?php") &&
						(i+5 == n || src[i+5] == ' ' || src[i+5] == '\t' || src[i+5] == '\r' || src[i+5] == '\n') {
						if i > start {
							out = append(out, tok{kind: tkPreproc, line: startLine, text: string(src[start:i])})
						}
						out = append(out, tok{kind: tkPreproc, line: line, text: string(src[i : i+5])})
						i += 5
						inPHP = true
						break
					}
					if i+3 <= n && string(src[i:i+3]) == "<?=" {
						if i > start {
							out = append(out, tok{kind: tkPreproc, line: startLine, text: string(src[start:i])})
						}
						out = append(out, tok{kind: tkPreproc, line: line, text: "<?="})
						i += 3
						inPHP = true
						break
					}
					// Short open tag or XML PI: fail-closed
					return nil, false
				}
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if !inPHP && i > start {
				out = append(out, tok{kind: tkPreproc, line: startLine, text: string(src[start:i])})
			}
			continue
		}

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
		if c == '?' && i+1 < n && src[i+1] == '>' {
			out = append(out, tok{kind: tkPreproc, line: line, text: "?>"})
			i += 2
			inPHP = false
			continue
		}
		// Heredoc / nowdoc: fail-closed
		if c == '<' && i+2 < n && src[i+1] == '<' && src[i+2] == '<' {
			return nil, false
		}
		// PHP 8 attribute #[...] MUST NOT be treated as a # comment
		if c == '#' {
			if i+1 < n && src[i+1] == '[' {
				out = append(out, tok{kind: tkPunct, line: line, text: "#["})
				i += 2
				continue
			}
			start := i
			startLine := line
			i++
			for i < n && src[i] != '\n' {
				if src[i] == '?' && i+1 < n && src[i+1] == '>' {
					break // ?> terminates single-line comments in PHP!
				}
				i++
			}
			lit := strings.TrimRight(string(src[start:i]), "\r")
			if hasPragmaOrAtComment(lit) {
				out = append(out, tok{kind: tkComment, line: startLine, text: lit})
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			startLine := line
			i += 2
			for i < n && src[i] != '\n' {
				if src[i] == '?' && i+1 < n && src[i+1] == '>' {
					break
				}
				i++
			}
			lit := strings.TrimRight(string(src[start:i]), "\r")
			if hasPragmaOrAtComment(lit) {
				out = append(out, tok{kind: tkComment, line: startLine, text: lit})
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			start := i
			startLine := line
			k := bytes.Index(src[i+2:], []byte("*/"))
			if k < 0 {
				return nil, false
			}
			nlCount := bytes.Count(src[i+2:i+2+k], []byte{'\n'})
			lit := string(src[start : i+2+k+2])
			line += nlCount
			i += k + 4
			// Preserve ALL /** ... */ docblocks in PHP (Reflection::getDocComment / PHPUnit annotations).
			if (len(lit) > 4 && lit[2] == '*') || hasPragmaOrAtComment(lit) {
				out = append(out, tok{kind: tkComment, line: startLine, text: lit})
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			start := i
			startLine := line
			q := c
			i++
			for i < n && src[i] != q {
				if src[i] == '\\' {
					if i+1 >= n {
						return nil, false
					}
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					line++
				}
				// Complex {$expr} in double-quoted string may contain nested quotes: fail-closed
				if q != '\'' && src[i] == '{' && i+1 < n && src[i+1] == '$' {
					return nil, false
				}
				i++
			}
			if i >= n {
				return nil, false
			}
			i++
			out = append(out, tok{kind: tkStr, line: startLine, text: string(src[start:i])})
			continue
		}
		if isASCIIIdentStart(c) || c == '$' {
			j := i + 1
			for j < n && isASCIIIdentPart(src[j]) {
				j++
			}
			out = append(out, tok{kind: tkWord, line: line, text: string(src[i:j])})
			i = j
			continue
		}
		if c >= '0' && c <= '9' {
			j := i + 1
			for j < n && (isASCIIIdentPart(src[j]) || src[j] == '.') {
				j++
			}
			out = append(out, tok{kind: tkNum, line: line, text: string(src[i:j])})
			i = j
			continue
		}
		out = append(out, tok{kind: tkPunct, line: line, text: string(src[i : i+1])})
		i++
	}
	return out, true
}

// lexRuby tokenizes Ruby source conservatively:
//   - Preserves #! shebang and Ruby magic comments (frozen_string_literal, encoding, coding,
//     warn_indent, shareable_constant_value, typed:, rbs_inline:).
//   - Preserves __END__ and everything after it verbatim (DATA).
//   - Fails closed on ambiguous Ruby syntax (heredocs <<, % literals, =begin, / regexes, #{ interpolation).
func lexRuby(src []byte) ([]tok, bool) {
	src = stripBOM(src)
	n := len(src)
	i := 0
	line := 1
	atLineStart := true
	seenNL := false
	var out []tok

	for i < n {
		if atLineStart {
			if bytes.HasPrefix(src[i:], []byte("__END__")) &&
				(i+7 == n || src[i+7] == '\n' || (src[i+7] == '\r' && i+8 < n && src[i+8] == '\n')) {
				out = append(out, tok{kind: tkPreproc, line: line, nlBefore: seenNL, text: string(src[i:])})
				return out, true
			}
			if bytes.HasPrefix(src[i:], []byte("=begin")) &&
				(i+6 == n || src[i+6] == ' ' || src[i+6] == '\t' || src[i+6] == '\r' || src[i+6] == '\n') {
				return nil, false // embedded doc: fail-closed
			}
		}

		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}
		if c == '\n' {
			line++
			atLineStart = true
			seenNL = true
			i++
			continue
		}
		atLineStart = false

		if c == '#' {
			start := i
			startLine := line
			for i < n && src[i] != '\n' {
				i++
			}
			lit := strings.TrimRight(string(src[start:i]), "\r")
			if isRubyMagicComment(lit) {
				out = append(out, tok{kind: tkComment, line: startLine, nlBefore: seenNL, text: lit})
				seenNL = false
			}
			continue
		}

		// Ambiguous Ruby constructs: fail-closed
		if c == '/' || c == '`' || c == '?' ||
			(c == '<' && i+1 < n && src[i+1] == '<') ||
			(c == '%' && i+1 < n && isRubyPercentLit(src[i+1])) {
			return nil, false
		}

		if c == '\'' || c == '"' {
			start := i
			startLine := line
			q := c
			i++
			for i < n && src[i] != q {
				if src[i] == '\\' {
					if i+1 >= n {
						return nil, false
					}
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if q == '"' && src[i] == '#' && i+1 < n && src[i+1] == '{' {
					return nil, false // interpolation may contain nested quotes/comments
				}
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i >= n {
				return nil, false
			}
			i++
			out = append(out, tok{kind: tkStr, line: startLine, nlBefore: seenNL, text: string(src[start:i])})
			seenNL = false
			continue
		}

		if isASCIIIdentStart(c) || c == '@' || c == '$' {
			j := i + 1
			for j < n && isASCIIIdentPart(src[j]) {
				j++
			}
			// Ruby method names may end in '?' or '!'
			if j < n && (src[j] == '?' || src[j] == '!') && c != '@' && c != '$' {
				j++
			}
			out = append(out, tok{kind: tkWord, line: line, nlBefore: seenNL, text: string(src[i:j])})
			seenNL = false
			i = j
			continue
		}

		if c >= '0' && c <= '9' {
			j := i + 1
			for j < n && (isASCIIIdentPart(src[j]) || src[j] == '.') {
				j++
			}
			out = append(out, tok{kind: tkNum, line: line, nlBefore: seenNL, text: string(src[i:j])})
			seenNL = false
			i = j
			continue
		}

		out = append(out, tok{kind: tkPunct, line: line, nlBefore: seenNL, text: string(src[i : i+1])})
		seenNL = false
		i++
	}
	return out, true
}

func isRubyMagicComment(lit string) bool {
	if strings.HasPrefix(lit, "#!") {
		return true
	}
	low := strings.ToLower(lit)
	for _, kw := range []string{
		"frozen_string_literal", "encoding", "coding:", "coding=",
		"warn_indent", "shareable_constant_value", "typed:", "rbs_inline:",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func isRubyPercentLit(next byte) bool {
	switch next {
	case 'q', 'Q', 'w', 'W', 'i', 'I', 'r', 's', 'x', '(', '[', '{', '<', '|', '/', '!', ':', '"', '\'':
		return true
	}
	return false
}

func hasPragmaOrAtComment(lit string) bool {
	low := strings.ToLower(lit)
	for _, kw := range []string{"#pragma", "@pragma", "#if", "#line", "#region"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

type cLikeCfg struct {
	nestedBlock          bool
	singleStr            bool // single-quoted strings (Dart) instead of char literals
	tripleQuote          bool // """..."""
	tripleSingle         bool // '''...'''
	csharpStrings        bool // @"...", $"...", $@"...", raw """..."""
	dartRawStr           bool // r'...', r"..."
	cppRawStr            bool // R"delim(...)delim"
	swiftRawStr          bool // #"..."#
	dollarTemplate       bool // fail-closed on nested quotes inside ${...}
	swiftInterp          bool // fail-closed on nested quotes inside \(...)
	hashPreproc          bool // #... preprocessor line emitted as tkPreproc
	preserveShebang      bool
	failSlashContLC      bool // fail-closed if // comment ends with '\'
	failUnicodeEscInComm bool // fail-closed on JLS §3.3 \u escapes inside comments
	keepComment          func(lit string) bool
}

func lexCLike(src []byte, cfg cLikeCfg) ([]tok, bool) {
	src = stripBOM(src)
	n := len(src)
	i := 0
	line := 1
	atLineStart := true
	seenNL := false
	var out []tok

	if cfg.preserveShebang && n >= 2 && src[0] == '#' && src[1] == '!' {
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
			atLineStart = true
			seenNL = true
			i++
			continue
		}

		// Preprocessor directive line (C/C++, C#): preserve full logical line as a token.
		if cfg.hashPreproc && atLineStart && c == '#' {
			start := i
			startLine := line
			for i < n {
				if src[i] == '\\' && i+1 < n && src[i+1] == '\n' {
					line++
					i += 2
					continue
				}
				if src[i] == '\\' && i+2 < n && src[i+1] == '\r' && src[i+2] == '\n' {
					line++
					i += 3
					continue
				}
				if src[i] == '\n' {
					break
				}
				i++
			}
			out = append(out, tok{kind: tkPreproc, line: startLine, nlBefore: seenNL, text: strings.TrimRight(string(src[start:i]), "\r")})
			seenNL = false
			atLineStart = false
			continue
		}
		atLineStart = false

		// Line comment //
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			startLine := line
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			lit := strings.TrimRight(string(src[start:i]), "\r")
			if cfg.failSlashContLC && strings.HasSuffix(lit, `\`) {
				return nil, false
			}
			if cfg.failUnicodeEscInComm && strings.Contains(lit, `\u`) {
				return nil, false
			}
			if cfg.keepComment != nil && cfg.keepComment(lit) {
				out = append(out, tok{kind: tkComment, line: startLine, nlBefore: seenNL, text: lit})
				seenNL = false
			}
			continue
		}

		// Block comment /* ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			start := i
			startLine := line
			i += 2
			if cfg.nestedBlock {
				depth := 1
				for i < n && depth > 0 {
					if src[i] == '\n' {
						line++
						seenNL = true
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
			} else {
				k := bytes.Index(src[i:], []byte("*/"))
				if k < 0 {
					return nil, false
				}
				nlCount := bytes.Count(src[i:i+k], []byte{'\n'})
				line += nlCount
				if nlCount > 0 {
					seenNL = true
				}
				i += k + 2
			}
			lit := string(src[start:i])
			if cfg.failUnicodeEscInComm && strings.Contains(lit, `\u`) {
				return nil, false
			}
			if cfg.keepComment != nil && cfg.keepComment(lit) {
				out = append(out, tok{kind: tkComment, line: startLine, nlBefore: seenNL, text: lit})
				seenNL = false
			}
			continue
		}

		// C# special strings: @"...", $"...", $@"...", @$"...", raw """..."""
		if cfg.csharpStrings {
			if (c == '@' && i+1 < n && src[i+1] == '"') ||
				(c == '$' && i+1 < n && (src[i+1] == '"' || (src[i+1] == '@' && i+2 < n && src[i+2] == '"') || src[i+1] == '$')) ||
				(c == '@' && i+2 < n && src[i+1] == '$' && src[i+2] == '"') {
				if c == '$' || (i+1 < n && src[i+1] == '$') {
					// Interpolated C# strings ($"...", $@"...", @$"...") may contain nested quotes/expressions: fail-closed
					return nil, false
				}
				// Verbatim @"..." (doubled "" escapes)
				start := i
				startLine := line
				i += 2
				for i < n {
					if src[i] == '\n' {
						line++
						i++
						continue
					}
					if src[i] == '"' {
						if i+1 < n && src[i+1] == '"' {
							i += 2
							continue
						}
						i++
						out = append(out, tok{kind: tkStr, line: startLine, nlBefore: seenNL, text: string(src[start:i])})
						seenNL = false
						goto nextTok
					}
					i++
				}
				return nil, false
			}
			// C# raw string literal (3+ consecutive ")
			if c == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
				start := i
				startLine := line
				quotes := 0
				for i < n && src[i] == '"' {
					quotes++
					i++
				}
				for i < n {
					if src[i] == '\n' {
						line++
						i++
						continue
					}
					if src[i] == '"' {
						k := 0
						for i+k < n && src[i+k] == '"' {
							k++
						}
						if k >= quotes {
							i += quotes
							out = append(out, tok{kind: tkStr, line: startLine, nlBefore: seenNL, text: string(src[start:i])})
							seenNL = false
							goto nextTok
						}
						i += k
						continue
					}
					i++
				}
				return nil, false
			}
		}

		// C++ raw string R"delim(...)delim"
		if cfg.cppRawStr && c == 'R' && i+1 < n && src[i+1] == '"' {
			start := i
			startLine := line
			j := i + 2
			for j < n && src[j] != '(' && src[j] != '\n' && src[j] != ' ' && src[j] != ')' && src[j] != '\\' {
				j++
			}
			if j < n && src[j] == '(' {
				delim := ")" + string(src[i+2:j]) + `"`
				k := bytes.Index(src[j+1:], []byte(delim))
				if k < 0 {
					return nil, false
				}
				end := j + 1 + k + len(delim)
				line += bytes.Count(src[i:end], []byte{'\n'})
				out = append(out, tok{kind: tkStr, line: startLine, nlBefore: seenNL, text: string(src[start:end])})
				seenNL = false
				i = end
				continue
			}
		}

		// Swift raw string #"..."#
		if cfg.swiftRawStr && c == '#' {
			q := i
			hashes := 0
			for q < n && src[q] == '#' {
				hashes++
				q++
			}
			if q < n && src[q] == '"' {
				return nil, false // raw Swift strings with possible \#(...) interpolation: fail-closed
			}
		}

		// Dart raw strings r'...' / r"..." / r'''...''' / r"""..."""
		if cfg.dartRawStr && c == 'r' && i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') {
			start := i
			startLine := line
			q := src[i+1]
			triple := i+3 < n && src[i+2] == q && src[i+3] == q
			j := i + 2
			if triple {
				j = i + 4
			}
			for j < n {
				if src[j] == '\n' {
					if !triple {
						return nil, false
					}
					line++
					j++
					continue
				}
				if src[j] == q {
					if triple {
						if j+2 < n && src[j+1] == q && src[j+2] == q {
							j += 3
							out = append(out, tok{kind: tkStr, line: startLine, nlBefore: seenNL, text: string(src[start:j])})
							seenNL = false
							i = j
							goto nextTok
						}
						j++
						continue
					}
					j++
					out = append(out, tok{kind: tkStr, line: startLine, nlBefore: seenNL, text: string(src[start:j])})
					seenNL = false
					i = j
					goto nextTok
				}
				j++
			}
			return nil, false
		}

		// Triple-quoted strings """...""" or '''...'''
		if (cfg.tripleQuote && c == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"') ||
			(cfg.tripleSingle && c == '\'' && i+2 < n && src[i+1] == '\'' && src[i+2] == '\'') {
			start := i
			startLine := line
			q := c
			j := i + 3
			for j < n {
				if src[j] == '\\' && j+1 < n {
					if cfg.swiftInterp && src[j+1] == '(' {
						return nil, false
					}
					if src[j+1] == '\n' {
						line++
					}
					j += 2
					continue
				}
				if cfg.dollarTemplate && src[j] == '$' && j+1 < n && src[j+1] == '{' {
					return nil, false
				}
				if src[j] == '\n' {
					line++
					j++
					continue
				}
				if src[j] == q && j+2 < n && src[j+1] == q && src[j+2] == q {
					j += 3
					out = append(out, tok{kind: tkStr, line: startLine, nlBefore: seenNL, text: string(src[start:j])})
					seenNL = false
					i = j
					goto nextTok
				}
				j++
			}
			return nil, false
		}

		// Standard string or char literal
		if c == '"' || c == '\'' {
			start := i
			startLine := line
			q := c
			j := i + 1
			for j < n {
				if src[j] == '\\' {
					if j+1 >= n {
						return nil, false
					}
					if cfg.swiftInterp && q == '"' && src[j+1] == '(' {
						return nil, false // Swift \(...) interpolation may contain nested quotes
					}
					if src[j+1] == '\n' {
						line++
					}
					j += 2
					continue
				}
				if cfg.dollarTemplate && src[j] == '$' && j+1 < n && src[j+1] == '{' {
					return nil, false // ${...} interpolation may contain nested quotes
				}
				if src[j] == '\n' {
					return nil, false
				}
				if src[j] == q {
					j++
					out = append(out, tok{kind: tkStr, line: startLine, nlBefore: seenNL, text: string(src[start:j])})
					seenNL = false
					i = j
					goto nextTok
				}
				j++
			}
			return nil, false
		}

		// Identifiers / keywords
		if isASCIIIdentStart(c) {
			j := i + 1
			for j < n && isASCIIIdentPart(src[j]) {
				j++
			}
			out = append(out, tok{kind: tkWord, line: line, nlBefore: seenNL, text: string(src[i:j])})
			seenNL = false
			i = j
			continue
		}

		// Numbers
		if c >= '0' && c <= '9' {
			j := i + 1
			for j < n && (isASCIIIdentPart(src[j]) || src[j] == '.' || ((src[j] == '+' || src[j] == '-') && (src[j-1]|0x20 == 'e' || src[j-1]|0x20 == 'p'))) {
				j++
			}
			out = append(out, tok{kind: tkNum, line: line, nlBefore: seenNL, text: string(src[i:j])})
			seenNL = false
			i = j
			continue
		}

		out = append(out, tok{kind: tkPunct, line: line, nlBefore: seenNL, text: string(src[i : i+1])})
		seenNL = false
		i++
	nextTok:
	}
	return out, true
}
