package elixirdyn

import (
	"fmt"
	"slices"
	"strings"

	exscan "github.com/qxbao/bgraph/internal/scan/elixir"
)

// Span is the 1-based inclusive line span [From, To] of one def/defp function clause at the base version.
type Span struct {
	From int
	To   int
	What string // e.g. "def add" or "defp helper"
}

type parsedDef struct {
	kind       string // "def" or "defp"
	name       string
	from       int // 1-based def line
	to         int // 1-based end line
	bodyStart  int // token index (inclusive) of body start
	bodyEnd    int // token index (exclusive) of body end
	bodyLine0  int // 1-based first line inside body
	bodyLine1  int // 1-based last line inside body
	inline     bool
	bodyTokens []skelTok
}

type skelTok struct {
	kind exscan.TokenKind
	text string
}

type parsedFile struct {
	defs     []parsedDef
	skeleton []skelTok
}

// BodyGuard checks whether the edit from baseSrc to headSrc of Elixir source file path is strictly
// inside def/defp function bodies (outside macros, @attrs, protocols, structs, signatures, guards,
// compile hooks, and unobserved I/O). Returns the base Spans of changed def/defp clauses, whether line
// numbers shifted, the first shifted base line (1-based), and "" when accepted (else the refusal reason).
func BodyGuard(filePath string, baseSrc, headSrc []byte) (spans []Span, shift bool, first int, why string) {
	if ioReasons := auditElixirSource(filePath, headSrc); len(ioReasons) > 0 {
		return nil, false, 0, ioReasons[0]
	}
	bf, bwhy := parseElixirStructure(baseSrc)
	if bwhy != "" {
		return nil, false, 0, filePath + " (base): " + bwhy
	}
	hf, hwhy := parseElixirStructure(headSrc)
	if hwhy != "" {
		return nil, false, 0, filePath + " (head): " + hwhy
	}
	if len(bf.defs) != len(hf.defs) || !slices.Equal(bf.skeleton, hf.skeleton) {
		return nil, false, 0, filePath + ": change touches code outside def/defp bodies (module structure, @attr, struct, signature, guard, or clause list)"
	}

	baseLines := splitLines(baseSrc)
	headLines := splitLines(headSrc)
	hunks, exact := diffHunks(baseLines, headLines)
	if !exact {
		return nil, false, 0, filePath + ": diff is too large to judge line shifts accurately"
	}
	for _, h := range hunks {
		if h.b1-h.b0 != h.h1-h.h0 {
			line := h.b0 + 1
			if !shift || line < first {
				shift = true
				first = line
			}
		}
	}

	changedIdx := map[int]bool{}
	for i := range bf.defs {
		if !slices.Equal(bf.defs[i].bodyTokens, hf.defs[i].bodyTokens) {
			changedIdx[i] = true
		}
	}
	// Fail-closed: if any hunk modifies non-comment/non-blank lines, verify it corresponds to a def/defp body.
	for _, h := range hunks {
		bStart := h.b0 + 1
		bEnd := h.b1
		if bEnd < bStart {
			bEnd = bStart
		}
		covered := false
		for i, d := range bf.defs {
			if bStart >= d.bodyLine0 && bEnd <= d.bodyLine1 {
				covered = true
				if !slices.Equal(bf.defs[i].bodyTokens, hf.defs[i].bodyTokens) {
					changedIdx[i] = true
				}
				break
			}
		}
		if !covered {
			// Check whether the hunk outside def/defp bodies only touches comments or whitespace.
			if !onlyCommentsOrWhitespace(baseLines, h.b0, h.b1) || !onlyCommentsOrWhitespace(headLines, h.h0, h.h1) {
				return nil, false, 0, fmt.Sprintf("%s:%d: change outside def/defp bodies", filePath, bStart)
			}
		}
	}

	for i, d := range bf.defs {
		if changedIdx[i] {
			spans = append(spans, Span{From: d.from, To: d.to, What: d.kind + " " + d.name})
		}
	}
	return spans, shift, first, ""
}

