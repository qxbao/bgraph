package elixir

import (
	"path"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco"
	exscan "github.com/qxbao/bgraph/internal/scan/elixir"
	"github.com/qxbao/bgraph/internal/tree"
)

type mixDep struct {
	name       string
	inUmbrella bool
	path       string
	external   bool
}

type project struct {
	dir             string
	manifestPath    string
	app             string
	appsPath        string   // non-empty for umbrella roots (e.g. "apps")
	umbrellaRoot    string   // non-empty for umbrella child apps
	testPaths       []string // relative to dir; default ["test"]
	testPattern     string   // default "*_test.exs"
	elixircPaths    []string // extra elixirc dirs parsed if literal
	configPath      string   // repo-relative config file path (default joinDir(dir, "config/config.exs"))
	lockfilePath    string   // repo-relative lockfile path (default joinDir(dir, "mix.lock"))
	deps            []mixDep
	hasExternalDeps bool
	opaque          string // non-empty when mix.exs cannot be statically interpreted
}

type repo struct {
	projs       map[string]*project            // project dir → project
	umbrellaOf  map[string][]string            // umbrella root dir → sorted child app dirs
	appInUmb    map[string]map[string][]string // umbrella root → app name → child dirs
	lockOwners  map[string][]string            // repo-relative lockfile path → project dirs
	cfgFiles    map[string][]string            // exact repo-relative config_path file → project dirs
	cfgDirOwner map[string][]string            // repo-relative dedicated config dir → project dirs
	foreign     map[string]bool                // dirs holding another ecosystem's manifest
	exDirs      map[string]bool                // dirs having an .ex/.exs file below them
}

// skipPath reports build artifacts, caches, and dependency directories that are never repository code.
func skipPath(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "_build", "deps", ".elixir_ls", ".git", "node_modules", ".mix", ".hex":
			return true
		}
	}
	return false
}

// underDataDir reports whether p sits inside a test or fixture directory where a mix.exs is test data, not a project.
func underDataDir(p string) bool {
	dir := path.Dir(p)
	if dir == "." || dir == "" {
		return false
	}
	for _, seg := range strings.Split(dir, "/") {
		switch seg {
		case "test", "tests", "fixtures", "fixture", "tmp", "priv":
			return true
		}
	}
	return false
}

func loadRepo(t tree.Tree) *repo {
	repoLoads.Add(1)
	if t == nil {
		return nil
	}
	var manifests []string
	for _, f := range t.Files() {
		if skipPath(f) {
			continue
		}
		if path.Base(f) == "mix.exs" && !underDataDir(f) {
			manifests = append(manifests, f)
		}
	}
	if len(manifests) == 0 {
		return nil
	}
	slices.Sort(manifests)
	r := &repo{
		projs:       map[string]*project{},
		umbrellaOf:  map[string][]string{},
		appInUmb:    map[string]map[string][]string{},
		lockOwners:  map[string][]string{},
		cfgFiles:    map[string][]string{},
		cfgDirOwner: map[string][]string{},
		foreign:     map[string]bool{},
		exDirs:      map[string]bool{},
	}
	for _, f := range t.Files() {
		if skipPath(f) {
			continue
		}
		base := path.Base(f)
		dir := path.Dir(f)
		if foreignManifests[base] || strings.HasSuffix(base, ".csproj") || strings.HasSuffix(base, ".fsproj") {
			r.foreign[dir] = true
		}
		if isElixirFile(f) {
			for d := dir; !r.exDirs[d]; d = path.Dir(d) {
				r.exDirs[d] = true
				if d == "." || d == "" || d == "/" {
					break
				}
			}
		}
	}
	for _, mf := range manifests {
		dir := path.Dir(mf)
		src, err := t.Read(mf)
		p := parseMixExs(dir, mf, src, err)
		r.projs[dir] = p
	}
	// Wire umbrella roots to child apps.
	dirs := sortedKeys(r.projs)
	for _, d := range dirs {
		p := r.projs[d]
		if p.appsPath == "" {
			continue
		}
		appsBase := joinDir(d, p.appsPath)
		for _, cd := range dirs {
			if cd == d {
				continue
			}
			// Direct child of appsBase (e.g. apps/core under . with apps_path: "apps").
			if path.Dir(cd) == appsBase {
				child := r.projs[cd]
				child.umbrellaRoot = d
				r.umbrellaOf[d] = append(r.umbrellaOf[d], cd)
				if child.app != "" {
					if r.appInUmb[d] == nil {
						r.appInUmb[d] = map[string][]string{}
					}
					r.appInUmb[d][child.app] = append(r.appInUmb[d][child.app], cd)
				}
			}
		}
	}
	// Index lockfile and config directory ownership.
	for _, d := range dirs {
		p := r.projs[d]
		if p.lockfilePath != "" {
			r.lockOwners[p.lockfilePath] = append(r.lockOwners[p.lockfilePath], d)
		}
		if p.configPath != "" {
			if !slices.Contains(r.cfgFiles[p.configPath], d) {
				r.cfgFiles[p.configPath] = append(r.cfgFiles[p.configPath], d)
			}
			cdir := path.Dir(p.configPath)
			if cdir != "." && cdir != d && !slices.Contains(r.cfgDirOwner[cdir], d) {
				r.cfgDirOwner[cdir] = append(r.cfgDirOwner[cdir], d)
			}
		}
		// Always register each project's own config/ directory.
		ownCfg := joinDir(d, "config")
		if !slices.Contains(r.cfgDirOwner[ownCfg], d) {
			r.cfgDirOwner[ownCfg] = append(r.cfgDirOwner[ownCfg], d)
		}
		ownLock := joinDir(d, "mix.lock")
		if !slices.Contains(r.lockOwners[ownLock], d) {
			r.lockOwners[ownLock] = append(r.lockOwners[ownLock], d)
		}
	}
	return r
}

