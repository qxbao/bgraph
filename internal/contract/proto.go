package contract

import (
	"fmt"
	"slices"
	"strings"
)

type protoTokKind uint8

const (
	ptIdent protoTokKind = iota
	ptString
	ptNumber
	ptPunct
)

type protoTok struct {
	kind protoTokKind
	text string
	line int
}

// parseProto lexes and parses a Protocol Buffers (.proto) specification in pure Go.
// Comments (// and /* ... */) and whitespace are stripped before semantic hashing (early cutoff).
// Extracts package, imports, messages (including nested), enums, services, and RPCs into <proto:Pkg.Sym> nodes.
func parseProto(filePath string, src []byte) SpecResult {
	res := SpecResult{Path: filePath, Kind: KindProto, Refs: map[string][]string{}}
	toks, errMsg := lexProto(src)
	if errMsg != "" {
		res.ParseErr = errMsg
		return res
	}
	if len(toks) == 0 {
		res.SemanticHash = sha256Hex("proto-empty")
		res.HeaderHash = res.SemanticHash
		return res
	}

	// Verify brace/paren/bracket balance across the whole file.
	if errMsg := checkProtoBrackets(toks); errMsg != "" {
		res.ParseErr = errMsg
		return res
	}

	allTexts := make([]string, 0, len(toks))
	for _, tk := range toks {
		allTexts = append(allTexts, tk.text)
	}
	res.SemanticHash = sha256Hex(allTexts...)

	pkg := ""
	var headerToks []string
	var syms []Symbol
	seenSym := map[string]int{}
	addSym := func(sym Symbol) {
		if idx, ok := seenSym[sym.NodeID]; ok {
			// Merge duplicate/extended definitions conservatively by combining hashes.
			syms[idx].Hash = sha256Hex(syms[idx].Hash, sym.Hash)
			return
		}
		seenSym[sym.NodeID] = len(syms)
		syms = append(syms, sym)
	}

	var parseBlock func(toks []protoTok, prefix string, topLevel bool) string
	parseBlock = func(block []protoTok, prefix string, topLevel bool) string {
		for i := 0; i < len(block); i++ {
			tk := block[i]
			if tk.kind != ptIdent {
				if topLevel {
					headerToks = append(headerToks, tk.text)
				}
				continue
			}
			switch tk.text {
			case "package":
				if topLevel {
					j := i + 1
					var sb strings.Builder
					for j < len(block) && block[j].text != ";" {
						sb.WriteString(block[j].text)
						j++
					}
					if j >= len(block) {
						return fmt.Sprintf("line %d: unterminated package declaration", tk.line)
					}
					pkg = sb.String()
					for k := i; k <= j; k++ {
						headerToks = append(headerToks, block[k].text)
					}
					i = j
					continue
				}
			case "import":
				if topLevel {
					j := i + 1
					if j < len(block) && (block[j].text == "public" || block[j].text == "weak") {
						j++
					}
					if j >= len(block) || block[j].kind != ptString {
						return fmt.Sprintf("line %d: malformed import statement", tk.line)
					}
					imp := unquoteProto(block[j].text)
					if imp != "" && !isWellKnownProto(imp) {
						res.Imports = append(res.Imports, imp)
					}
					end := j + 1
					for end < len(block) && block[end].text != ";" {
						end++
					}
					if end >= len(block) {
						return fmt.Sprintf("line %d: unterminated import statement", tk.line)
					}
					for k := i; k <= end; k++ {
						headerToks = append(headerToks, block[k].text)
					}
					i = end
					continue
				}
			case "message", "enum", "service":
				if i+2 >= len(block) || block[i+1].kind != ptIdent || block[i+2].text != "{" {
					return fmt.Sprintf("line %d: malformed %s declaration", tk.line, tk.text)
				}
				name := block[i+1].text
				closeIdx := matchProtoBrace(block, i+2)
				if closeIdx < 0 {
					return fmt.Sprintf("line %d: unclosed %s %s", tk.line, tk.text, name)
				}
				fullName := name
				if prefix != "" {
					fullName = prefix + "." + name
				} else if pkg != "" {
					fullName = pkg + "." + name
				}
				bodyToks := make([]string, 0, closeIdx-i+1)
				if tk.text == "service" {
					// Hash service header and non-rpc options only; each rpc gets its own symbol hash and links to svcNode.
					bodyToks = append(bodyToks, block[i].text, block[i+1].text)
					bodyToks = append(bodyToks, protoServiceNonRPCToks(block[i+3:closeIdx])...)
				} else {
					for k := i; k <= closeIdx; k++ {
						bodyToks = append(bodyToks, block[k].text)
					}
				}
				nodeID := "<proto:" + fullName + ">"
				names := nameVariants(fullName)
				if tk.text == "service" {
					// Add common gRPC stub/client/server identifier variants.
					if !slices.Contains(names, name+"Client") {
						names = append(names, name+"Client", name+"Server", "Unimplemented"+name+"Server")
					}
				}
				addSym(Symbol{
					NodeID: nodeID,
					Name:   fullName,
					Names:  names,
					Hash:   sha256Hex(bodyToks...),
				})
				inner := block[i+3 : closeIdx]
				if tk.text == "message" {
					if err := parseBlock(inner, fullName, false); err != "" {
						return err
					}
				} else if tk.text == "service" {
					if err := parseProtoServiceRPCs(inner, pkg, fullName, nodeID, addSym, res.Refs); err != "" {
						return err
					}
				}
				i = closeIdx
				continue
			case "syntax", "edition", "option":
				if topLevel {
					end := i + 1
					for end < len(block) && block[end].text != ";" {
						if block[end].text == "{" {
							c := matchProtoBrace(block, end)
							if c < 0 {
								return fmt.Sprintf("line %d: unclosed %s option", tk.line, tk.text)
							}
							end = c
						}
						end++
					}
					if end >= len(block) {
						return fmt.Sprintf("line %d: unterminated %s statement", tk.line, tk.text)
					}
					for k := i; k <= end; k++ {
						headerToks = append(headerToks, block[k].text)
					}
					i = end
					continue
				}
			default:
				if topLevel {
					// Unrecognized top-level statement (e.g. `extend Foo { ... }`): record as uncovered change if modified.
					headerToks = append(headerToks, tk.text)
					res.UncoveredChange = true
				}
			}
		}
		return ""
	}

	if err := parseBlock(toks, "", true); err != "" {
		res.ParseErr = err
		return res
	}
	res.HeaderHash = sha256Hex(headerToks...)
	res.Symbols = syms
	return res
}

