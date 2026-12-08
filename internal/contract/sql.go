package contract

import (
	"fmt"
	"slices"
	"strings"
)

type sqlTokKind uint8

const (
	stWord sqlTokKind = iota
	stQuotedIdent
	stString
	stNumber
	stPunct
)

type sqlTok struct {
	kind sqlTokKind
	text string // uppercased for stWord (for keyword matching), raw unquoted for stQuotedIdent
	raw  string
	line int
}

// parseSQL parses a SQL migration or schema file in pure Go.
// Strips -- line comments and /* ... */ block comments before semantic hashing (early cutoff).
// Extracts affected table/view/type names into <sql:table> nodes and detects dynamic SQL (EXECUTE/PREPARE).
func parseSQL(filePath string, src []byte) SpecResult {
	res := SpecResult{Path: filePath, Kind: KindSQL, Refs: map[string][]string{}}
	toks, errMsg := lexSQL(src)
	if errMsg != "" {
		res.ParseErr = errMsg
		return res
	}
	if len(toks) == 0 {
		res.SemanticHash = sha256Hex("sql-empty")
		res.HeaderHash = res.SemanticHash
		return res
	}
	if errMsg := checkSQLParens(toks); errMsg != "" {
		res.ParseErr = errMsg
		return res
	}

	// Build semantic hash over comment-stripped tokens.
	sem := make([]string, 0, len(toks))
	for _, tk := range toks {
		if tk.kind == stWord {
			sem = append(sem, tk.text) // case-insensitive SQL keywords/identifiers
		} else {
			sem = append(sem, tk.raw)
		}
	}
	res.SemanticHash = sha256Hex(sem...)

	// Split into semicolon-delimited statements.
	var stmts [][]sqlTok
	start := 0
	for i, tk := range toks {
		if tk.kind == stPunct && tk.text == ";" {
			if i > start {
				stmts = append(stmts, toks[start:i])
			}
			start = i + 1
		}
	}
	if start < len(toks) {
		stmts = append(stmts, toks[start:])
	}

	perSym := map[string][]string{}
	var headerToks []string
	for _, st := range stmts {
		if len(st) == 0 {
			continue
		}
		// Detect dynamic SQL statements (EXECUTE, PREPARE, DO $$...$$).
		if st[0].kind == stWord && (st[0].text == "EXECUTE" || st[0].text == "PREPARE" || st[0].text == "DO") {
			res.DynamicRef = fmt.Sprintf("line %d: dynamic SQL statement %s", st[0].line, st[0].text)
			return res
		}
		// Transaction wrappers are harmless structural statements.
		if st[0].kind == stWord && (st[0].text == "BEGIN" || st[0].text == "COMMIT" || st[0].text == "START") {
			continue
		}
		tbl := extractSQLTargetTable(st)
		if tbl == "" {
			for _, tk := range st {
				headerToks = append(headerToks, tk.text)
			}
			res.UncoveredChange = true
			continue
		}
		stmtTokens := make([]string, 0, len(st))
		for _, tk := range st {
			if tk.kind == stWord {
				stmtTokens = append(stmtTokens, tk.text)
			} else {
				stmtTokens = append(stmtTokens, tk.raw)
			}
		}
		perSym[tbl] = append(perSym[tbl], sha256Hex(stmtTokens...))
	}

	tables := make([]string, 0, len(perSym))
	for tbl := range perSym {
		tables = append(tables, tbl)
	}
	slices.Sort(tables)
	for _, tbl := range tables {
		names := []string{tbl}
		if strings.Contains(tbl, "_") {
			for _, v := range []string{toPascal(tbl), toCamel(tbl)} {
				if v != "" && !slices.Contains(names, v) {
					names = append(names, v)
				}
			}
		}
		res.Symbols = append(res.Symbols, Symbol{
			NodeID:   "<sql:" + tbl + ">",
			Name:     tbl,
			Names:    names,
			FoldCase: true,
			Hash:     sha256Hex(perSym[tbl]...),
		})
	}
	res.HeaderHash = sha256Hex(headerToks...)
	return res
}

// extractSQLTargetTable extracts the normalized lowercase table/view/type name targeted by DDL statement st.
func extractSQLTargetTable(st []sqlTok) string {
	if len(st) < 3 || st[0].kind != stWord {
		return ""
	}
	i := 0
	kw := st[i].text
	i++
	switch kw {
	case "CREATE":
		// Skip OR REPLACE, TEMP/TEMPORARY/UNLOGGED, UNIQUE, MATERIALIZED.
		for i < len(st) && st[i].kind == stWord {
			switch st[i].text {
			case "OR", "REPLACE", "TEMP", "TEMPORARY", "UNLOGGED", "UNIQUE", "MATERIALIZED":
				i++
				continue
			}
			break
		}
		if i >= len(st) || st[i].kind != stWord {
			return ""
		}
		obj := st[i].text
		i++
		switch obj {
		case "TABLE", "VIEW", "TYPE":
			i = skipIfNotExists(st, i)
			return parseSQLIdent(st, i)
		case "INDEX":
			// CREATE [UNIQUE] INDEX [CONCURRENTLY] [IF NOT EXISTS] [idx_name] ON [ONLY] [schema.]table
			for i < len(st) {
				if st[i].kind == stWord && st[i].text == "ON" {
					i++
					if i < len(st) && st[i].kind == stWord && st[i].text == "ONLY" {
						i++
					}
					return parseSQLIdent(st, i)
				}
				i++
			}
		}
	case "ALTER":
		if i < len(st) && st[i].kind == stWord && (st[i].text == "TABLE" || st[i].text == "VIEW" || st[i].text == "TYPE" || st[i].text == "MATERIALIZED") {
			// Table/type renames affect both old and new names (and any referencing views); fail closed.
			for _, tk := range st {
				if tk.kind == stWord && tk.text == "RENAME" {
					return ""
				}
			}
			if st[i].text == "MATERIALIZED" && i+1 < len(st) && st[i+1].text == "VIEW" {
				i += 2
			} else {
				i++
			}
			i = skipIfExists(st, i)
			if i < len(st) && st[i].kind == stWord && st[i].text == "ONLY" {
				i++
			}
			return parseSQLIdent(st, i)
		}
	case "DROP":
		if i < len(st) && st[i].kind == stWord && (st[i].text == "TABLE" || st[i].text == "VIEW" || st[i].text == "TYPE" || st[i].text == "MATERIALIZED") {
			if st[i].text == "MATERIALIZED" && i+1 < len(st) && st[i+1].text == "VIEW" {
				i += 2
			} else {
				i++
			}
			i = skipIfExists(st, i)
			return parseSQLIdent(st, i)
		}
	case "INSERT":
		if i < len(st) && st[i].kind == stWord && st[i].text == "INTO" {
			return parseSQLIdent(st, i+1)
		}
	case "UPDATE":
		return parseSQLIdent(st, i)
	case "DELETE":
		if i < len(st) && st[i].kind == stWord && st[i].text == "FROM" {
			return parseSQLIdent(st, i+1)
		}
	}
	return ""
}