// parseElixirStructure lexes src, refuses files with compile-time metaprogramming/macros/protocols,
// extracts every def/defp body span, and builds the non-body token skeleton.
func parseElixirStructure(src []byte) (parsedFile, string) {
	lx := exscan.Lex(src)
	if lx.Uncertain {
		return parsedFile{}, "uncertain lex: " + lx.UncertainReason
	}
	toks := lx.Tokens
	if why := checkForbiddenConstructs(toks); why != "" {
		return parsedFile{}, why
	}

	// Find all def/defp bodies.
	var defs []parsedDef
	bodyMask := make([]bool, len(toks))
	blockDepth := 0
	for i := 0; i < len(toks); i++ {
		tk := toks[i]
		if tk.Kind == exscan.Word && !isDottedOrKey(toks, i) {
			switch tk.Text {
			case "def", "defp":
				if i+1 >= len(toks) || toks[i+1].Kind != exscan.Word {
					return parsedFile{}, fmt.Sprintf("line %d: non-identifier %s declaration", tk.Line, tk.Text)
				}
				fnName := toks[i+1].Text
				// Check for single-line `, do: expr` vs block `do ... end` vs bodyless head.
				doColonIdx := findInlineDoColon(toks, i+2)
				if doColonIdx >= 0 {
					endIdx, ok, why := findInlineBodyEnd(toks, doColonIdx+2)
					if !ok {
						return parsedFile{}, fmt.Sprintf("line %d: %s %s: %s", tk.Line, tk.Text, fnName, why)
					}
					if why := checkBodyTokens(toks[doColonIdx+2 : endIdx]); why != "" {
						return parsedFile{}, fmt.Sprintf("line %d: %s %s: %s", tk.Line, tk.Text, fnName, why)
					}
					endLine := tk.Line
					if endIdx > doColonIdx+2 {
						endLine = toks[endIdx-1].Line
					}
					d := parsedDef{
						kind:       tk.Text,
						name:       fnName,
						from:       tk.Line,
						to:         endLine,
						bodyStart:  doColonIdx + 2,
						bodyEnd:    endIdx,
						bodyLine0:  tk.Line,
						bodyLine1:  endLine,
						inline:     true,
						bodyTokens: nonNewlineTokens(toks[doColonIdx+2 : endIdx]),
					}
					defs = append(defs, d)
					for k := d.bodyStart; k < d.bodyEnd; k++ {
						bodyMask[k] = true
					}
					i = endIdx - 1
					continue
				}
				doIdx := findBlockDo(toks, i+2)
				if doIdx >= 0 {
					endIdx := findMatchingEnd(toks, doIdx+1)
					if endIdx >= len(toks) {
						return parsedFile{}, fmt.Sprintf("line %d: unmatched end for %s %s", tk.Line, tk.Text, fnName)
					}
					if why := checkBodyTokens(toks[doIdx+1 : endIdx]); why != "" {
						return parsedFile{}, fmt.Sprintf("line %d: %s %s: %s", tk.Line, tk.Text, fnName, why)
					}
					d := parsedDef{
						kind:       tk.Text,
						name:       fnName,
						from:       tk.Line,
						to:         toks[endIdx].Line,
						bodyStart:  doIdx + 1,
						bodyEnd:    endIdx,
						bodyLine0:  toks[doIdx].Line,
						bodyLine1:  toks[endIdx].Line,
						inline:     false,
						bodyTokens: nonNewlineTokens(toks[doIdx+1 : endIdx]),
					}
					defs = append(defs, d)
					for k := d.bodyStart; k < d.bodyEnd; k++ {
						bodyMask[k] = true
					}
					i = endIdx
					continue
				}
			case "do", "fn":
				blockDepth++
			case "end":
				blockDepth--
				if blockDepth < 0 {
					return parsedFile{}, fmt.Sprintf("line %d: unexpected end", tk.Line)
				}
			}
		}
	}
	if blockDepth != 0 {
		return parsedFile{}, "unbalanced do/end blocks"
	}

	// Build skeleton: every non-newline token outside def/defp bodies, with one placeholder per body.
	var skel []skelTok
	inBody := false
	for i, tk := range toks {
		if bodyMask[i] {
			if !inBody {
				skel = append(skel, skelTok{kind: exscan.Punct, text: "<BODY>"})
				inBody = true
			}
			continue
		}
		inBody = false
		if tk.Kind == exscan.Newline {
			continue
		}
		skel = append(skel, skelTok{kind: tk.Kind, text: tk.Text})
	}
	return parsedFile{defs: defs, skeleton: skel}, ""
}

// checkForbiddenConstructs refuses files containing macros, metaprogramming, protocols, or compile hooks
// whose compile-time expansion can alter callers without leaving runtime coverage traces.
func checkForbiddenConstructs(toks []exscan.Token) string {
	for i, tk := range toks {
		if tk.Kind == exscan.Attr {
			switch tk.Decoded {
			case "before_compile", "after_compile", "on_definition", "compile", "external_resource", "on_load":
				return fmt.Sprintf("line %d: compile hook or external resource @%s refuses narrowing", tk.Line, tk.Decoded)
			}
			continue
		}
		if tk.Kind == exscan.Word && !isDottedOrKey(toks, i) {
			switch tk.Text {
			case "defmacro", "defmacrop", "defguard", "defguardp", "quote", "unquote", "unquote_splicing":
				return fmt.Sprintf("line %d: macro or quote construct %q refuses narrowing", tk.Line, tk.Text)
			case "__using__", "__before_compile__", "__after_compile__", "__on_definition__", "__struct__":
				return fmt.Sprintf("line %d: compile callback %q refuses narrowing", tk.Line, tk.Text)
			case "defprotocol", "defimpl":
				return fmt.Sprintf("line %d: protocol construct %q refuses narrowing", tk.Line, tk.Text)
			case "defoverridable", "defdelegate":
				return fmt.Sprintf("line %d: metaprogramming construct %q refuses narrowing", tk.Line, tk.Text)
			}
		}
	}
	return ""
}

