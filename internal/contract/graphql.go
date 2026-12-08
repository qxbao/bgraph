package contract

import (
	"fmt"
)

type gqlTokKind uint8

const (
	gtName gqlTokKind = iota
	gtString
	gtNumber
	gtPunct
)

type gqlTok struct {
	kind gqlTokKind
	text string
	line int
}

// parseGraphQL parses a GraphQL SDL (.graphql/.gql) file in pure Go.
// Strips # comments and SDL description strings before semantic hashing (early cutoff).
// Extracts declared types (type, input, interface, union, enum, scalar, extend type) and Query/Mutation/Subscription fields.
func parseGraphQL(filePath string, src []byte) SpecResult {
	res := SpecResult{Path: filePath, Kind: KindGraphQL, Refs: map[string][]string{}}
	rawToks, errMsg := lexGraphQL(src)
	if errMsg != "" {
		res.ParseErr = errMsg
		return res
	}
	if errMsg := checkGraphQLBrackets(rawToks); errMsg != "" {
		res.ParseErr = errMsg
		return res
	}
	toks := stripGraphQLDescriptions(rawToks)
	if len(toks) == 0 {
		res.SemanticHash = sha256Hex("graphql-empty")
		res.HeaderHash = res.SemanticHash
		return res
	}

	all := make([]string, 0, len(toks))
	for _, tk := range toks {
		all = append(all, tk.text)
	}
	res.SemanticHash = sha256Hex(all...)

	var headerToks []string
	var syms []Symbol
	seenSym := map[string]int{}
	addSym := func(sym Symbol) {
		if idx, ok := seenSym[sym.NodeID]; ok {
			syms[idx].Hash = sha256Hex(syms[idx].Hash, sym.Hash)
			return
		}
		seenSym[sym.NodeID] = len(syms)
		syms = append(syms, sym)
	}

	for i := 0; i < len(toks); i++ {
		start := i
		if toks[i].kind == gtName && toks[i].text == "extend" {
			i++
			if i >= len(toks) {
				res.ParseErr = fmt.Sprintf("line %d: dangling extend", toks[start].line)
				return res
			}
		}
		if toks[i].kind != gtName {
			headerToks = append(headerToks, toks[i].text)
			continue
		}
		kw := toks[i].text
		switch kw {
		case "type", "input", "interface", "enum":
			if i+1 >= len(toks) || toks[i+1].kind != gtName {
				res.ParseErr = fmt.Sprintf("line %d: malformed %s declaration", toks[i].line, kw)
				return res
			}
			name := toks[i+1].text
			brace := i + 2
			for brace < len(toks) && toks[brace].text != "{" {
				// Stop if another top-level definition starts before '{' (empty extend type Foo @dir).
				if toks[brace].kind == gtName && isGQLTopKeyword(toks[brace].text) {
					brace = -1
					break
				}
				brace++
			}
			var end int
			var bodyInner []gqlTok
			if brace >= 0 && brace < len(toks) && toks[brace].text == "{" {
				end = matchGQLBrace(toks, brace)
				if end < 0 {
					res.ParseErr = fmt.Sprintf("line %d: unclosed %s %s", toks[i].line, kw, name)
					return res
				}
				bodyInner = toks[brace+1 : end]
			} else {
				// No braces (e.g. directive-only extension).
				end = i + 1
				for end+1 < len(toks) && !(toks[end+1].kind == gtName && isGQLTopKeyword(toks[end+1].text)) {
					end++
				}
			}
			isRootOp := kw == "type" && (name == "Query" || name == "Mutation" || name == "Subscription") && len(bodyInner) > 0
			defToks := make([]string, 0, end-start+1)
			if isRootOp {
				// Hash only the root type header/directives; individual fields get per-field symbols linked to the root type.
				for k := start; k < brace; k++ {
					defToks = append(defToks, toks[k].text)
				}
			} else {
				for k := start; k <= end; k++ {
					defToks = append(defToks, toks[k].text)
				}
			}
			nodeID := "<graphql:" + name + ">"
			addSym(Symbol{
				NodeID: nodeID,
				Name:   name,
				Names:  nameVariants(name),
				Hash:   sha256Hex(defToks...),
			})
			// For root operation types (Query/Mutation/Subscription), also expose per-field symbols.
			if isRootOp {
				extractGQLRootFields(name, nodeID, bodyInner, addSym, res.Refs)
			}
			i = end
		case "union":
			if i+1 >= len(toks) || toks[i+1].kind != gtName {
				res.ParseErr = fmt.Sprintf("line %d: malformed union declaration", toks[i].line)
				return res
			}
			name := toks[i+1].text
			end := i + 1
			for end+1 < len(toks) {
				if toks[end+1].kind == gtName && isGQLTopKeyword(toks[end+1].text) && toks[end].text != "=" && toks[end].text != "|" {
					break
				}
				end++
			}
			defToks := make([]string, 0, end-start+1)
			for k := start; k <= end; k++ {
				defToks = append(defToks, toks[k].text)
			}
			addSym(Symbol{
				NodeID: "<graphql:" + name + ">",
				Name:   name,
				Names:  nameVariants(name),
				Hash:   sha256Hex(defToks...),
			})
			i = end
		case "scalar":
			if i+1 >= len(toks) || toks[i+1].kind != gtName {
				res.ParseErr = fmt.Sprintf("line %d: malformed scalar declaration", toks[i].line)
				return res
			}
			name := toks[i+1].text
			end := i + 1
			for end+1 < len(toks) && !(toks[end+1].kind == gtName && isGQLTopKeyword(toks[end+1].text)) {
				end++
			}
			defToks := make([]string, 0, end-start+1)
			for k := start; k <= end; k++ {
				defToks = append(defToks, toks[k].text)
			}
			addSym(Symbol{
				NodeID: "<graphql:" + name + ">",
				Name:   name,
				Names:  nameVariants(name),
				Hash:   sha256Hex(defToks...),
			})
			i = end
		case "schema", "directive":
			end := i
			for end+1 < len(toks) {
				if toks[end+1].text == "{" {
					c := matchGQLBrace(toks, end+1)
					if c < 0 {
						res.ParseErr = fmt.Sprintf("line %d: unclosed %s", toks[i].line, kw)
						return res
					}
					end = c
					break
				}
				if toks[end+1].kind == gtName && isGQLTopKeyword(toks[end+1].text) {
					break
				}
				end++
			}
			for k := start; k <= end; k++ {
				headerToks = append(headerToks, toks[k].text)
			}
			i = end
		default:
			headerToks = append(headerToks, toks[i].text)
			res.UncoveredChange = true
		}
	}

	res.HeaderHash = sha256Hex(headerToks...)
	res.Symbols = syms
	return res
}

