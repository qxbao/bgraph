package js

import (
	"slices"

	"github.com/qxbao/bgraph/internal/model"
)

type clauseTok struct {
	punct byte   // '{', '}', ',', '*', or 0 for word
	word  string // identifier text when punct == 0
}

func (s *scanner) startClause(stmt uint8) {
	s.clauseActive = true
	s.clauseKind = stmt
	s.clauseBad = false
	s.clauseToks = s.clauseToks[:0]
}

func (s *scanner) resetClause() {
	s.clauseActive = false
	s.clauseKind = 0
	s.clauseBad = false
	s.clauseToks = s.clauseToks[:0]
}

func (s *scanner) recordClauseTok(c, ch uint8) {
	if !s.clauseActive {
		return
	}
	switch c {
	case tWord:
		s.clauseToks = append(s.clauseToks, clauseTok{word: string(s.lastWord)})
	case tPunct:
		if ch == '{' || ch == '}' || ch == ',' || ch == '*' {
			s.clauseToks = append(s.clauseToks, clauseTok{punct: ch})
		} else {
			s.clauseBad = true
		}
	case tStr:
		if !s.recStr {
			// ES2022 string module export name (`export { 'a-b' as ab } from '...'`): fail closed.
			s.clauseBad = true
		}
	default:
		s.clauseBad = true
	}
}

func (s *scanner) trackBarrel(c, ch, w uint8, dot bool) {
	if !s.barrelOK {
		return
	}
	if s.recStr {
		return
	}
	if s.inBarrelExport {
		if s.stmt != 2 {
			// Active export statement turned out not to be `export [type] { ... } from '...'`.
			s.barrelOK = false
			s.inBarrelExport = false
		}
		return
	}
	// Outside an export statement, the only allowed top-level tokens in a pure barrel are `;` or `export`.
	if len(s.stack) == 0 {
		if c == tPunct && ch == ';' {
			return
		}
		if c == tWord && !dot && w == wExport {
			s.inBarrelExport = true
			return
		}
	}
	s.barrelOK = false
}

func (s *scanner) finishClause(spec string, kind model.ImportKind, line int, ok bool) {
	defer s.resetClause()

	stmtTypeOnly := kind == model.ImportTypeOnly
	wasBarrelExport := s.inBarrelExport
	s.inBarrelExport = false

	if !ok || s.clauseBad || !s.clauseActive {
		s.bindings = append(s.bindings, model.JSImportBinding{
			Spec:     spec,
			TypeOnly: stmtTypeOnly,
			Opaque:   true,
			Line:     line,
		})
		if wasBarrelExport {
			s.barrelOK = false
		}
		return
	}

	switch s.clauseKind {
	case 1: // import
		bd := parseImportClause(s.clauseToks, spec, stmtTypeOnly, line)
		s.bindings = append(s.bindings, bd)
		s.barrelOK = false
	case 2: // export ... from
		bd, reExports, pure := parseExportClause(s.clauseToks, spec, stmtTypeOnly, line)
		s.bindings = append(s.bindings, bd)
		if wasBarrelExport && s.barrelOK {
			if pure && len(reExports) > 0 {
				s.reExports = append(s.reExports, reExports...)
			} else {
				s.barrelOK = false
			}
		}
	default:
		s.barrelOK = false
	}
}

func (s *scanner) finalizeJS(imports []model.ImportRef) *model.JSScan {
	if s.reason != "" {
		return nil
	}
	pure := s.barrelOK && !s.inBarrelExport && !s.hasTripleSlash && len(s.reExports) > 0
	if pure {
		for _, im := range imports {
			if im.Dynamic || (im.Kind != model.ImportReExport && im.Kind != model.ImportTypeOnly) {
				pure = false
				break
			}
		}
	}
	if !pure {
		s.reExports = nil
	}
	// Record explicit opaque bindings for any non-static literal import (require/dynamic import/mock/URL/reference)
	// so co-located statements on the same line as a static named import always fail closed.
	for _, im := range imports {
		if im.Dynamic || im.Spec == "" {
			continue
		}
		switch im.Kind {
		case model.ImportStatic, model.ImportTypeOnly, model.ImportReExport, model.ImportGlob:
			continue
		default:
			s.bindings = append(s.bindings, model.JSImportBinding{
				Spec:   im.Spec,
				Opaque: true,
				Line:   im.Line,
			})
		}
	}
	if !pure && len(s.bindings) == 0 {
		return nil
	}
	return &model.JSScan{
		PureBarrel: pure,
		ReExports:  s.reExports,
		Bindings:   s.bindings,
	}
}