func protoServiceNonRPCToks(inner []protoTok) []string {
	var out []string
	for i := 0; i < len(inner); i++ {
		if inner[i].kind == ptIdent && inner[i].text == "rpc" {
			end := i + 2
			for end < len(inner) && inner[end].text != ";" && inner[end].text != "{" {
				end++
			}
			if end < len(inner) && inner[end].text == "{" {
				if c := matchProtoBrace(inner, end); c >= 0 {
					end = c
				}
			}
			i = end
			continue
		}
		out = append(out, inner[i].text)
	}
	return out
}

func parseProtoServiceRPCs(inner []protoTok, pkg, svcFull, svcNode string, addSym func(Symbol), refs map[string][]string) string {
	for i := 0; i < len(inner); i++ {
		if inner[i].kind != ptIdent || inner[i].text != "rpc" {
			continue
		}
		if i+1 >= len(inner) || inner[i+1].kind != ptIdent {
			return fmt.Sprintf("line %d: malformed rpc declaration", inner[i].line)
		}
		rpcName := inner[i+1].text
		end := i + 2
		for end < len(inner) && inner[end].text != ";" && inner[end].text != "{" {
			end++
		}
		if end >= len(inner) {
			return fmt.Sprintf("line %d: unterminated rpc %s", inner[i].line, rpcName)
		}
		if inner[end].text == "{" {
			c := matchProtoBrace(inner, end)
			if c < 0 {
				return fmt.Sprintf("line %d: unclosed rpc %s options", inner[i].line, rpcName)
			}
			end = c
		}
		rpcToks := make([]string, 0, end-i+1)
		for k := i; k <= end; k++ {
			rpcToks = append(rpcToks, inner[k].text)
		}
		full := svcFull + "." + rpcName
		rpcNode := "<proto:" + full + ">"
		addSym(Symbol{
			NodeID: rpcNode,
			Name:   full,
			Names:  nameVariants(rpcName),
			Hash:   sha256Hex(rpcToks...),
		})
		refs[svcNode] = append(refs[svcNode], rpcNode)
		// Link rpcNode -> request/response message types so editing a request/response message
		// reaches consumers that invoke the RPC or service directly.
		for _, typeName := range extractProtoRPCTypes(inner[i+2 : end+1]) {
			target := strings.TrimPrefix(typeName, ".")
			if pkg != "" && !strings.Contains(target, ".") {
				target = pkg + "." + target
			}
			refs[rpcNode] = append(refs[rpcNode], "<proto:"+target+">")
		}
		i = end
	}
	return ""
}