func extractGQLRootFields(rootType, rootNode string, body []gqlTok, addSym func(Symbol), refs map[string][]string) {
	depth := 0
	for i := 0; i < len(body); i++ {
		if body[i].kind == gtPunct {
			switch body[i].text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				if depth > 0 {
					depth--
				}
			}
			continue
		}
		if depth != 0 || body[i].kind != gtName {
			continue
		}
		// Field declaration: `fieldName(...) : ReturnType` or `fieldName : ReturnType`.
		next := i + 1
		if next < len(body) && body[next].text == "(" {
			pDepth := 1
			next++
			for next < len(body) && pDepth > 0 {
				if body[next].text == "(" {
					pDepth++
				} else if body[next].text == ")" {
					pDepth--
				}
				next++
			}
		}
		if next < len(body) && body[next].text == ":" {
			fieldName := body[i].text
			end := next + 1
			// Consume return type + optional directives until next top-level field.
			fDepth := 0
			for end < len(body) {
				if body[end].kind == gtPunct {
					switch body[end].text {
					case "(", "[", "{":
						fDepth++
					case ")", "]", "}":
						if fDepth > 0 {
							fDepth--
						}
					}
					end++
					continue
				}
				if fDepth == 0 && body[end].kind == gtName && end > next+1 {
					// Lookahead: is body[end] the start of the next field (followed by '(' or ':')?
					if end+1 < len(body) && (body[end+1].text == "(" || body[end+1].text == ":") {
						break
					}
				}
				end++
			}
			ftoks := make([]string, 0, end-i)
			for k := i; k < end; k++ {
				ftoks = append(ftoks, body[k].text)
			}
			full := rootType + "." + fieldName
			fieldNode := "<graphql:" + full + ">"
			addSym(Symbol{
				NodeID: fieldNode,
				Name:   full,
				Names:  nameVariants(fieldName),
				Hash:   sha256Hex(ftoks...),
			})
			refs[rootNode] = append(refs[rootNode], fieldNode)
			i = end - 1
		}
	}
}