func parseImportClause(toks []clauseTok, spec string, stmtTypeOnly bool, line int) model.JSImportBinding {
	opaque := model.JSImportBinding{Spec: spec, TypeOnly: stmtTypeOnly, Opaque: true, Line: line}
	// Side-effect import: `import './x'`
	if len(toks) == 0 {
		return opaque
	}
	// Must end with `from`
	last := toks[len(toks)-1]
	if last.punct != 0 || last.word != "from" {
		return opaque
	}
	body := toks[:len(toks)-1]
	if stmtTypeOnly {
		if len(body) == 0 || body[0].punct != 0 || body[0].word != "type" {
			return opaque
		}
		body = body[1:]
	}
	if len(body) == 0 {
		return opaque
	}

	var names []string
	// Case 1: `import * as ns from '...'`
	if body[0].punct == '*' {
		return opaque
	}
	// Case 2: `import { ... } from '...'`
	if body[0].punct == '{' {
		if body[len(body)-1].punct != '}' {
			return opaque
		}
		items, ok := parseBraceSpecifiers(body[1 : len(body)-1])
		if !ok || len(items) == 0 {
			// Empty `import {} from '...'` is a side-effect-only import: keep opaque.
			return opaque
		}
		for _, it := range items {
			names = appendUnique(names, it.orig)
		}
		return model.JSImportBinding{Spec: spec, Names: names, TypeOnly: stmtTypeOnly, Line: line}
	}
	// Case 3: default import (optionally followed by `, { ... }` or `, * as ns`)
	if body[0].punct != 0 {
		return opaque
	}
	names = append(names, "default")
	rest := body[1:]
	if len(rest) == 0 {
		return model.JSImportBinding{Spec: spec, Names: names, TypeOnly: stmtTypeOnly, Line: line}
	}
	if rest[0].punct != ',' || len(rest) < 2 {
		return opaque
	}
	rest = rest[1:]
	if rest[0].punct == '*' {
		return opaque
	}
	if rest[0].punct != '{' || rest[len(rest)-1].punct != '}' {
		return opaque
	}
	items, ok := parseBraceSpecifiers(rest[1 : len(rest)-1])
	if !ok {
		return opaque
	}
	for _, it := range items {
		names = appendUnique(names, it.orig)
	}
	return model.JSImportBinding{Spec: spec, Names: names, TypeOnly: stmtTypeOnly, Line: line}
}

func parseExportClause(toks []clauseTok, spec string, stmtTypeOnly bool, line int) (model.JSImportBinding, []model.JSReExport, bool) {
	opaque := model.JSImportBinding{Spec: spec, TypeOnly: stmtTypeOnly, Opaque: true, Line: line}
	if len(toks) == 0 {
		return opaque, nil, false
	}
	last := toks[len(toks)-1]
	if last.punct != 0 || last.word != "from" {
		return opaque, nil, false
	}
	body := toks[:len(toks)-1]
	if stmtTypeOnly {
		if len(body) == 0 || body[0].punct != 0 || body[0].word != "type" {
			return opaque, nil, false
		}
		body = body[1:]
	}
	if len(body) == 0 {
		return opaque, nil, false
	}
	// `export * from '...'` or `export * as ns from '...'` -> opaque and NOT a pure barrel.
	if body[0].punct == '*' {
		return opaque, nil, false
	}
	if body[0].punct != '{' || body[len(body)-1].punct != '}' {
		return opaque, nil, false
	}
	items, ok := parseBraceSpecifiers(body[1 : len(body)-1])
	if !ok || len(items) == 0 {
		// `export {} from '...'` executes target for side effects without exporting names.
		return opaque, nil, false
	}
	var names []string
	reExports := make([]model.JSReExport, 0, len(items))
	for _, it := range items {
		names = appendUnique(names, it.orig)
		reExports = append(reExports, model.JSReExport{
			Exported: it.alias,
			Local:    it.orig,
			Spec:     spec,
			TypeOnly: stmtTypeOnly || it.typeOnly,
			Line:     line,
		})
	}
	bd := model.JSImportBinding{Spec: spec, Names: names, TypeOnly: stmtTypeOnly, Line: line}
	return bd, reExports, true
}

type braceSpec struct {
	orig     string
	alias    string
	typeOnly bool
}

// parseBraceSpecifiers parses comma-separated `[type] <ident> [as <ident>]` items inside `{ ... }`.
func parseBraceSpecifiers(toks []clauseTok) ([]braceSpec, bool) {
	if len(toks) == 0 {
		return nil, true
	}
	var out []braceSpec
	start := 0
	for start < len(toks) {
		end := start
		for end < len(toks) && toks[end].punct != ',' {
			if toks[end].punct != 0 {
				return nil, false // nested braces or unexpected punctuation
			}
			end++
		}
		seg := toks[start:end]
		if len(seg) == 0 {
			// Allow trailing comma only when at the end of the list.
			if end == len(toks) {
				break
			}
			return nil, false
		}
		sp, ok := parseOneSpecifier(seg)
		if !ok {
			return nil, false
		}
		out = append(out, sp)
		start = end + 1
	}
	return out, true
}

func parseOneSpecifier(seg []clauseTok) (braceSpec, bool) {
	switch len(seg) {
	case 1:
		// `{ Foo }` or `{ type }`
		return braceSpec{orig: seg[0].word, alias: seg[0].word}, true
	case 2:
		// `{ type Foo }`
		if seg[0].word != "type" {
			return braceSpec{}, false
		}
		return braceSpec{orig: seg[1].word, alias: seg[1].word, typeOnly: true}, true
	case 3:
		// `{ Foo as Bar }` or `{ type as T }` or `{ default as Foo }`
		if seg[1].word != "as" {
			return braceSpec{}, false
		}
		return braceSpec{orig: seg[0].word, alias: seg[2].word}, true
	case 4:
		// `{ type Foo as Bar }`
		if seg[0].word != "type" || seg[2].word != "as" {
			return braceSpec{}, false
		}
		return braceSpec{orig: seg[1].word, alias: seg[3].word, typeOnly: true}, true
	default:
		return braceSpec{}, false
	}
}

func appendUnique(dst []string, s string) []string {
	if slices.Contains(dst, s) {
		return dst
	}
	return append(dst, s)
}