// checkBodyTokens refuses nested def/defp/defmodule/defstruct/etc. inside a def/defp body.
func checkBodyTokens(body []exscan.Token) string {
	for i, tk := range body {
		if tk.Kind == exscan.Word && !isDottedOrKey(body, i) {
			switch tk.Text {
			case "def", "defp", "defmodule", "defstruct", "defexception", "defmacro", "defmacrop", "defprotocol", "defimpl":
				return fmt.Sprintf("nested %s inside function body", tk.Text)
			}
		}
	}
	return ""
}

func isDottedOrKey(toks []exscan.Token, i int) bool {
	if i > 0 && toks[i-1].Kind == exscan.Punct && (toks[i-1].Text == "." || toks[i-1].Text == "%") {
		return true
	}
	if i+1 < len(toks) && toks[i+1].Kind == exscan.Punct && toks[i+1].Text == ":" {
		return true
	}
	return false
}

func findInlineDoColon(toks []exscan.Token, from int) int {
	depth := 0
	for i := from; i < len(toks); i++ {
		tk := toks[i]
		if tk.Kind == exscan.Punct {
			switch tk.Text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				if depth > 0 {
					depth--
				}
			}
			continue
		}
		if tk.Kind == exscan.Newline {
			if depth > 0 || (i > from && toks[i-1].Kind == exscan.Punct && toks[i-1].Text == ",") {
				continue
			}
			return -1
		}
		if depth == 0 && tk.Kind == exscan.Word && tk.Text == "do" && i+1 < len(toks) && toks[i+1].Kind == exscan.Punct && toks[i+1].Text == ":" {
			return i
		}
	}
	return -1
}

func findInlineBodyEnd(toks []exscan.Token, start int) (int, bool, string) {
	depth := 0
	for i := start; i < len(toks); i++ {
		tk := toks[i]
		if tk.Kind == exscan.Punct {
			switch tk.Text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				if depth == 0 {
					return i, true, ""
				}
				depth--
			case ";":
				if depth == 0 {
					return i, true, ""
				}
			}
			continue
		}
		if tk.Kind == exscan.Word && !isDottedOrKey(toks, i) {
			if tk.Text == "do" || tk.Text == "fn" {
				return i, false, "block expression inside single-line do: body"
			}
			if tk.Text == "end" && depth == 0 {
				return i, true, ""
			}
		}
		// Reject secondary keyword clauses on single-line def (e.g. `, rescue: ...`).
		if depth == 0 && tk.Kind == exscan.Word && i+1 < len(toks) && toks[i+1].Kind == exscan.Punct && toks[i+1].Text == ":" {
			switch tk.Text {
			case "rescue", "catch", "after", "else":
				return i, false, "keyword clause " + tk.Text + ": inside single-line def"
			}
		}
		if depth == 0 && tk.Kind == exscan.Newline {
			return i, true, ""
		}
	}
	return len(toks), true, ""
}

func findBlockDo(toks []exscan.Token, from int) int {
	depth := 0
	for i := from; i < len(toks); i++ {
		tk := toks[i]
		if tk.Kind == exscan.Punct {
			switch tk.Text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				if depth > 0 {
					depth--
				}
			}
			continue
		}
		if tk.Kind == exscan.Newline {
			if depth > 0 || (i > from && toks[i-1].Kind == exscan.Punct && toks[i-1].Text == ",") {
				continue
			}
			return -1
		}
		if depth == 0 && tk.Kind == exscan.Word && tk.Text == "do" {
			if i+1 >= len(toks) || toks[i+1].Text != ":" {
				return i
			}
			return -1
		}
	}
	return -1
}

func findMatchingEnd(toks []exscan.Token, from int) int {
	depth := 1
	for i := from; i < len(toks); i++ {
		if toks[i].Kind != exscan.Word || isDottedOrKey(toks, i) {
			continue
		}
		switch toks[i].Text {
		case "fn", "do":
			depth++
		case "end":
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(toks)
}

func nonNewlineTokens(toks []exscan.Token) []skelTok {
	out := make([]skelTok, 0, len(toks))
	for _, tk := range toks {
		if tk.Kind == exscan.Newline {
			continue
		}
		out = append(out, skelTok{kind: tk.Kind, text: tk.Text})
	}
	return out
}

func splitLines(src []byte) []string {
	s := strings.ReplaceAll(string(src), "\r\n", "\n")
	return strings.Split(s, "\n")
}

func onlyCommentsOrWhitespace(lines []string, from, to int) bool {
	for i := from; i < to && i < len(lines); i++ {
		tr := strings.TrimSpace(lines[i])
		if tr != "" && !strings.HasPrefix(tr, "#") {
			return false
		}
	}
	return true
}