// extractProtoRPCTypes extracts the request and response type names from `([stream] ReqType) returns ([stream] RespType)`.
func extractProtoRPCTypes(toks []protoTok) []string {
	var out []string
	for i := 0; i < len(toks); i++ {
		if toks[i].kind != ptPunct || toks[i].text != "(" {
			continue
		}
		j := i + 1
		if j < len(toks) && toks[j].kind == ptIdent && toks[j].text == "stream" {
			j++
		}
		var sb strings.Builder
		for j < len(toks) && toks[j].text != ")" {
			if toks[j].kind == ptIdent || (toks[j].kind == ptPunct && toks[j].text == ".") {
				sb.WriteString(toks[j].text)
			}
			j++
		}
		if s := sb.String(); s != "" {
			out = append(out, s)
		}
		i = j
		if len(out) == 2 {
			break
		}
	}
	return out
}

func lexProto(src []byte) ([]protoTok, string) {
	var toks []protoTok
	i, n, line := 0, len(src), 1
	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if c == '\n' {
			line++
			i++
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			startLine := line
			i += 2
			closed := false
			for i+1 < n {
				if src[i] == '\n' {
					line++
				}
				if src[i] == '*' && src[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Sprintf("line %d: unterminated block comment", startLine)
			}
			continue
		}
		if c == '"' || c == '\'' {
			q := c
			start, startLine := i, line
			i++
			closed := false
			for i < n {
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					return nil, fmt.Sprintf("line %d: unterminated string literal", startLine)
				}
				if src[i] == q {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Sprintf("line %d: unterminated string literal", startLine)
			}
			toks = append(toks, protoTok{kind: ptString, text: string(src[start:i]), line: startLine})
			continue
		}
		if isProtoIdentStart(c) {
			start := i
			i++
			for i < n && isProtoIdentCont(src[i]) {
				i++
			}
			toks = append(toks, protoTok{kind: ptIdent, text: string(src[start:i]), line: line})
			continue
		}
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && (isProtoIdentCont(src[i]) || src[i] == '.') {
				i++
			}
			toks = append(toks, protoTok{kind: ptNumber, text: string(src[start:i]), line: line})
			continue
		}
		toks = append(toks, protoTok{kind: ptPunct, text: string(c), line: line})
		i++
	}
	return toks, ""
}

func checkProtoBrackets(toks []protoTok) string {
	var stack []byte
	for _, tk := range toks {
		if tk.kind != ptPunct || len(tk.text) != 1 {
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

func matchProtoBrace(toks []protoTok, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].kind != ptPunct {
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

func matchesBracket(open, close byte) bool {
	return (open == '{' && close == '}') || (open == '(' && close == ')') || (open == '[' && close == ']')
}

func isProtoIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}
func isProtoIdentCont(c byte) bool { return isProtoIdentStart(c) || (c >= '0' && c <= '9') }

func unquoteProto(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

func isWellKnownProto(imp string) bool {
	return strings.HasPrefix(imp, "google/protobuf/") || strings.HasPrefix(imp, "google/api/")
}
