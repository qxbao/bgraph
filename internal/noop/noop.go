// Package noop provides a pure-Go fail-closed semantic no-op diff filter.
//
// Given a modified source file's base and head contents, IsNoop returns true only when
// both versions lex cleanly to an identical non-comment token stream, no language-specific
// semantic comment (build directives, embeds, doc tests, annotations, JS function-body
// comments for Function.prototype.toString(), etc.) changed, and—unless IgnoreLineShifts is
// explicitly opted into—every token stays on the exact same line number.
//
// Any unsupported extension, binary/invalid-UTF-8 content, oversized file, or lexical
// uncertainty fails closed (returns false).
package noop

import (
	"bytes"
	"path"
	"strings"
	"unicode/utf8"
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

const maxFileSize = 4 << 20 // 4 MiB cap; larger files fail closed immediately.

// Options configures IsNoop. Zero value is the strictest fail-closed default.
type Options struct {
	// IgnoreLineShifts allows comment/formatting-only diffs that shift token line numbers.
	// Disabled by default to protect runtime.Caller, Rust line!(), and Error.stack assertions.
	IgnoreLineShifts bool
}

type lang uint8

const (
	langNone lang = iota
	langGo
	langRust
	langPython
	langJS
	langJSX
	langJava
	langKotlin
	langCSharp
	langDart
	langPHP
	langRuby
	langCPP
	langSwift
	langZig
)

// Token kinds emitted by language tokenizers.
const (
	tkOther uint8 = iota
	tkWord
	tkNum
	tkStr
	tkPunct
	tkComment // semantic/preserved comment emitted verbatim
	tkIndent
	tkDedent
	tkNewline
	tkPreproc // preprocessor / raw outside-tag / __END__ segment
	tkJSXText
)

type tok struct {
	kind     uint8
	line     int
	nlBefore bool
	text     string
}

// Supported reports whether filePath has an extension supported by IsNoop (O(1), zero alloc).
func Supported(filePath string) bool {
	return langFor(filePath) != langNone
}

func langFor(filePath string) lang {
	ext := lowerExt(filePath)
	switch ext {
	case ".go":
		return langGo
	case ".rs":
		return langRust
	case ".py", ".pyi":
		return langPython
	case ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts":
		return langJS
	case ".jsx", ".tsx":
		return langJSX
	case ".java":
		return langJava
	case ".kt", ".kts":
		return langKotlin
	case ".cs":
		return langCSharp
	case ".dart":
		return langDart
	case ".php":
		return langPHP
	case ".rb":
		return langRuby
	case ".c", ".h", ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx":
		return langCPP
	case ".swift":
		return langSwift
	case ".zig":
		return langZig
	default:
		return langNone
	}
}

func lowerExt(p string) string {
	ext := path.Ext(p)
	if len(ext) == 0 || len(ext) > 8 {
		return ""
	}
	var buf [8]byte
	for i := 0; i < len(ext); i++ {
		c := ext[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return string(buf[:len(ext)])
}

func (l lang) asiSensitive() bool {
	switch l {
	case langJS, langJSX, langKotlin, langSwift, langRuby, langPython:
		return true
	default:
		return false
	}
}

// IsNoop reports whether the change from base to head on filePath is a provable semantic no-op
// (comments and/or non-semantic whitespace formatting only). Fails closed on any uncertainty.
func IsNoop(filePath string, base, head []byte, opt Options) (bool, string) {
	l := langFor(filePath)
	if l == langNone {
		return false, ""
	}
	if len(base) > maxFileSize || len(head) > maxFileSize {
		return false, ""
	}
	if bytes.Equal(base, head) {
		return true, "identical bytes"
	}
	if bytes.IndexByte(base, 0) >= 0 || bytes.IndexByte(head, 0) >= 0 {
		return false, ""
	}
	if !utf8.Valid(base) || !utf8.Valid(head) {
		return false, ""
	}
	if bytes.HasPrefix(base, utf8BOM) != bytes.HasPrefix(head, utf8BOM) {
		return false, ""
	}

	bt, ok := tokenize(l, filePath, base)
	if !ok {
		return false, ""
	}
	ht, ok := tokenize(l, filePath, head)
	if !ok {
		return false, ""
	}
	if len(bt) != len(ht) {
		return false, ""
	}
	asi := l.asiSensitive()
	for i := range bt {
		a, b := bt[i], ht[i]
		if a.kind != b.kind || a.text != b.text {
			return false, ""
		}
		if !opt.IgnoreLineShifts {
			if a.line != b.line {
				return false, ""
			}
		} else if asi && i > 0 && a.nlBefore != b.nlBefore {
			return false, ""
		}
	}
	if opt.IgnoreLineShifts {
		return true, "comments/formatting only (ignore_line_shifts)"
	}
	return true, "comments/formatting only"
}

func tokenize(l lang, filePath string, src []byte) ([]tok, bool) {
	switch l {
	case langGo:
		return lexGo(filePath, src)
	case langRust:
		return lexRust(src)
	case langPython:
		return lexPython(src)
	case langJS:
		return lexJS(src, false)
	case langJSX:
		return lexJS(src, true)
	case langJava:
		return lexJava(src)
	case langKotlin:
		return lexKotlin(src)
	case langCSharp:
		return lexCSharp(src)
	case langDart:
		return lexDart(src)
	case langPHP:
		return lexPHP(src)
	case langRuby:
		return lexRuby(src)
	case langCPP:
		return lexCPP(src)
	case langSwift:
		return lexSwift(src)
	case langZig:
		return lexZig(src)
	default:
		return nil, false
	}
}

func stripBOM(src []byte) []byte {
	return bytes.TrimPrefix(src, utf8BOM)
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), sub)
}

func isASCIIIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c >= 0x80
}

func isASCIIIdentPart(c byte) bool {
	return isASCIIIdentStart(c) || (c >= '0' && c <= '9')
}
