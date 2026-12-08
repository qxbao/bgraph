package jvm

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

type catalogEntry struct {
	canon      string
	versionRef string
}

type catalogBundle struct {
	canon   string
	members []string
}

type versionCatalog struct {
	metadata  string
	versions  map[string]string
	libraries map[string]catalogEntry
	plugins   map[string]catalogEntry
	bundles   map[string]catalogBundle
}

type catalogDiff struct {
	versions  map[string]bool
	libraries map[string]bool
	plugins   map[string]bool
	bundles   map[string]bool
}

func (d *catalogDiff) empty() bool {
	return len(d.versions) == 0 && len(d.libraries) == 0 && len(d.plugins) == 0 && len(d.bundles) == 0
}

func (d *catalogDiff) summary() string {
	var parts []string
	add := func(prefix string, m map[string]bool) {
		if len(m) == 0 {
			return
		}
		ks := make([]string, 0, len(m))
		for k := range m {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			if prefix == "" {
				parts = append(parts, k)
			} else {
				parts = append(parts, prefix+"."+k)
			}
		}
	}
	add("", d.libraries)
	add("bundles", d.bundles)
	add("plugins", d.plugins)
	add("versions", d.versions)
	if len(parts) > 8 {
		parts = append(parts[:8], "...")
	}
	return strings.Join(parts, ", ")
}

// normalizeCatalogAlias maps a TOML catalog alias or Gradle dotted accessor ("spring-boot_starter", "spring.boot.starter")
// into a canonical lowercased dot-separated form. Lowercasing can only over-match, never miss a reference.
func normalizeCatalogAlias(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevDot := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' || c == '_' || c == '.' {
			if !prevDot {
				b.WriteByte('.')
				prevDot = true
			}
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
		prevDot = false
	}
	out := b.String()
	return strings.TrimSuffix(out, ".")
}

func canonCatalogVal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func extractVersionRef(v any) (string, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return "", nil
	}
	ver, has := m["version"]
	if !has {
		return "", nil
	}
	vm, ok := ver.(map[string]any)
	if !ok {
		return "", nil
	}
	ref, hasRef := vm["ref"]
	if !hasRef {
		return "", nil
	}
	rs, ok := ref.(string)
	if !ok || strings.TrimSpace(rs) == "" {
		return "", fmt.Errorf("non-string version.ref")
	}
	return normalizeCatalogAlias(rs), nil
}

func parseVersionCatalog(data []byte) (*versionCatalog, error) {
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	c := &versionCatalog{
		versions:  map[string]string{},
		libraries: map[string]catalogEntry{},
		plugins:   map[string]catalogEntry{},
		bundles:   map[string]catalogBundle{},
	}
	for k, v := range raw {
		switch k {
		case "metadata":
			c.metadata = canonCatalogVal(v)
		case "versions":
			tbl, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("[versions] is not a table")
			}
			for ak, av := range tbl {
				norm := normalizeCatalogAlias(ak)
				if norm == "" {
					return nil, fmt.Errorf("empty version alias %q", ak)
				}
				if _, dup := c.versions[norm]; dup {
					return nil, fmt.Errorf("duplicate normalized version alias %q", norm)
				}
				c.versions[norm] = canonCatalogVal(av)
			}
		case "libraries":
			tbl, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("[libraries] is not a table")
			}
			for ak, av := range tbl {
				norm := normalizeCatalogAlias(ak)
				if norm == "" {
					return nil, fmt.Errorf("empty library alias %q", ak)
				}
				if _, dup := c.libraries[norm]; dup {
					return nil, fmt.Errorf("duplicate normalized library alias %q", norm)
				}
				vref, err := extractVersionRef(av)
				if err != nil {
					return nil, fmt.Errorf("library %q: %w", ak, err)
				}
				c.libraries[norm] = catalogEntry{canon: canonCatalogVal(av), versionRef: vref}
			}
		case "plugins":
			tbl, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("[plugins] is not a table")
			}
			for ak, av := range tbl {
				norm := normalizeCatalogAlias(ak)
				if norm == "" {
					return nil, fmt.Errorf("empty plugin alias %q", ak)
				}
				if _, dup := c.plugins[norm]; dup {
					return nil, fmt.Errorf("duplicate normalized plugin alias %q", norm)
				}
				vref, err := extractVersionRef(av)
				if err != nil {
					return nil, fmt.Errorf("plugin %q: %w", ak, err)
				}
				c.plugins[norm] = catalogEntry{canon: canonCatalogVal(av), versionRef: vref}
			}
		case "bundles":
			tbl, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("[bundles] is not a table")
			}
			for ak, av := range tbl {
				norm := normalizeCatalogAlias(ak)
				if norm == "" {
					return nil, fmt.Errorf("empty bundle alias %q", ak)
				}
				if _, dup := c.bundles[norm]; dup {
					return nil, fmt.Errorf("duplicate normalized bundle alias %q", norm)
				}
				arr, ok := av.([]any)
				if !ok {
					return nil, fmt.Errorf("bundle %q is not an array", ak)
				}
				var members []string
				for _, item := range arr {
					ms, ok := item.(string)
					if !ok || strings.TrimSpace(ms) == "" {
						return nil, fmt.Errorf("bundle %q has non-string member", ak)
					}
					members = append(members, normalizeCatalogAlias(ms))
				}
				slices.Sort(members)
				c.bundles[norm] = catalogBundle{canon: canonCatalogVal(members), members: members}
			}
		default:
			return nil, fmt.Errorf("unknown catalog section %q", k)
		}
	}
	return c, nil
}