// stripGraphQLDescriptions drops SDL description strings (`"..."` / `"""..."""`) while preserving default values (`= "..."`)
// and directive arguments (`@dir(arg: "...")`).
func stripGraphQLDescriptions(toks []gqlTok) []gqlTok {
	out := make([]gqlTok, 0, len(toks))
	for i := 0; i < len(toks); i++ {
		if toks[i].kind == gtString {
			// A string is a value (NOT a description) when preceded by `=`, `:`, `[`, or inside a directive value list.
			if i > 0 && (toks[i-1].text == "=" || toks[i-1].text == ":" || toks[i-1].text == "[" || toks[i-1].kind == gtString) {
				out = append(out, toks[i])
				continue
			}
			// A string followed by a name/keyword (type/field/arg/enum value) is an SDL description -> strip!
			if i+1 < len(toks) && toks[i+1].kind == gtName {
				continue
			}
		}
		out = append(out, toks[i])
	}
	return out
}

func lexGraphQL(src []byte) ([]gqlTok, string) {
	var toks []gqlTok
	i, n, line := 0, len(src), 1
	for i < n {
		c := src[i]
		// In GraphQL, commas and whitespace are insignificant.
		if c == ' ' || c == '\t' || c == '\r' || c == ',' {
			i++
			continue
		}
		if c == '\n' {
			line++
			i++
			continue
		}
		if c == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Block string """..."""
		if c == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			start, startLine := i, line
			i += 3
			closed := false
			for i < n {
				if src[i] == '\\' && i+3 < n && src[i+1] == '"' && src[i+2] == '"' && src[i+3] == '"' {
					i += 4
					continue
				}
				if src[i] == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
					i += 3
					closed = true
					break
				}
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if !closed {
				return nil, fmt.Sprintf("line %d: unterminated GraphQL block string", startLine)
			}
			toks = append(toks, gqlTok{kind: gtString, text: string(src[start:i]), line: startLine})
			continue
		}
		// Single-line string "..."
		if c == '"' {
			start, startLine := i, line
			i++
			closed := false
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '\n' {
					return nil, fmt.Sprintf("line %d: unterminated GraphQL string", startLine)
				}
				if src[i] == '"' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Sprintf("line %d: unterminated GraphQL string", startLine)
			}
			toks = append(toks, gqlTok{kind: gtString, text: string(src[start:i]), line: startLine})
			continue
		}
		if isProtoIdentStart(c) {
			start := i
			i++
			for i < n && isProtoIdentCont(src[i]) {
				i++
			}
			toks = append(toks, gqlTok{kind: gtName, text: string(src[start:i]), line: line})
			continue
		}
		if (c >= '0' && c <= '9') || (c == '-' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9') {
			start := i
			i++
			for i < n && ((src[i] >= '0' && src[i] <= '9') || src[i] == '.' || src[i] == 'e' || src[i] == 'E' || src[i] == '+' || src[i] == '-') {
				i++
			}
			toks = append(toks, gqlTok{kind: gtNumber, text: string(src[start:i]), line: line})
			continue
		}
		if c == '.' && i+2 < n && src[i+1] == '.' && src[i+2] == '.' {
			toks = append(toks, gqlTok{kind: gtPunct, text: "...", line: line})
			i += 3
			continue
		}
		toks = append(toks, gqlTok{kind: gtPunct, text: string(c), line: line})
		i++
	}
	return toks, ""
}

func checkGraphQLBrackets(toks []gqlTok) string {
	var stack []byte
	for _, tk := range toks {
		if tk.kind != gtPunct || len(tk.text) != 1 {
			continue
		}
		c := tk.text[0]
		switch c {
		case '{', '(', '[':
			stack = append(stack, c)
		case '}', ')', ']':
			if len(stack) == 0 || !matchesBracket(stack[len(stack)-1], c) {
				return fmt.Sprintf("line %d: unexpected %q", tk.line, c)
			}
			stack = stack[:len(stack)-1]
		}
	}
	if len(stack) > 0 {
		return fmt.Sprintf("unclosed %q", stack[len(stack)-1])
	}
	return ""
}

func matchGQLBrace(toks []gqlTok, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].kind != gtPunct {
			continue
		}
		if toks[i].text == "{" {
			depth++
		} else if toks[i].text == "}" {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isGQLTopKeyword(w string) bool {
	switch w {
	case "type", "input", "interface", "union", "enum", "scalar", "extend", "schema", "directive":
		return true
	}
	return false
}