func skipIfNotExists(st []sqlTok, i int) int {
	if i+2 < len(st) && st[i].kind == stWord && st[i].text == "IF" &&
		st[i+1].kind == stWord && st[i+1].text == "NOT" &&
		st[i+2].kind == stWord && st[i+2].text == "EXISTS" {
		return i + 3
	}
	return i
}

func skipIfExists(st []sqlTok, i int) int {
	if i+1 < len(st) && st[i].kind == stWord && st[i].text == "IF" &&
		st[i+1].kind == stWord && st[i+1].text == "EXISTS" {
		return i + 2
	}
	return i
}

// parseSQLIdent reads `[schema.]table` and returns the lowercase table name.
func parseSQLIdent(st []sqlTok, i int) string {
	if i >= len(st) || (st[i].kind != stWord && st[i].kind != stQuotedIdent) {
		return ""
	}
	name := st[i].raw
	if i+2 < len(st) && st[i+1].kind == stPunct && st[i+1].text == "." &&
		(st[i+2].kind == stWord || st[i+2].kind == stQuotedIdent) {
		name = st[i+2].raw
	}
	return strings.ToLower(strings.Trim(name, "\"`[]"))
}

func lexSQL(src []byte) ([]sqlTok, string) {
	var toks []sqlTok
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
		// -- line comment
		if c == '-' && i+1 < n && src[i+1] == '-' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// /* block comment */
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
				return nil, fmt.Sprintf("line %d: unterminated SQL block comment", startLine)
			}
			continue
		}
		// Single-quoted string literal '...' (SQL '' escape)
		if c == '\'' {
			start, startLine := i, line
			i++
			closed := false
			for i < n {
				if src[i] == '\n' {
					line++
				}
				if src[i] == '\'' {
					if i+1 < n && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Sprintf("line %d: unterminated SQL string literal", startLine)
			}
			toks = append(toks, sqlTok{kind: stString, text: string(src[start:i]), raw: string(src[start:i]), line: startLine})
			continue
		}
		// Dollar-quoted string $$...$$
		if c == '$' && i+1 < n && src[i+1] == '$' {
			start, startLine := i, line
			i += 2
			closed := false
			for i+1 < n {
				if src[i] == '\n' {
					line++
				}
				if src[i] == '$' && src[i+1] == '$' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Sprintf("line %d: unterminated dollar-quoted SQL literal", startLine)
			}
			toks = append(toks, sqlTok{kind: stString, text: string(src[start:i]), raw: string(src[start:i]), line: startLine})
			continue
		}
		// Quoted identifier "..." or `...`
		if c == '"' || c == '`' {
			q := c
			start, startLine := i, line
			i++
			closed := false
			for i < n {
				if src[i] == q {
					if i+1 < n && src[i+1] == q {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				if src[i] == '\n' {
					return nil, fmt.Sprintf("line %d: unterminated quoted SQL identifier", startLine)
				}
				i++
			}
			if !closed {
				return nil, fmt.Sprintf("line %d: unterminated quoted SQL identifier", startLine)
			}
			inner := string(src[start+1 : i-1])
			toks = append(toks, sqlTok{kind: stQuotedIdent, text: strings.ToUpper(inner), raw: inner, line: startLine})
			continue
		}
		if isProtoIdentStart(c) {
			start := i
			i++
			for i < n && (isProtoIdentCont(src[i]) || src[i] == '$') {
				i++
			}
			raw := string(src[start:i])
			toks = append(toks, sqlTok{kind: stWord, text: strings.ToUpper(raw), raw: raw, line: line})
			continue
		}
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && ((src[i] >= '0' && src[i] <= '9') || src[i] == '.') {
				i++
			}
			raw := string(src[start:i])
			toks = append(toks, sqlTok{kind: stNumber, text: raw, raw: raw, line: line})
			continue
		}
		toks = append(toks, sqlTok{kind: stPunct, text: string(c), raw: string(c), line: line})
		i++
	}
	return toks, ""
}

func checkSQLParens(toks []sqlTok) string {
	depth := 0
	for _, tk := range toks {
		if tk.kind != stPunct {
			continue
		}
		if tk.text == "(" {
			depth++
		} else if tk.text == ")" {
			depth--
			if depth < 0 {
				return fmt.Sprintf("line %d: unexpected ')'", tk.line)
			}
		}
	}
	if depth != 0 {
		return "unclosed '(' in SQL statement"
	}
	return ""
}
