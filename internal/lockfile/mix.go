package lockfile

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// FormatMix is the Elixir Mix mix.lock format.
const FormatMix = "mix"

// ParseMix parses an Elixir mix.lock file into a resolved dependency graph of locked packages (L1).
//
// Hex entries (`{:hex, :pkg, "ver", "checksum", [managers], [deps], "repo"?, "outer_checksum"?}`) carry their full
// transitive Hex dependency edges. Git entries (`{:git, "url", "ref", [opts]?}`) are marked Local=true because
// mix.lock does not list a git dependency's transitive Hex edges. Callers in internal/eco/elixir attach per-app
// project nodes from mix.exs onto the returned graph before calling Compare.
func ParseMix(dir string, data []byte) (*Graph, error) {
	p := &exTermParser{src: string(data)}
	val, err := p.parseValue()
	if err != nil {
		return nil, fmt.Errorf("mix.lock: %w", err)
	}
	p.skipWS()
	if p.pos != len(p.src) {
		return nil, fmt.Errorf("mix.lock: trailing content at offset %d", p.pos)
	}
	top, ok := val.(exMap)
	if !ok {
		return nil, fmt.Errorf("mix.lock: top-level value is not a map")
	}

	g := &Graph{
		Format:       FormatMix,
		Version:      "1",
		Nodes:        map[string]*Node{},
		Projects:     map[string]string{},
		ScriptsKnown: false,
	}

	// Pass 1: collect all locked application names and validate tuples.
	type entry struct {
		name  string
		tuple exTuple
		tag   string
	}
	entries := make([]entry, 0, len(top))
	present := make(map[string]bool, len(top))
	for _, kv := range top {
		k, ok := kv.key.(string)
		if !ok || k == "" {
			return nil, fmt.Errorf("mix.lock: non-string package key %v", kv.key)
		}
		if present[k] {
			return nil, fmt.Errorf("mix.lock: duplicate package %q", k)
		}
		tup, ok := kv.val.(exTuple)
		if !ok || len(tup) < 3 {
			return nil, fmt.Errorf("mix.lock: package %q is not a valid lock tuple", k)
		}
		tag, ok := tup[0].(exAtom)
		if !ok {
			return nil, fmt.Errorf("mix.lock: package %q has non-atom source tag", k)
		}
		present[k] = true
		entries = append(entries, entry{name: k, tuple: tup, tag: string(tag)})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })

	// Pass 2: build package nodes and edges.
	for _, e := range entries {
		id := "mix:" + e.name
		switch e.tag {
		case "hex":
			// Standard Hex lock tuple has 5..8 elements:
			// {:hex, :pkg, "ver", "inner_hash", [:builders], [deps], "repo"?, "outer_hash"?}
			if len(e.tuple) < 6 || len(e.tuple) > 8 {
				return nil, fmt.Errorf("mix.lock: hex package %q has %d tuple elements (want 6..8)", e.name, len(e.tuple))
			}
			ver, ok := e.tuple[2].(string)
			if !ok {
				return nil, fmt.Errorf("mix.lock: hex package %q has non-string version", e.name)
			}
			depsList, ok := e.tuple[5].(exList)
			if !ok {
				return nil, fmt.Errorf("mix.lock: hex package %q has non-list deps", e.name)
			}
			deps := map[string]string{}
			for _, item := range depsList {
				dt, ok := item.(exTuple)
				if !ok || len(dt) < 2 {
					return nil, fmt.Errorf("mix.lock: hex package %q has malformed dep tuple", e.name)
				}
				depAtom, ok := dt[0].(exAtom)
				if !ok || depAtom == "" {
					return nil, fmt.Errorf("mix.lock: hex package %q has non-atom dep name", e.name)
				}
				dn := string(depAtom)
				if present[dn] {
					deps[dn] = "mix:" + dn
				} else {
					deps[dn] = MissingID(dn)
				}
			}
			g.Nodes[id] = &Node{
				ID:      id,
				Name:    e.name,
				Package: e.name,
				Version: ver,
				Ident:   "mix-hex " + e.name + " " + canonExTerm(e.tuple),
				Deps:    deps,
				Scripts: true,
			}
		case "git":
			if len(e.tuple) < 3 || len(e.tuple) > 4 {
				return nil, fmt.Errorf("mix.lock: git package %q has %d tuple elements", e.name, len(e.tuple))
			}
			ref, _ := e.tuple[2].(string)
			g.Nodes[id] = &Node{
				ID:      id,
				Name:    e.name,
				Package: e.name,
				Version: ref,
				Ident:   "mix-git " + e.name + " " + canonExTerm(e.tuple),
				Deps:    map[string]string{},
				Scripts: true,
				Local:   true, // git entries omit transitive Hex deps in mix.lock
			}
		default:
			return nil, fmt.Errorf("mix.lock: unsupported source type :%s for %q", e.tag, e.name)
		}
	}

	// Default root project node referencing every locked package (replaced/extended by eco/elixir when mix.exs
	// projects are attached).
	rootID := "mix-project:" + dir
	root := &Node{
		ID:      rootID,
		Name:    dir,
		Ident:   "mix-project " + dir,
		Project: dir,
		Local:   true,
		Deps:    map[string]string{},
	}
	for _, e := range entries {
		root.Deps[e.name] = "mix:" + e.name
	}
	g.Nodes[rootID] = root
	g.Projects[dir] = rootID

	return g, nil
}