func (r *repo) nearest(dir string) *project {
	if r == nil {
		return nil
	}
	for d := path.Clean(dir); ; d = path.Dir(d) {
		if p, ok := r.projs[d]; ok {
			return p
		}
		if d == "." || d == "" || d == "/" {
			return nil
		}
	}
}

// inElixir reports whether f inside projDir is NOT inside a foreign-manifest subtree with no Elixir files.
func (r *repo) inElixir(f, projDir string) bool {
	if r == nil {
		return false
	}
	for d := path.Dir(f); eco.Within(d, projDir); d = path.Dir(d) {
		if r.foreign[d] && !r.exDirs[d] {
			return false
		}
		if d == projDir || d == "." || d == "" {
			break
		}
	}
	return true
}

// visibleProjects returns the sorted list of project directories whose modules are visible to p
// (p itself plus transitive in_umbrella and path dependencies, plus umbrella children for an umbrella root).
func (r *repo) visibleProjects(p *project) []string {
	seen := map[string]bool{p.dir: true}
	queue := []string{p.dir}
	for len(queue) > 0 {
		curDir := queue[0]
		queue = queue[1:]
		cur := r.projs[curDir]
		if cur == nil {
			continue
		}
		if cur.appsPath != "" {
			for _, child := range r.umbrellaOf[curDir] {
				if !seen[child] {
					seen[child] = true
					queue = append(queue, child)
				}
			}
		}
		for _, dep := range cur.deps {
			if dep.inUmbrella && cur.umbrellaRoot != "" {
				for _, sib := range r.appInUmb[cur.umbrellaRoot][dep.name] {
					if !seen[sib] {
						seen[sib] = true
						queue = append(queue, sib)
					}
				}
			}
			if dep.path != "" {
				target := path.Clean(joinDir(curDir, dep.path))
				if !outside(target) && r.projs[target] != nil && !seen[target] {
					seen[target] = true
					queue = append(queue, target)
				}
			}
		}
	}
	return sortedKeys(seen)
}