func diffVersionCatalogs(base, head *versionCatalog) (*catalogDiff, bool) {
	if base.metadata != head.metadata {
		return nil, false
	}
	d := &catalogDiff{
		versions:  map[string]bool{},
		libraries: map[string]bool{},
		plugins:   map[string]bool{},
		bundles:   map[string]bool{},
	}
	for k, bv := range base.versions {
		if hv, ok := head.versions[k]; !ok || hv != bv {
			d.versions[k] = true
		}
	}
	for k := range head.versions {
		if _, ok := base.versions[k]; !ok {
			d.versions[k] = true
		}
	}
	diffEntries := func(bm, hm map[string]catalogEntry, out map[string]bool) {
		for k, be := range bm {
			he, ok := hm[k]
			if !ok || he.canon != be.canon || (be.versionRef != "" && d.versions[be.versionRef]) || (ok && he.versionRef != "" && d.versions[he.versionRef]) {
				out[k] = true
			}
		}
		for k, he := range hm {
			if _, ok := bm[k]; !ok || (he.versionRef != "" && d.versions[he.versionRef]) {
				out[k] = true
			}
		}
	}
	diffEntries(base.libraries, head.libraries, d.libraries)
	diffEntries(base.plugins, head.plugins, d.plugins)
	bundleChanged := func(b catalogBundle) bool {
		for _, m := range b.members {
			if d.libraries[m] {
				return true
			}
		}
		return false
	}
	for k, bb := range base.bundles {
		hb, ok := head.bundles[k]
		if !ok || hb.canon != bb.canon || bundleChanged(bb) || (ok && bundleChanged(hb)) {
			d.bundles[k] = true
		}
	}
	for k, hb := range head.bundles {
		if _, ok := base.bundles[k]; !ok || bundleChanged(hb) {
			d.bundles[k] = true
		}
	}
	return d, true
}

// extractStringInterpolations pulls the code fragments inside ${...} and $ident.chain interpolations
// of a Groovy/Kotlin string literal so references like "group:art:${libs.versions.foo.get()}" are scanned.
func extractStringInterpolations(s string) []string {
	var out []string
	n := len(s)
	for i := 0; i < n; i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] != '$' || i+1 >= n {
			continue
		}
		if s[i+1] == '{' {
			start := i + 2
			depth := 1
			j := start
			for j < n && depth > 0 {
				switch s[j] {
				case '{':
					depth++
				case '}':
					depth--
				case '"', '\'':
					q := s[j]
					j++
					for j < n && s[j] != q {
						if s[j] == '\\' {
							j++
						}
						j++
					}
				}
				j++
			}
			if depth == 0 {
				out = append(out, s[start:j-1])
				i = j - 1
			} else {
				out = append(out, s[start:])
				return out
			}
			continue
		}
		if isIdentStart(rune(s[i+1])) {
			start := i + 1
			j := start
			for j < n {
				c := s[j]
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' {
					j++
					continue
				}
				break
			}
			out = append(out, s[start:j])
			i = j - 1
		}
	}
	return out
}

