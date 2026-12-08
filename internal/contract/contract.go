// Package contract implements bgraph's MICROSCOPE polyglot schema & contract bridge pass:
// pure-Go lightweight parsers for Protobuf (.proto), OpenAPI/Swagger (openapi*.{yaml,yml,json}, swagger*.{yaml,yml,json}),
// GraphQL (.graphql/.gql), and SQL migrations/schemas (migrations/*.sql, db/migrate/*.sql, schema.sql).
//
// It extracts declared contract symbols into shared virtual graph nodes (<proto:Pkg.Msg>, <openapi:opId>,
// <graphql:Type>, <sql:table>) linking specs -> generated stubs and cross-language consumers, applies early
// cutoff on comment/description-only spec edits, and fails closed with schema_contract_widened on parse
// errors, dynamic/unresolved contract references, or unmatched semantic contract changes.
//
// Fast-return guarantee: when no contract files exist in the repository trees, HasContractFiles returns false
// with zero allocations and zero file reads.
package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/tree"
)

// Kind identifies a supported polyglot contract format.
type Kind string

const (
	KindProto   Kind = "proto"
	KindOpenAPI Kind = "openapi"
	KindGraphQL Kind = "graphql"
	KindSQL     Kind = "sql"
)

// MaxSpecBytes caps individual contract spec parsing (fail-closed if exceeded).
const MaxSpecBytes = 4 << 20

// MaxConsumerBytes caps individual consumer file scanning for contract symbol mentions.
const MaxConsumerBytes = 2 << 20

// Symbol is one declared contract entity extracted from a spec file.
type Symbol struct {
	NodeID   string   // virtual graph node: "<proto:Pkg.Msg>", "<openapi:opId>", "<graphql:Type>", "<sql:table>"
	Name     string   // canonical symbol name without prefix/brackets
	Names    []string // consumer search names (exact or case-insensitive for SQL)
	FoldCase bool     // true for SQL table identifiers
	Hash     string   // SHA-256 of this symbol's canonical semantic tokens
}

// SpecResult is the parsed representation of one contract spec file.
type SpecResult struct {
	Path            string
	Kind            Kind
	Symbols         []Symbol
	SemanticHash    string              // SHA-256 of entire canonicalized spec (comments/descriptions/whitespace stripped)
	HeaderHash      string              // SHA-256 of top-level spec directives outside individual symbols
	Imports         []string            // spec-to-spec imports / relative $ref files
	Refs            map[string][]string // internal symbol NodeID -> referenced symbol NodeIDs
	ParseErr        string              // non-empty on syntax/schema parse error -> fail-closed
	DynamicRef      string              // non-empty on external $ref / dynamic SQL / unresolved import -> fail-closed
	UncoveredChange bool                // true if spec contains semantic statements not attributed to any symbol
}

// IsContractFile classifies repo-relative path p as a contract spec with zero heap allocations.
func IsContractFile(p string) (Kind, bool) {
	if p == "" || isIgnoredPath(p) {
		return "", false
	}
	// Quick suffix check before inspecting basenames/segments.
	if strings.HasSuffix(p, ".proto") {
		return KindProto, true
	}
	if strings.HasSuffix(p, ".graphql") || strings.HasSuffix(p, ".gql") {
		return KindGraphQL, true
	}
	if strings.HasSuffix(p, ".sql") {
		base := baseName(p)
		if base == "schema.sql" || base == "structure.sql" || hasMigrationDir(p) {
			return KindSQL, true
		}
		return "", false
	}
	if strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".json") {
		if isOpenAPIBasename(baseName(p)) {
			return KindOpenAPI, true
		}
	}
	return "", false
}

// HasContractFiles reports whether any non-excluded contract file exists in base or head.
// Zero allocations and zero file reads when no contract files are present.
func HasContractFiles(rf *rules.File, trees ...tree.Tree) bool {
	for _, t := range trees {
		if t == nil {
			continue
		}
		for _, f := range t.Files() {
			if _, ok := IsContractFile(f); ok {
				if rf != nil && rf.Excluded(f) {
					continue
				}
				return true
			}
		}
	}
	return false
}

// ParseSpec parses src according to kind.
func ParseSpec(p string, kind Kind, src []byte) SpecResult {
	res := SpecResult{Path: p, Kind: kind}
	if len(src) > MaxSpecBytes {
		res.ParseErr = "contract spec exceeds maximum size limit"
		return res
	}
	switch kind {
	case KindProto:
		return parseProto(p, src)
	case KindOpenAPI:
		return parseOpenAPI(p, src)
	case KindGraphQL:
		return parseGraphQL(p, src)
	case KindSQL:
		return parseSQL(p, src)
	default:
		res.ParseErr = "unsupported contract kind"
		return res
	}
}

func isIgnoredPath(p string) bool {
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			seg := p[start:i]
			switch seg {
			case "node_modules", "vendor", ".git", "target", "dist", "build", "_build", "deps", ".venv", "__pycache__", ".elixir_ls", ".dart_tool":
				return true
			}
			start = i + 1
		}
	}
	return false
}

func baseName(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

func hasMigrationDir(p string) bool {
	if strings.HasPrefix(p, "migrations/") || strings.Contains(p, "/migrations/") {
		return true
	}
	if strings.HasPrefix(p, "db/migrate/") || strings.Contains(p, "/db/migrate/") {
		return true
	}
	return false
}

func isOpenAPIBasename(base string) bool {
	// Case-insensitive prefix check for "openapi" or "swagger" without allocating a lowered copy.
	if hasPrefixFold(base, "openapi") || hasPrefixFold(base, "swagger") {
		return true
	}
	return false
}

func hasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

func sha256Hex(parts ...string) string {
	h := sha256.New()
	for _, s := range parts {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func nameVariants(name string) []string {
	var out []string
	add := func(s string) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	add(name)
	// Strip package prefix if qualified (e.g. "shop.Order" -> "Order").
	if idx := strings.LastIndexByte(name, '.'); idx >= 0 && idx+1 < len(name) {
		base := name[idx+1:]
		add(base)
		add(toSnake(base))
		add(toCamel(base))
		add(toPascal(base))
	} else {
		add(toSnake(name))
		add(toCamel(name))
		add(toPascal(name))
	}
	return out
}

func toSnake(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		if r == '-' {
			b.WriteByte('_')
			continue
		}
		if unicode.IsUpper(r) {
			if i > 0 && rs[i-1] != '_' && rs[i-1] != '-' &&
				(unicode.IsLower(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func toPascal(s string) string {
	var b strings.Builder
	upper := true
	for _, r := range s {
		if r == '_' || r == '-' || r == '.' {
			upper = true
			continue
		}
		if upper {
			b.WriteRune(unicode.ToUpper(r))
			upper = false
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func toCamel(s string) string {
	p := toPascal(s)
	if p == "" {
		return ""
	}
	rs := []rune(p)
	rs[0] = unicode.ToLower(rs[0])
	return string(rs)
}

func cleanRelJoin(baseFile, target string) (string, bool) {
	t := strings.ReplaceAll(strings.TrimSpace(target), "\\", "/")
	if t == "" || strings.HasPrefix(t, "/") || (len(t) > 1 && t[1] == ':') {
		return "", false
	}
	joined := path.Clean(path.Join(path.Dir(baseFile), t))
	if joined == "." || joined == ".." || strings.HasPrefix(joined, "../") {
		return "", false
	}
	return joined, true
}