// directDependents returns all project dirs that directly depend on targetDir via in_umbrella or path dep.
func (r *repo) directDependents(targetDir string) []string {
	if r == nil {
		return nil
	}
	target := r.projs[targetDir]
	var out []string
	for _, d := range sortedKeys(r.projs) {
		if d == targetDir {
			continue
		}
		p := r.projs[d]
		matched := false
		for _, dep := range p.deps {
			if dep.inUmbrella && target != nil && target.app != "" && dep.name == target.app &&
				p.umbrellaRoot != "" && p.umbrellaRoot == target.umbrellaRoot {
				matched = true
				break
			}
			if dep.path != "" {
				resolved := path.Clean(joinDir(d, dep.path))
				if resolved == targetDir {
					matched = true
					break
				}
			}
		}
		if matched {
			out = append(out, d)
		}
	}
	return out
}

func parseMixExs(dir, mf string, src []byte, readErr error) *project {
	p := &project{
		dir:          dir,
		manifestPath: mf,
		testPaths:    []string{"test"},
		testPattern:  "*_test.exs",
		configPath:   joinDir(dir, "config/config.exs"),
		lockfilePath: joinDir(dir, "mix.lock"),
	}
	if readErr != nil {
		p.opaque = "cannot read mix.exs: " + readErr.Error()
		return p
	}
	lx := exscan.Lex(src)
	if lx.Uncertain {
		p.opaque = "unreadable mix.exs: " + lx.UncertainReason
		return p
	}
	toks := lx.Tokens
	fnBodies := collectFnBodies(toks)

	// Extract elixirc_paths from any `def`/`defp elixirc_paths` clause.
	for _, body := range fnBodies["elixirc_paths"] {
		for j := 0; j < len(body); j++ {
			if body[j].Kind == exscan.Punct && body[j].Text == "[" {
				if list, ok := parseStringList(body, j); ok {
					for _, d := range list {
						if d != "" && d != "." && d != "lib" && !slices.Contains(p.elixircPaths, d) {
							p.elixircPaths = append(p.elixircPaths, d)
						}
					}
				}
			}
		}
	}

	// Scan `def project` clauses (or the full file if no `def project` clause was found).
	projectBodies := fnBodies["project"]
	if len(projectBodies) == 0 {
		projectBodies = [][]exscan.Token{toks}
	}
	var depsExpr []exscan.Token
	hasDepsKey := false
	for _, body := range projectBodies {
		// Only keys of the project keyword list itself count: a key inside another key's value (`docs: [deps: ...]`,
		// a tool's options) is that tool's setting. nested[k] is true when the k-th open bracket is such a value.
		var nested []bool
		insideValue := func() bool { return slices.Contains(nested, true) }
		for i := 0; i < len(body); i++ {
			tk := body[i]
			if tk.Kind == exscan.Punct {
				switch tk.Text {
				case "[", "(", "{":
					nested = append(nested, keywordValueOpen(body, i))
				case "]", ")", "}":
					if len(nested) > 0 {
						nested = nested[:len(nested)-1]
					}
				}
				continue
			}
			if tk.Kind != exscan.Word || i+2 >= len(body) || body[i+1].Kind != exscan.Punct || body[i+1].Text != ":" {
				continue
			}
			if insideValue() {
				continue
			}
			key := tk.Text
			valIdx := skipNewlines(body, i+2)
			if valIdx >= len(body) {
				continue
			}
			switch key {
			case "app":
				if p.app == "" && body[valIdx].Kind == exscan.Atom && body[valIdx].Decoded != "" {
					p.app = body[valIdx].Decoded
				}
			case "apps_path":
				if body[valIdx].Kind == exscan.String && !exscan.HasInterpolation(body[valIdx].Text) && body[valIdx].Decoded != "" {
					p.appsPath = path.Clean(body[valIdx].Decoded)
				} else if p.opaque == "" {
					p.opaque = "computed apps_path in mix.exs"
				}
			case "test_paths":
				list, ok := parseStringList(body, valIdx)
				if ok && len(list) > 0 {
					p.testPaths = list
				} else if p.opaque == "" {
					p.opaque = "computed test_paths in mix.exs"
				}
			case "test_pattern":
				if body[valIdx].Kind == exscan.String && !exscan.HasInterpolation(body[valIdx].Text) && body[valIdx].Decoded != "" {
					p.testPattern = body[valIdx].Decoded
				} else if p.opaque == "" {
					p.opaque = "computed test_pattern in mix.exs"
				}
			case "config_path":
				if body[valIdx].Kind == exscan.String && !exscan.HasInterpolation(body[valIdx].Text) && body[valIdx].Decoded != "" {
					if cp := path.Clean(joinDir(dir, body[valIdx].Decoded)); !outside(cp) {
						p.configPath = cp
					}
				}
			case "lockfile":
				if body[valIdx].Kind == exscan.String && !exscan.HasInterpolation(body[valIdx].Text) && body[valIdx].Decoded != "" {
					if lp := path.Clean(joinDir(dir, body[valIdx].Decoded)); !outside(lp) {
						p.lockfilePath = lp
					}
				}
			case "elixirc_paths":
				if list, ok := parseStringList(body, valIdx); ok {
					for _, d := range list {
						if d != "" && d != "." && d != "lib" && !slices.Contains(p.elixircPaths, d) {
							p.elixircPaths = append(p.elixircPaths, d)
						}
					}
				}
			case "deps":
				hasDepsKey = true
				valEnd := keywordValueEnd(body, valIdx)
				depsExpr = body[valIdx:valEnd]
			}
		}
	}

	if hasDepsKey && p.opaque == "" {
		if !evalDepsExpr(depsExpr, fnBodies, map[string]bool{}, p) {
			if p.opaque == "" {
				p.opaque = "computed deps in mix.exs"
			}
		}
	}
	return p
}