// scanCatalogRefs scans a Gradle/Kotlin/Java/Groovy source file for references to catalogName matching diff.
// dynamicWhy is non-empty when the file accesses version catalogs dynamically (versionCatalogs.named, non-literal
// findLibrary, bare catalog reference, or lex failure), which requires fail-closed widening.
// When inSettings is true, a `versionCatalogs { ... }` declaration block is skipped because parseSettingsCatalogs
// already validated it.
func scanCatalogRefs(src string, kotlin bool, catalogName string, diff *catalogDiff, inSettings bool) (hit bool, dynamicWhy string) {
	// Fast substring pre-check: avoid lexing files that cannot possibly mention the catalog or versionCatalogs.
	if !strings.Contains(src, catalogName) && !strings.Contains(src, "versionCatalogs") && !strings.Contains(src, "VersionCatalogsExtension") {
		return false, ""
	}
	toks, ok := lexGradle(src, kotlin)
	if !ok {
		return false, "script cannot be tokenized"
	}
	return scanCatalogTokens(toks, kotlin, catalogName, diff, inSettings)
}

func scanCatalogTokens(toks []token, kotlin bool, catalogName string, diff *catalogDiff, inSettings bool) (hit bool, dynamicWhy string) {
	for i := 0; i < len(toks); i++ {
		tk := toks[i]
		if tk.kind == tStr && tk.dyn {
			if strings.Contains(tk.text, catalogName) || strings.Contains(tk.text, "versionCatalogs") || strings.Contains(tk.text, "VersionCatalogsExtension") {
				frags := extractStringInterpolations(tk.text)
				if len(frags) == 0 {
					return false, "dynamic string interpolation referencing " + catalogName
				}
				for _, frag := range frags {
					ftoks, fok := lexGradle(frag, kotlin)
					if !fok {
						return false, "unparseable string interpolation referencing " + catalogName
					}
					h, dw := scanCatalogTokens(ftoks, kotlin, catalogName, diff, false)
					if dw != "" {
						return false, dw
					}
					if h {
						hit = true
					}
				}
			}
			continue
		}
		if tk.kind != tIdent {
			continue
		}
		if tk.text == "versionCatalogs" {
			if inSettings && i+1 < len(toks) && isPunct(toks[i+1], "{") {
				if end := matchingBrace(toks, i+1); end >= 0 {
					i = end
					continue
				}
			}
			return false, "dynamic versionCatalogs lookup"
		}
		if tk.text == "VersionCatalogsExtension" {
			return false, "dynamic VersionCatalogsExtension lookup"
		}
		if tk.text != catalogName {
			continue
		}
		// Skip type-safe project accessor `projects.<catalogName>` (e.g., a subproject named "libs") and package/import declarations.
		if i > 0 && (isIdent(toks[i-1], "package") || isIdent(toks[i-1], "import")) {
			continue
		}
		if i >= 2 && isPunct(toks[i-1], ".") && isIdent(toks[i-2], "projects") {
			continue
		}
		// Must be followed by '.' to be a static accessor; a bare reference (e.g. helper(libs)) is opaque.
		if i+2 >= len(toks) || !isPunct(toks[i+1], ".") || toks[i+2].kind != tIdent {
			return false, "non-accessor reference to " + catalogName
		}
		// Collect dotted identifier chain after `catalogName.`.
		var chain []string
		j := i + 2
		for j < len(toks) && toks[j].kind == tIdent {
			chain = append(chain, toks[j].text)
			if j+2 < len(toks) && isPunct(toks[j+1], ".") && toks[j+2].kind == tIdent {
				j += 2
				continue
			}
			break
		}
		afterIdx := j + 1
		i = j

		first := chain[0]
		switch first {
		case "findLibrary", "findVersion", "findBundle", "findPlugin", "getLibrary", "getVersion", "getBundle", "getPlugin":
			if afterIdx+2 >= len(toks) || !isPunct(toks[afterIdx], "(") || toks[afterIdx+1].kind != tStr || toks[afterIdx+1].dyn || !isPunct(toks[afterIdx+2], ")") {
				return false, "dynamic " + catalogName + "." + first + "(...)"
			}
			arg := normalizeCatalogAlias(toks[afterIdx+1].text)
			switch first {
			case "findLibrary", "getLibrary":
				if diff.libraries[arg] {
					hit = true
				}
			case "findVersion", "getVersion":
				if diff.versions[arg] {
					hit = true
				}
			case "findBundle", "getBundle":
				if diff.bundles[arg] {
					hit = true
				}
			case "findPlugin", "getPlugin":
				if diff.plugins[arg] {
					hit = true
				}
			}
		case "libraryAliases", "versionAliases", "bundleAliases", "pluginAliases":
			return false, "reflective " + catalogName + "." + first
		case "versions":
			if len(chain) == 1 {
				if len(diff.versions) > 0 {
					hit = true
				}
				continue
			}
			if matchChainPrefix(chain[1:], diff.versions) {
				hit = true
			}
		case "bundles":
			if len(chain) == 1 {
				if len(diff.bundles) > 0 {
					hit = true
				}
				continue
			}
			if matchChainPrefix(chain[1:], diff.bundles) {
				hit = true
			}
		case "plugins":
			if len(chain) == 1 {
				if len(diff.plugins) > 0 {
					hit = true
				}
				continue
			}
			if matchChainPrefix(chain[1:], diff.plugins) {
				hit = true
			}
		default:
			if matchChainPrefix(chain, diff.libraries) {
				hit = true
			} else if len(chain) == 1 && afterIdx < len(toks) && isPunct(toks[afterIdx], "(") {
				return false, "unknown method call " + catalogName + "." + chain[0] + "(...)"
			}
		}
	}
	return hit, ""
}