// --- Minimal Elixir term parser for mix.lock ---

type (
	exAtom  string
	exTuple []any
	exList  []any
	exKV    struct{ key, val any }
	exMap   []exKV
)

type exTermParser struct {
	src string
	pos int
}

func (p *exTermParser) skipWS() {
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			p.pos++
			continue
		}
		if c == '#' {
			for p.pos < len(p.src) && p.src[p.pos] != '\n' {
				p.pos++
			}
			continue
		}
		break
	}
}

func (p *exTermParser) parseValue() (any, error) {
	p.skipWS()
	if p.pos >= len(p.src) {
		return nil, fmt.Errorf("unexpected EOF")
	}
	c := p.src[p.pos]
	switch {
	case c == '%' && p.pos+1 < len(p.src) && p.src[p.pos+1] == '{':
		return p.parseMap()
	case c == '{':
		return p.parseTuple()
	case c == '[':
		return p.parseList()
	case c == '"':
		return p.parseString()
	case c == ':':
		return p.parseAtom()
	case c == '-' || (c >= '0' && c <= '9'):
		return p.parseNumber()
	case isExWordStart(c):
		w := p.readWord()
		switch w {
		case "true":
			return true, nil
		case "false":
			return false, nil
		case "nil":
			return nil, nil
		default:
			return exAtom(w), nil
		}
	}
	return nil, fmt.Errorf("unexpected character %q at offset %d", c, p.pos)
}

func (p *exTermParser) parseMap() (exMap, error) {
	p.pos += 2 // consume "%{"
	var out exMap
	for {
		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, fmt.Errorf("unterminated map")
		}
		if p.src[p.pos] == '}' {
			p.pos++
			return out, nil
		}
		k, v, err := p.parseMapEntry()
		if err != nil {
			return nil, err
		}
		out = append(out, exKV{key: k, val: v})
		p.skipWS()
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			return out, nil
		}
		return nil, fmt.Errorf("expected ',' or '}' in map at offset %d", p.pos)
	}
}

func (p *exTermParser) parseMapEntry() (any, any, error) {
	p.skipWS()
	// Either `"key": val`, `key: val`, or `expr => val`.
	if p.pos < len(p.src) && p.src[p.pos] == '"' {
		s, err := p.parseString()
		if err != nil {
			return nil, nil, err
		}
		p.skipWS()
		if p.pos < len(p.src) && p.src[p.pos] == ':' {
			p.pos++
			v, err := p.parseValue()
			return s, v, err
		}
		if p.pos+1 < len(p.src) && p.src[p.pos] == '=' && p.src[p.pos+1] == '>' {
			p.pos += 2
			v, err := p.parseValue()
			return s, v, err
		}
		return nil, nil, fmt.Errorf("expected ':' or '=>' after map key %q", s)
	}
	if p.pos < len(p.src) && isExWordStart(p.src[p.pos]) {
		saved := p.pos
		w := p.readWord()
		if p.pos < len(p.src) && p.src[p.pos] == ':' && !(p.pos+1 < len(p.src) && p.src[p.pos+1] == ':') {
			p.pos++
			v, err := p.parseValue()
			return w, v, err
		}
		p.pos = saved
	}
	k, err := p.parseValue()
	if err != nil {
		return nil, nil, err
	}
	p.skipWS()
	if p.pos+1 >= len(p.src) || p.src[p.pos] != '=' || p.src[p.pos+1] != '>' {
		return nil, nil, fmt.Errorf("expected '=>' in map at offset %d", p.pos)
	}
	p.pos += 2
	v, err := p.parseValue()
	return k, v, err
}

func (p *exTermParser) parseTuple() (exTuple, error) {
	p.pos++ // consume '{'
	var out exTuple
	for {
		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, fmt.Errorf("unterminated tuple")
		}
		if p.src[p.pos] == '}' {
			p.pos++
			return out, nil
		}
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		p.skipWS()
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			return out, nil
		}
		return nil, fmt.Errorf("expected ',' or '}' in tuple at offset %d", p.pos)
	}
}