// collectFnBodies maps every `def`/`defp` name in toks to its clause body token slices.
func collectFnBodies(toks []exscan.Token) map[string][][]exscan.Token {
	bodies := map[string][][]exscan.Token{}
	for i := 0; i < len(toks); i++ {
		if toks[i].Kind != exscan.Word || (toks[i].Text != "def" && toks[i].Text != "defp") {
			continue
		}
		if i+1 >= len(toks) || toks[i+1].Kind != exscan.Word {
			continue
		}
		fnName := toks[i+1].Text
		if doColon := findMixInlineDoColon(toks, i+2); doColon >= 0 {
			start := doColon + 2
			end := findMixInlineEnd(toks, start)
			bodies[fnName] = append(bodies[fnName], toks[start:end])
			i = end - 1
			continue
		}
		if doIdx := findMixBlockDo(toks, i+2); doIdx >= 0 {
			endIdx := findMatchingEnd(toks, doIdx+1)
			bodies[fnName] = append(bodies[fnName], toks[doIdx+1:endIdx])
			i = endIdx
		}
	}
	return bodies
}

func findMixInlineDoColon(toks []exscan.Token, from int) int {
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

func findMixInlineEnd(toks []exscan.Token, start int) int {
	depth := 0
	for i := start; i < len(toks); i++ {
		tk := toks[i]
		if tk.Kind == exscan.Punct {
			switch tk.Text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				if depth == 0 {
					return i
				}
				depth--
			case ";":
				if depth == 0 {
					return i
				}
			}
		}
		if depth == 0 && (tk.Kind == exscan.Newline || (tk.Kind == exscan.Word && tk.Text == "end")) {
			return i
		}
	}
	return len(toks)
}