func matchChainPrefix(segs []string, changed map[string]bool) bool {
	if len(changed) == 0 || len(segs) == 0 {
		return false
	}
	var cur strings.Builder
	for idx, seg := range segs {
		norm := normalizeCatalogAlias(seg)
		if norm == "" {
			continue
		}
		if idx > 0 && cur.Len() > 0 {
			cur.WriteByte('.')
		}
		cur.WriteString(norm)
		if changed[cur.String()] {
			return true
		}
	}
	return false
}

// parseSettingsCatalogs extracts versionCatalogs { ... } and defaultLibrariesExtensionName from a settings script's tokens.
func parseSettingsCatalogs(toks []token, si *settingsInfo) {
	for i := 0; i < len(toks); i++ {
		if toks[i].kind != tIdent {
			continue
		}
		switch toks[i].text {
		case "defaultLibrariesExtensionName":
			// defaultLibrariesExtensionName.set("myLibs") or defaultLibrariesExtensionName = "myLibs"
			parsed := false
			if i+4 < len(toks) && isPunct(toks[i+1], ".") && isIdent(toks[i+2], "set") && isPunct(toks[i+3], "(") &&
				toks[i+4].kind == tStr && !toks[i+4].dyn && i+5 < len(toks) && isPunct(toks[i+5], ")") {
				si.defaultCatalogName = toks[i+4].text
				parsed = true
			} else if i+2 < len(toks) && isPunct(toks[i+1], "=") && toks[i+2].kind == tStr && !toks[i+2].dyn {
				si.defaultCatalogName = toks[i+2].text
				parsed = true
			}
			if !parsed {
				si.catalogDynamic = append(si.catalogDynamic, "non-literal defaultLibrariesExtensionName")
			}
		case "versionCatalogs":
			// Expect `versionCatalogs { ... }`
			open := i + 1
			if open >= len(toks) || !isPunct(toks[open], "{") {
				si.catalogDynamic = append(si.catalogDynamic, "non-block versionCatalogs expression")
				continue
			}
			end := matchingBrace(toks, open)
			if end < 0 {
				si.catalogDynamic = append(si.catalogDynamic, "unclosed versionCatalogs block")
				return
			}
			parseVersionCatalogsBlock(toks[open+1:end], si)
			i = end
		}
	}
}