func (p *exTermParser) parseList() (exList, error) {
	p.pos++ // consume '['
	var out exList
	for {
		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, fmt.Errorf("unterminated list")
		}
		if p.src[p.pos] == ']' {
			p.pos++
			return out, nil
		}
		// Keyword list item: `key: val` or `"key": val`
		if kw, ok, err := p.tryParseKeywordItem(); err != nil {
			return nil, err
		} else if ok {
			out = append(out, kw)
		} else {
			v, err := p.parseValue()
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		p.skipWS()
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == ']' {
			p.pos++
			return out, nil
		}
		return nil, fmt.Errorf("expected ',' or ']' in list at offset %d", p.pos)
	}
}

func (p *exTermParser) tryParseKeywordItem() (exKV, bool, error) {
	saved := p.pos
	if p.pos < len(p.src) && p.src[p.pos] == '"' {
		s, err := p.parseString()
		if err != nil {
			p.pos = saved
			return exKV{}, false, nil
		}
		if p.pos < len(p.src) && p.src[p.pos] == ':' {
			p.pos++
			v, err := p.parseValue()
			return exKV{key: exAtom(s), val: v}, true, err
		}
		p.pos = saved
		return exKV{}, false, nil
	}
	if p.pos < len(p.src) && isExWordStart(p.src[p.pos]) {
		w := p.readWord()
		if p.pos < len(p.src) && p.src[p.pos] == ':' && !(p.pos+1 < len(p.src) && p.src[p.pos+1] == ':') {
			p.pos++
			v, err := p.parseValue()
			return exKV{key: exAtom(w), val: v}, true, err
		}
		p.pos = saved
	}
	return exKV{}, false, nil
}

func (p *exTermParser) parseString() (string, error) {
	p.pos++ // consume '"'
	var b strings.Builder
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		p.pos++
		if c == '"' {
			return b.String(), nil
		}
		if c == '\\' {
			if p.pos >= len(p.src) {
				return "", fmt.Errorf("unterminated escape in string")
			}
			esc := p.src[p.pos]
			p.pos++
			switch esc {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '"', '\\':
				b.WriteByte(esc)
			default:
				b.WriteByte(esc)
			}
			continue
		}
		b.WriteByte(c)
	}
	return "", fmt.Errorf("unterminated string")
}

func (p *exTermParser) parseAtom() (exAtom, error) {
	p.pos++ // consume ':'
	if p.pos < len(p.src) && p.src[p.pos] == '"' {
		s, err := p.parseString()
		return exAtom(s), err
	}
	start := p.pos
	for p.pos < len(p.src) && isExAtomPart(p.src[p.pos]) {
		p.pos++
	}
	if p.pos == start {
		return "", fmt.Errorf("empty atom at offset %d", start)
	}
	return exAtom(p.src[start:p.pos]), nil
}

func (p *exTermParser) parseNumber() (int64, error) {
	start := p.pos
	if p.src[p.pos] == '-' {
		p.pos++
	}
	for p.pos < len(p.src) && ((p.src[p.pos] >= '0' && p.src[p.pos] <= '9') || p.src[p.pos] == '_') {
		p.pos++
	}
	s := strings.ReplaceAll(p.src[start:p.pos], "_", "")
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q: %w", s, err)
	}
	return n, nil
}

func (p *exTermParser) readWord() string {
	start := p.pos
	for p.pos < len(p.src) && isExAtomPart(p.src[p.pos]) {
		p.pos++
	}
	return p.src[start:p.pos]
}

func isExWordStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isExAtomPart(c byte) bool {
	return isExWordStart(c) || (c >= '0' && c <= '9') || c == '?' || c == '!' || c == '@' || c == '.'
}

func canonExTerm(v any) string {
	switch x := v.(type) {
	case nil:
		return "nil"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int64:
		return strconv.FormatInt(x, 10)
	case string:
		return canon(x)
	case exAtom:
		return ":" + canon(string(x))
	case exKV:
		return "(" + canonExTerm(x.key) + "=>" + canonExTerm(x.val) + ")"
	case exTuple:
		parts := make([]string, len(x))
		for i, el := range x {
			parts[i] = canonExTerm(el)
		}
		return "{" + strings.Join(parts, ",") + "}"
	case exList:
		parts := make([]string, len(x))
		for i, el := range x {
			parts[i] = canonExTerm(el)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case exMap:
		parts := make([]string, len(x))
		for i, kv := range x {
			parts[i] = canonExTerm(kv.key) + "=>" + canonExTerm(kv.val)
		}
		sort.Strings(parts)
		return "%{" + strings.Join(parts, ",") + "}"
	}
	return canon(v)
}