func findMixBlockDo(toks []exscan.Token, from int) int {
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
		if toks[i].Kind != exscan.Word {
			continue
		}
		if i > 0 && toks[i-1].Kind == exscan.Punct && (toks[i-1].Text == "." || toks[i-1].Text == "%") {
			continue
		}
		if i+1 < len(toks) && toks[i+1].Kind == exscan.Punct && toks[i+1].Text == ":" {
			continue
		}
		switch toks[i].Text {
		case "fn":
			depth++
		case "do":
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

// keywordValueEnd returns the index immediately after a keyword value inside `[key: val, ...]`.
func keywordValueEnd(toks []exscan.Token, start int) int {
	depth := 0
	for i := start; i < len(toks); i++ {
		tk := toks[i]
		if tk.Kind == exscan.Punct {
			switch tk.Text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				if depth == 0 {
					return i
				}
				depth--
			case ",":
				if depth == 0 {
					return i
				}
			}
		}
	}
	return len(toks)
}

func trimMixNewlines(toks []exscan.Token) []exscan.Token {
	for len(toks) > 0 && toks[0].Kind == exscan.Newline {
		toks = toks[1:]
	}
	for len(toks) > 0 && toks[len(toks)-1].Kind == exscan.Newline {
		toks = toks[:len(toks)-1]
	}
	return toks
}

// evalDepsExpr strictly evaluates a Mix deps expression (literal list `[...]` or `++`-joined lists / local helper calls).
// Returns false if any sub-expression cannot be statically proven to be literal dependency tuples.
func evalDepsExpr(expr []exscan.Token, fnBodies map[string][][]exscan.Token, visited map[string]bool, p *project) bool {
	expr = trimMixNewlines(expr)
	if len(expr) == 0 {
		return false
	}
	// Strip outer matching parentheses `(expr)`.
	for len(expr) >= 2 && expr[0].Kind == exscan.Punct && expr[0].Text == "(" && matchingBracketIdx(expr, 0) == len(expr)-1 {
		expr = trimMixNewlines(expr[1 : len(expr)-1])
	}
	if len(expr) == 0 {
		return false
	}
	terms := splitConcatOps(expr)
	if len(terms) == 0 {
		return false
	}
	for _, term := range terms {
		term = trimMixNewlines(term)
		if len(term) == 0 {
			return false
		}
		for len(term) >= 2 && term[0].Kind == exscan.Punct && term[0].Text == "(" && matchingBracketIdx(term, 0) == len(term)-1 {
			term = trimMixNewlines(term[1 : len(term)-1])
		}
		if len(term) == 0 {
			return false
		}
		// Term A: literal list `[ ... ]`.
		if term[0].Kind == exscan.Punct && term[0].Text == "[" && matchingBracketIdx(term, 0) == len(term)-1 {
			if !parseStrictDepList(term[1:len(term)-1], fnBodies, p) {
				return false
			}
			continue
		}
		// Term B: local helper call `deps()` / `extra_deps(Mix.env())`.
		if term[0].Kind == exscan.Word {
			okCall := len(term) == 1 || (len(term) >= 3 && term[1].Kind == exscan.Punct && term[1].Text == "(" && matchingBracketIdx(term, 1) == len(term)-1)
			if !okCall {
				return false
			}
			fnName := term[0].Text
			clauses := fnBodies[fnName]
			if len(clauses) == 0 || visited[fnName] {
				return false
			}
			visited[fnName] = true
			for _, cl := range clauses {
				if !evalDepsExpr(cl, fnBodies, visited, p) {
					delete(visited, fnName)
					return false
				}
			}
			delete(visited, fnName)
			continue
		}
		// Anything else (`SharedDeps.list()`, `@deps`, `if ...`, etc.) is computed → fail closed.
		return false
	}
	return true
}

func matchingBracketIdx(toks []exscan.Token, openIdx int) int {
	open := toks[openIdx].Text
	var closeCh string
	switch open {
	case "(":
		closeCh = ")"
	case "[":
		closeCh = "]"
	case "{":
		closeCh = "}"
	default:
		return -1
	}
	depth := 1
	for i := openIdx + 1; i < len(toks); i++ {
		if toks[i].Kind == exscan.Punct {
			if toks[i].Text == open {
				depth++
			} else if toks[i].Text == closeCh {
				depth--
				if depth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

// splitConcatOps splits expr at top-level `++` list concatenation operators.
func splitConcatOps(expr []exscan.Token) [][]exscan.Token {
	var parts [][]exscan.Token
	start, depth := 0, 0
	for i := 0; i < len(expr); i++ {
		tk := expr[i]
		if tk.Kind == exscan.Punct {
			switch tk.Text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case "+":
				if depth == 0 && i+1 < len(expr) && expr[i+1].Kind == exscan.Punct && expr[i+1].Text == "+" {
					parts = append(parts, expr[start:i])
					start = i + 2
					i++
				}
			}
		}
	}
	parts = append(parts, expr[start:])
	return parts
}

func parseStrictDepList(inner []exscan.Token, fnBodies map[string][][]exscan.Token, p *project) bool {
	// Split top-level comma-separated elements inside `[...]`.
	var elems [][]exscan.Token
	start, depth := 0, 0
	for i, tk := range inner {
		if tk.Kind == exscan.Punct {
			switch tk.Text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case ",":
				if depth == 0 {
					if part := trimMixNewlines(inner[start:i]); len(part) > 0 {
						elems = append(elems, part)
					}
					start = i + 1
				}
			}
		}
	}
	if tail := trimMixNewlines(inner[start:]); len(tail) > 0 {
		elems = append(elems, tail)
	}
	for _, el := range elems {
		if el[0].Kind != exscan.Punct || el[0].Text != "{" {
			return false
		}
		dep, endIdx, dynPath, ok := parseDepTuple(el, 0, fnBodies)
		if !ok || endIdx != len(el)-1 {
			return false
		}
		if dynPath {
			p.opaque = "computed path dependency in mix.exs"
			return false
		}
		p.deps = append(p.deps, dep)
		if dep.external {
			p.hasExternalDeps = true
		}
	}
	return true
}

func skipNewlines(toks []exscan.Token, i int) int {
	for i < len(toks) && toks[i].Kind == exscan.Newline {
		i++
	}
	return i
}

func parseStringList(toks []exscan.Token, i int) ([]string, bool) {
	if i >= len(toks) || toks[i].Kind != exscan.Punct || toks[i].Text != "[" {
		return nil, false
	}
	var out []string
	j := i + 1
	for j < len(toks) {
		if toks[j].Kind == exscan.Newline || (toks[j].Kind == exscan.Punct && toks[j].Text == ",") {
			j++
			continue
		}
		if toks[j].Kind == exscan.Punct && toks[j].Text == "]" {
			return out, true
		}
		if toks[j].Kind == exscan.String && !exscan.HasInterpolation(toks[j].Text) && toks[j].Decoded != "" {
			out = append(out, path.Clean(toks[j].Decoded))
			j++
			continue
		}
		return nil, false
	}
	return nil, false
}

// parseDepTuple parses `{:dep, "~> 1.0"}`, `{:core, in_umbrella: true}`, `{:local, path: "../local", ...}`, and
// `{:dep, version()}` where every clause of the local helper version is a plain string (plug: a requirement chosen by an
// environment variable), which cannot make it a local dependency.
func parseDepTuple(toks []exscan.Token, openIdx int, fnBodies map[string][][]exscan.Token) (dep mixDep, closeIdx int, dynPath bool, ok bool) {
	j := skipNewlines(toks, openIdx+1)
	if j >= len(toks) || toks[j].Kind != exscan.Atom || toks[j].Decoded == "" {
		return mixDep{}, openIdx, false, false
	}
	name := toks[j].Decoded
	j = skipNewlines(toks, j+1)
	if j >= len(toks) || toks[j].Kind != exscan.Punct || toks[j].Text != "," {
		return mixDep{}, openIdx, false, false
	}
	// Find matching closing `}` at depth 1.
	depth := 1
	end := -1
	for k := j + 1; k < len(toks); k++ {
		if toks[k].Kind == exscan.Punct {
			switch toks[k].Text {
			case "{":
				depth++
			case "}":
				depth--
				if depth == 0 {
					end = k
				}
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return mixDep{}, openIdx, false, false
	}
	// Inspect top-level items inside the tuple (excluding nested maps/tuples/lists other than keyword opts).
	dep = mixDep{name: name}
	hasLocalOrDepMarker := false
	inner := toks[j+1 : end]
	if len(inner) > 0 {
		first := skipNewlines(inner, 0)
		if first < len(inner) && inner[first].Kind == exscan.String {
			// `{:pkg, "~> 1.0", ...}` — version requirement implies a Mix dep tuple.
			hasLocalOrDepMarker = true
		} else if first < len(inner) && stringHelperCall(inner[first:], fnBodies) {
			hasLocalOrDepMarker = true
		}
	}
	for k := 0; k < len(inner); k++ {
		if inner[k].Kind == exscan.Word && k+2 < len(inner) && inner[k+1].Kind == exscan.Punct && inner[k+1].Text == ":" {
			key := inner[k].Text
			v := skipNewlines(inner, k+2)
			if v >= len(inner) {
				continue
			}
			switch key {
			case "in_umbrella":
				hasLocalOrDepMarker = true
				if inner[v].Kind == exscan.Word && inner[v].Text == "true" {
					dep.inUmbrella = true
				}
			case "path":
				hasLocalOrDepMarker = true
				if inner[v].Kind == exscan.String && !exscan.HasInterpolation(inner[v].Text) && inner[v].Decoded != "" {
					dep.path = inner[v].Decoded
				} else {
					dynPath = true
				}
			case "git", "github", "hex", "organization", "only", "runtime", "override", "optional", "env":
				hasLocalOrDepMarker = true
			}
		}
	}
	if !hasLocalOrDepMarker {
		return mixDep{}, openIdx, false, false
	}
	if !dep.inUmbrella && dep.path == "" {
		dep.external = true
	}
	return dep, end, dynPath, true
}

// stringHelperCall reports whether toks starts with a call of a local zero-argument helper (`name()` or `name`) that ends
// the tuple element and whose every clause body is one plain (non-interpolated) string.
func stringHelperCall(toks []exscan.Token, fnBodies map[string][][]exscan.Token) bool {
	if len(toks) == 0 || toks[0].Kind != exscan.Word {
		return false
	}
	n := 1
	if len(toks) >= 3 && toks[1].Kind == exscan.Punct && toks[1].Text == "(" && toks[2].Kind == exscan.Punct && toks[2].Text == ")" {
		n = 3
	}
	if rest := skipNewlines(toks, n); rest < len(toks) && (toks[rest].Kind != exscan.Punct || toks[rest].Text != ",") {
		return false
	}
	clauses := fnBodies[toks[0].Text]
	if len(clauses) == 0 {
		return false
	}
	for _, cl := range clauses {
		cl = trimMixNewlines(cl)
		if len(cl) != 1 || cl[0].Kind != exscan.String || exscan.HasInterpolation(cl[0].Text) {
			return false
		}
	}
	return true
}

// canonicalFingerprint returns a normalized token fingerprint of Elixir source ignoring comments and blank lines.
// Returns ("", false) if the file cannot be lexed cleanly (fail-closed).
func canonicalFingerprint(src []byte) (string, bool) {
	lx := exscan.Lex(src)
	if lx.Uncertain {
		return "", false
	}
	var sb strings.Builder
	prevNL := true // trim leading newlines
	for _, tk := range lx.Tokens {
		if tk.Kind == exscan.Newline {
			if !prevNL {
				sb.WriteByte('\n')
				prevNL = true
			}
			continue
		}
		prevNL = false
		sb.WriteByte(byte('0' + tk.Kind))
		sb.WriteByte(':')
		sb.WriteString(tk.Text)
		sb.WriteByte('\x00')
	}
	return strings.TrimRight(sb.String(), "\n"), true
}

func canonicalEqual(base, head tree.Tree, f string) bool {
	if base == nil || head == nil || !base.Has(f) || !head.Has(f) {
		return false
	}
	bb, err1 := base.Read(f)
	hb, err2 := head.Read(f)
	if err1 != nil || err2 != nil {
		return false
	}
	fb, ok1 := canonicalFingerprint(bb)
	fh, ok2 := canonicalFingerprint(hb)
	return ok1 && ok2 && fb == fh
}

func outside(p string) bool {
	return p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/")
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// matchTestPattern matches a file basename against a Mix test_pattern (default "*_test.exs").
func matchTestPattern(pattern, base string) bool {
	ok, err := path.Match(pattern, base)
	return err == nil && ok
}

// keywordValueOpen reports whether the bracket at toks[i] opens the value of a keyword key (`docs: [`, `opts: %{`),
// other than `do:` (the body of an inline `def`).
func keywordValueOpen(toks []exscan.Token, i int) bool {
	j := i - 1
	if j >= 0 && toks[i].Text == "{" && toks[j].Kind == exscan.Punct && toks[j].Text == "%" {
		j--
	}
	for j >= 0 && toks[j].Kind == exscan.Newline {
		j--
	}
	if j < 1 || toks[j].Kind != exscan.Punct || toks[j].Text != ":" {
		return false
	}
	return toks[j-1].Kind == exscan.Word && toks[j-1].Text != "do"
}