func matchingBrace(toks []token, open int) int {
	depth := 0
	for i := open; i < len(toks); i++ {
		if isPunct(toks[i], "{") {
			depth++
		} else if isPunct(toks[i], "}") {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func parseVersionCatalogsBlock(body []token, si *settingsInfo) {
	for i := 0; i < len(body); i++ {
		if body[i].kind != tIdent {
			continue
		}
		switch body[i].text {
		case "create", "register":
			// create("name") { from(files("gradle/foo.versions.toml")) }
			if i+3 >= len(body) || !isPunct(body[i+1], "(") || body[i+2].kind != tStr || body[i+2].dyn || !isPunct(body[i+3], ")") {
				si.catalogDynamic = append(si.catalogDynamic, "non-literal versionCatalogs."+body[i].text)
				return
			}
			name := body[i+2].text
			if i+4 >= len(body) || !isPunct(body[i+4], "{") {
				si.catalogDynamic = append(si.catalogDynamic, "versionCatalogs."+body[i].text+"("+name+") without block")
				return
			}
			end := matchingBrace(body, i+4)
			if end < 0 {
				si.catalogDynamic = append(si.catalogDynamic, "unclosed versionCatalogs."+body[i].text+" block")
				return
			}
			if !parseCatalogEntryBlock(name, body[i+5:end], si) {
				return
			}
			i = end
		case "named", "maybeCreate", "configureEach", "all":
			si.catalogDynamic = append(si.catalogDynamic, "dynamic versionCatalogs."+body[i].text)
			return
		default:
			// Groovy shorthand: `testLibs { from(files("gradle/test.versions.toml")) }`
			if i+1 < len(body) && isPunct(body[i+1], "{") {
				name := body[i].text
				end := matchingBrace(body, i+1)
				if end < 0 {
					si.catalogDynamic = append(si.catalogDynamic, "unclosed catalog block "+name)
					return
				}
				if !parseCatalogEntryBlock(name, body[i+2:end], si) {
					return
				}
				i = end
			}
		}
	}
}

func parseCatalogEntryBlock(name string, blk []token, si *settingsInfo) bool {
	// Only accept literal `from(files("..."))` (or Groovy `from files('...')`). Anything else (inline version/library/bundle/plugin
	// mutations or external `from("g:a:v")`) marks catalogDynamic fail-closed.
	foundFile := false
	for i := 0; i < len(blk); i++ {
		if blk[i].kind != tIdent {
			continue
		}
		switch blk[i].text {
		case "from":
			j := i + 1
			if j < len(blk) && isPunct(blk[j], "(") {
				j++
			}
			if j+2 < len(blk) && isIdent(blk[j], "files") && isPunct(blk[j+1], "(") &&
				blk[j+2].kind == tStr && !blk[j+2].dyn && j+3 < len(blk) && isPunct(blk[j+3], ")") {
				rel, ok := stripRootDir(blk[j+2].text)
				if !ok || strings.Contains(rel, "..") {
					si.catalogDynamic = append(si.catalogDynamic, "non-local catalog file in "+name)
					return false
				}
				if si.catalogFiles == nil {
					si.catalogFiles = map[string]string{}
				}
				si.catalogFiles[cleanRel(rel)] = name
				foundFile = true
				i = j + 3
				continue
			}
			si.catalogDynamic = append(si.catalogDynamic, "non-literal versionCatalogs from(...) in "+name)
			return false
		case "version", "library", "bundle", "plugin", "alias":
			si.catalogDynamic = append(si.catalogDynamic, "inline catalog definition in settings ("+name+")")
			return false
		}
	}
	if !foundFile {
		si.catalogDynamic = append(si.catalogDynamic, "catalog "+name+" has no static files(...) source")
		return false
	}
	return true
}

func scriptHasRootSharedPlugins(src string, kotlin bool) bool {
	toks, ok := lexGradle(src, kotlin)
	if !ok {
		return true
	}
	for i, tk := range toks {
		if tk.kind == tIdent && (tk.text == "plugins" || tk.text == "buildscript") && i+1 < len(toks) && isPunct(toks[i+1], "{") {
			return true
		}
	}
	return false
}

func isGradleLogicSource(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".gradle", ".kts", ".kt", ".java", ".groovy":
		return true
	}
	return false
}

// classifyGradleCatalog performs structural alias diffing on a Gradle version catalog TOML file.
// It widens only the subprojects referencing a changed alias (with Seeds so downstream project dependents follow),
// and fails closed to the full Gradle root on parse errors, dynamic versionCatalogs usage, buildSrc/build-logic
// convention plugin references, or unreadable scripts.
func (e *Eco) classifyGradleCatalog(p, dir string, models []*gradleModel, base, head tree.Tree) ([]model.Widening, bool) {
	var builds []*gbuild
	var buildTrees []tree.Tree
	var buildModels []*gradleModel
	rootScope := ""
	for _, m := range models {
		if gb := m.rootAbove(dir); gb != nil {
			builds = append(builds, gb)
			buildTrees = append(buildTrees, m.t)
			buildModels = append(buildModels, m)
			if rootScope == "" {
				rootScope = gb.scope()
			} else {
				rootScope = commonDir([]string{rootScope, gb.scope()})
			}
		}
	}
	if len(builds) == 0 {
		return nil, false
	}
	fallback := func(why string) ([]model.Widening, bool) {
		return []model.Widening{scopeWiden(model.ReasonGlobalInput, p, rootScope, "version catalog changed ("+why+"): widening entire Gradle build")}, true
	}

	if base == nil || head == nil || !base.Has(p) || !head.Has(p) {
		return fallback("added or removed")
	}
	bb, err1 := base.Read(p)
	hb, err2 := head.Read(p)
	if err1 != nil || err2 != nil {
		return fallback("unreadable catalog file")
	}
	bcat, err := parseVersionCatalog(bb)
	if err != nil {
		return fallback("base parse error: " + err.Error())
	}
	hcat, err := parseVersionCatalog(hb)
	if err != nil {
		return fallback("head parse error: " + err.Error())
	}
	diff, ok := diffVersionCatalogs(bcat, hcat)
	if !ok {
		return fallback("catalog metadata changed")
	}
	if diff.empty() {
		return nil, true
	}

	// Determine the catalog accessor name across base & head builds.
	catalogName := ""
	for _, gb := range builds {
		if len(gb.dynamic) > 0 {
			return fallback("dynamic Gradle build structure")
		}
		if len(gb.catalogDynamic) > 0 {
			return fallback(gb.catalogDynamic[0])
		}
		relP := p
		if gb.dir != "." {
			relP = strings.TrimPrefix(p, gb.dir+"/")
		}
		name := ""
		if n, ok := gb.catalogFiles[relP]; ok {
			name = n
		} else if relP == "gradle/libs.versions.toml" {
			name = gb.defaultCatalogName
			if name == "" {
				name = "libs"
			}
		} else {
			return fallback("custom catalog " + relP + " is not statically mapped in settings")
		}
		if catalogName != "" && catalogName != name {
			return fallback("catalog accessor renamed (" + catalogName + " -> " + name + ")")
		}
		catalogName = name
	}

	matchedDir := map[string]bool{}
	seedsByDir := map[string][]string{}
	addProj := func(gb *gbuild, pr *gproj) {
		matchedDir[pr.dir] = true
		node := Node(UnitID(RunnerGradle, gb.dir, pr.path))
		if !slices.Contains(seedsByDir[pr.dir], node) {
			seedsByDir[pr.dir] = append(seedsByDir[pr.dir], node)
		}
	}

	scanFile := func(t tree.Tree, fp string, inSettings bool) (hit bool, dynWhy string) {
		src, ok := readScript(t, fp)
		if !ok {
			return false, "unreadable script " + fp
		}
		return scanCatalogRefs(src, strings.HasSuffix(fp, ".kts") || strings.HasSuffix(fp, ".kt"), catalogName, diff, inSettings)
	}

	// Scan build-wide scripts (settings, buildSrc/, build-logic/, included builds) and every subproject script on both trees.
	for bi, gb := range builds {
		t := buildTrees[bi]
		m := buildModels[bi]

		// 1. Settings scripts.
		for _, sp := range gb.scripts {
			hit, dyn := scanFile(t, sp, true)
			if dyn != "" {
				return fallback(sp + ": " + dyn)
			}
			if hit {
				return fallback("settings script " + sp + " references changed catalog alias")
			}
		}

		// 2. buildSrc/** and build-logic/** convention plugins / build logic.
		for _, f := range t.Files() {
			if !eco.Within(f, gb.dir) || !isGradleLogicSource(f) {
				continue
			}
			rel := f
			if gb.dir != "." {
				rel = strings.TrimPrefix(f, gb.dir+"/")
			}
			if !strings.HasPrefix(rel, "buildSrc/") && !strings.HasPrefix(rel, "build-logic/") {
				continue
			}
			if hasPathSeg(rel, "build") || hasPathSeg(rel, ".gradle") {
				continue
			}
			hit, dyn := scanFile(t, f, false)
			if dyn != "" {
				return fallback(f + ": " + dyn)
			}
			if hit {
				return fallback("convention plugin / build logic " + f + " references changed catalog alias")
			}
		}

		// 3. Included builds (composite builds / plugin builds).
		for _, ib := range gb.included {
			for _, sp := range ib.scripts {
				hit, dyn := scanFile(t, sp, true)
				if dyn != "" || hit {
					return fallback("included build " + ib.dir + " references catalog")
				}
			}
			for _, pr := range ib.order {
				if pr.script == "" {
					continue
				}
				hit, dyn := scanFile(t, pr.script, false)
				if dyn != "" || hit {
					return fallback("included build " + ib.dir + " script " + pr.script + " references catalog")
				}
			}
		}

		// 4. Every project in gb.order (plus any literal `apply from:` scripts it pulls in).
		for _, pr := range gb.order {
			if pr.script == "" {
				continue
			}
			// Collect pr.script + applied scripts (up to depth 3).
			scriptsToScan := []string{pr.script}
			seenScript := map[string]bool{pr.script: true}
			queue := []string{pr.script}
			for depth := 0; depth < 3 && len(queue) > 0; depth++ {
				var next []string
				for _, cur := range queue {
					csr := m.scriptRefs(cur)
					for _, r := range csr.refs {
						if r.kind == refUnplaceable && strings.Contains(r.val, "apply from") {
							return fallback(cur + ": " + r.val)
						}
						if r.kind != refApply {
							continue
						}
						baseDir := path.Dir(cur)
						if r.rootRel {
							baseDir = gb.dir
						}
						target := path.Join(baseDir, r.val)
						if !t.Has(target) {
							return fallback(cur + ": applied script " + target + " missing")
						}
						if !seenScript[target] {
							seenScript[target] = true
							scriptsToScan = append(scriptsToScan, target)
							next = append(next, target)
						}
					}
				}
				queue = next
			}

			projHit := false
			for _, sp := range scriptsToScan {
				hit, dyn := scanFile(t, sp, false)
				if dyn != "" {
					return fallback(sp + ": " + dyn)
				}
				if hit {
					projHit = true
				}
			}
			if !projHit {
				continue
			}
			// Check whether pr.script or any applied script configures other projects or root shared plugins.
			for _, sp := range scriptsToScan {
				if m.cross[sp] != "" {
					return fallback("shared build script " + sp + " references changed catalog alias")
				}
				for _, cfg := range m.scriptRefs(sp).configures {
					switch cfg.kind {
					case scopeBuild, scopeAll, scopeSub:
						return fallback("cross-project script " + sp + " references changed catalog alias")
					case scopeProject:
						if target := gb.projects[normProjectPath(cfg.arg)]; target != nil {
							addProj(gb, target)
						} else {
							return fallback("script " + sp + " configures unknown project " + cfg.arg)
						}
					}
				}
			}
			if pr.path == ":" && len(gb.order) > 1 {
				src, _ := readScript(t, pr.script)
				if len(diff.plugins) > 0 || scriptHasRootSharedPlugins(src, strings.HasSuffix(pr.script, ".kts")) {
					return fallback("root build script " + pr.script + " references changed catalog alias")
				}
			}
			addProj(gb, pr)
		}
	}

	if len(matchedDir) == 0 {
		return nil, true
	}
	dirs := make([]string, 0, len(matchedDir))
	for d := range matchedDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	summary := diff.summary()
	out := make([]model.Widening, 0, len(dirs))
	for _, d := range dirs {
		seeds := seedsByDir[d]
		sort.Strings(seeds)
		out = append(out, model.Widening{
			Tier:   model.TierModule,
			Reason: model.ReasonManifestChanged,
			Path:   p,
			Scope:  d,
			Eco:    Name,
			Exact:  true,
			Seeds:  seeds,
			Detail: "version catalog alias changed (" + summary + ")",
		})
	}
	return out, true
}
