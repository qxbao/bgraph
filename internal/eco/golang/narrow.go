package golang

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
	goscan "github.com/qxbao/bgraph/internal/scan/golang"
	"github.com/qxbao/bgraph/internal/tree"
)

var _ eco.Narrower = (*Eco)(nil)

// NarrowChange implements strictly fail-closed pure-Go diff-hunk-to-symbol narrowing for modified non-test .go files.
//
// Invariants:
//   - O(1) fast-return on non-Go files, _test.go files, and packages with zero downstream EdgeImport dependents.
//   - Gate 1 (file diff): both base and head parse cleanly via go/parser with identical package name, imports, build
//     constraints, //go:embed/compiler directives, init() functions, package-level var/const initializers, type and
//     method declarations; zero cgo/reflect/unsafe/plugin///go:linkname///line directives; and every pure-Go Myers
//     line diff hunk falls strictly inside non-method top-level function bodies (methods are strictly refused because
//     interface satisfaction makes callers invisible by name).
//   - Gate 2 (intra-package reachability): walks all non-test .go files in P to find all exported top-level functions
//     transitively referencing any changed function; refuses if any init(), main(), package-level var initializer,
//     method, bodyless function, native asm/C file, //go:linkname, reflect/unsafe/plugin/cgo, or parse error exists.
//   - Gate 3 (downstream importers): P's own test unit (<go:P>) and all non-EdgeImport / hidden-package dependents
//     always stay selected. Direct EdgeImport dependents (<golib:Q> or <go:Q>) are pruned only when every non-excluded
//     .go file of that node parses cleanly and provably uses no dot-import, //go:linkname, cgo, unsafe, (for Case B:
//     reflect, plugin, or any identifier in the reached exported set), and no compiled native asm/C file.
func (e *Eco) NarrowChange(in eco.NarrowInput) eco.NarrowResult {
	if !strings.HasSuffix(in.Path, ".go") || strings.HasSuffix(in.Path, "_test.go") {
		return eco.NarrowResult{}
	}
	if in.BaseTree == nil || in.HeadTree == nil || in.Incoming == nil {
		return eco.NarrowResult{}
	}
	pkgDir := path.Dir(in.Path)
	if !packageDirOK(pkgDir) {
		return eco.NarrowResult{}
	}
	bm, hm := e.modulesOf(in.BaseTree), e.modulesOf(in.HeadTree)
	bmod, hmod := bm.innermost(pkgDir), hm.innermost(pkgDir)
	if bmod == nil || hmod == nil || bmod.dir != hmod.dir || bmod.err != nil || hmod.err != nil {
		return eco.NarrowResult{}
	}
	if isVendorDir(strings.TrimPrefix(strings.TrimPrefix(pkgDir, hmod.dir), "/")) {
		return eco.NarrowResult{}
	}

	libNode := LibNode(pkgDir)
	ownUnit := Node(pkgDir)
	modNode := ModNode(hmod.dir)
	reached := func(n string) bool { return in.AlreadyReached != nil && in.AlreadyReached(n) }
	// The changed files already reach <golib:P> another way: skipping this file's ownership edge removes nothing.
	if reached(libNode) {
		return eco.NarrowResult{}
	}

	// Refuse if any unresolved import attaches to this package or its module node.
	for _, u := range in.Unresolved {
		if u.ScopeTier == model.TierNone {
			continue
		}
		if u.File == in.Path || u.File == libNode || u.File == ownUnit || u.File == modNode || path.Dir(u.File) == pkgDir {
			return eco.NarrowResult{}
		}
	}

	// Verify the direct ownership edge <golib:P> --implicit--> in.Path exists.
	hasOwnEdge := false
	for _, ed := range in.Incoming(in.Path) {
		if ed.From == libNode && ed.Kind == model.EdgeImplicit {
			hasOwnEdge = true
			break
		}
	}
	if !hasOwnEdge {
		return eco.NarrowResult{}
	}

	// Partition incoming edges of <golib:P> into keepAlways (own test unit, non-EdgeImport edges, hidden subpackage imports)
	// and candidate direct EdgeImport dependents (<golib:Q> or <go:Q>).
	incoming := in.Incoming(libNode)
	keepAlwaysSet := map[string]bool{}
	var keepAlways []string
	addKeepAlways := func(n string) {
		if !keepAlwaysSet[n] {
			keepAlwaysSet[n] = true
			keepAlways = append(keepAlways, n)
		}
	}
	var rawImportDeps []string
	for _, ed := range incoming {
		if ed.From == ownUnit || ed.Kind != model.EdgeImport {
			addKeepAlways(ed.From)
			continue
		}
		if _, _, ok := parseLibOrUnitNode(ed.From); !ok || !isDirectPkgImport(ed.Spec, pkgDir, bm, hm) {
			addKeepAlways(ed.From)
			continue
		}
		rawImportDeps = append(rawImportDeps, ed.From)
	}
	var importDeps []string
	seenImp := map[string]bool{}
	for _, n := range rawImportDeps {
		if keepAlwaysSet[n] || seenImp[n] {
			continue
		}
		seenImp[n] = true
		importDeps = append(importDeps, n)
	}
	// O(1) short-circuit: nothing to prune when no downstream package imports <golib:P>.
	if len(importDeps) == 0 {
		return eco.NarrowResult{}
	}
	// Every importer narrowing could prune is already reached from the changed files: skip parsing (Gates 1-3).
	if !slices.ContainsFunc(importDeps, func(n string) bool { return !reached(n) }) {
		return eco.NarrowResult{}
	}

	// Gate 1: diff in.Path and verify every hunk lies strictly inside non-method top-level function bodies.
	changedFuncs, pkgName, ok := diffChangedTopLevelFuncs(in.Path, in.BaseTree, in.HeadTree)
	if !ok {
		return eco.NarrowResult{}
	}

	// Lazily index package-owned files from the base/head Go analyses (already respects [index] exclude).
	nodeFiles := collectNodeFiles(in.Base, in.Head)

	// Gate 2: intra-package reverse identifier reachability inside P.
	exported, ok := reachableExports(pkgDir, pkgName, changedFuncs, nodeFiles[libNode], in.BaseTree, in.HeadTree)
	if !ok {
		return eco.NarrowResult{}
	}

	// Gate 3: inspect each direct EdgeImport dependent (<golib:Q> or <go:Q>).
	exportedSet := make(map[string]bool, len(exported))
	for _, name := range exported {
		exportedSet[name] = true
	}
	var keptDeps []string
	for _, depNode := range importDeps {
		if importerMayUse(depNode, nodeFiles[depNode], exportedSet, in.BaseTree, in.HeadTree, in.Scanner) {
			keptDeps = append(keptDeps, depNode)
		}
	}
	// If zero downstream importers were pruned, leave the standard graph walk and reason chains untouched.
	if len(keptDeps) == len(importDeps) {
		return eco.NarrowResult{}
	}

	var reason string
	if len(exported) == 0 {
		if len(changedFuncs) == 0 {
			reason = fmt.Sprintf("changed %s (unexported body)", in.Path)
		} else {
			reason = fmt.Sprintf("changed %s (unexported %s)", in.Path, strings.Join(changedFuncs, ", "))
		}
	} else {
		reason = fmt.Sprintf("changed %s (exported %s)", in.Path, strings.Join(exported, ", "))
	}

	slices.Sort(keepAlways)
	slices.Sort(keptDeps)
	seeds := make([]eco.NarrowSeed, 0, len(keepAlways)+len(keptDeps))
	for _, n := range keepAlways {
		r := reason
		if n == ownUnit {
			r = fmt.Sprintf("changed %s (package tests)", in.Path)
		}
		seeds = append(seeds, eco.NarrowSeed{Path: n, Reason: r})
	}
	for _, n := range keptDeps {
		seeds = append(seeds, eco.NarrowSeed{Path: n, Reason: reason})
	}
	return eco.NarrowResult{
		Narrowed: true,
		SkipEdge: eco.NarrowEdge{From: libNode, To: in.Path, Kind: model.EdgeImplicit},
		OwnUnit:  ownUnit,
		Seeds:    seeds,
	}
}

func parseLibOrUnitNode(n string) (dir string, isLib bool, ok bool) {
	if d, found := strings.CutPrefix(n, "<golib:"); found && strings.HasSuffix(d, ">") {
		return strings.TrimSuffix(d, ">"), true, true
	}
	if d, found := strings.CutPrefix(n, "<go:"); found && strings.HasSuffix(d, ">") {
		return strings.TrimSuffix(d, ">"), false, true
	}
	return "", false, false
}

func isDirectPkgImport(spec, pkgDir string, bm, hm *modules) bool {
	if spec == "" {
		return false
	}
	return slices.Contains(bm.candidates(spec), pkgDir) || slices.Contains(hm.candidates(spec), pkgDir)
}

func collectNodeFiles(as ...*eco.Analysis) map[string][]string {
	seen := map[string]map[string]bool{}
	out := map[string][]string{}
	for _, a := range as {
		if a == nil {
			continue
		}
		for _, ed := range a.Edges {
			if ed.Kind != model.EdgeImplicit || ed.Spec != "package file" {
				continue
			}
			m := seen[ed.From]
			if m == nil {
				m = map[string]bool{}
				seen[ed.From] = m
			}
			if !m[ed.To] {
				m[ed.To] = true
				out[ed.From] = append(out[ed.From], ed.To)
			}
		}
	}
	for k := range out {
		slices.Sort(out[k])
	}
	return out
}

// --- Gate 1: single-file AST + Myers line-diff body-only gate ---

type goTok struct {
	t   token.Token
	lit string
}

const goBodyPlaceholder = token.Token(-1)

type goFuncSpan struct {
	name   string
	offLo  int // byte offset of Body.Lbrace
	offHi  int // byte offset of Body.Rbrace
	lineLo int // 1-based line of Body.Lbrace
	lineHi int // 1-based line of Body.Rbrace
}

type goSide struct {
	pkgName string
	prefix  []byte
	funcs   []goFuncSpan // eligible non-method top-level functions in source order
	skel    []goTok      // tokens outside eligible function bodies (bodies replaced by placeholder), directives kept
	bodies  [][]goTok    // non-comment tokens strictly inside each eligible function body
}

var goHeaderDirective = regexp.MustCompile(`^//[a-z0-9]+:`)

func hasDirectiveWord(s, pre string) bool {
	if !strings.HasPrefix(s, pre) {
		return false
	}
	if len(s) == len(pre) {
		return true
	}
	c := s[len(pre)]
	return c == ' ' || c == '\t' || c == '\r'
}

func isLineDirective(text string) bool {
	return hasDirectiveWord(text, "//line") || hasDirectiveWord(text, "/*line")
}

func isUnsafeLinkDirective(text string) bool {
	return hasDirectiveWord(text, "//go:linkname") ||
		hasDirectiveWord(text, "//export") ||
		hasDirectiveWord(text, "//go:wasmexport") ||
		strings.HasPrefix(text, "//go:cgo_")
}

func isSkeletonDirective(text string) bool {
	return strings.HasPrefix(text, "//go:") ||
		strings.HasPrefix(text, "// +build") ||
		strings.HasPrefix(text, "//+build") ||
		isLineDirective(text) ||
		isUnsafeLinkDirective(text) ||
		hasDirectiveWord(text, "//extern") ||
		hasDirectiveWord(text, "//sys")
}

func sameGoHeader(base, head []byte) bool {
	if bytes.Equal(base, head) {
		return true
	}
	if bytes.Contains(base, []byte("+build")) || bytes.Contains(head, []byte("+build")) ||
		bytes.Contains(base, []byte("/*")) || bytes.Contains(head, []byte("/*")) {
		return false
	}
	dirs := func(src []byte) []string {
		var out []string
		for _, l := range strings.Split(string(src), "\n") {
			if l = strings.TrimSpace(l); goHeaderDirective.MatchString(l) {
				out = append(out, l)
			}
		}
		return out
	}
	return slices.Equal(dirs(base), dirs(head))
}

func isForbiddenPkgImport(spec string) bool {
	switch spec {
	case "C", "reflect", "unsafe", "plugin":
		return true
	}
	return false
}

func parseGoSide(name string, src []byte) (*goSide, bool) {
	if len(src) > goscan.MaxFileSize {
		return nil, false
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil || f == nil || f.Name == nil || f.Name.Name == "" || f.Name.Name == "main" {
		return nil, false
	}
	tf := fset.File(f.Pos())
	if tf == nil {
		return nil, false
	}
	for _, im := range f.Imports {
		if im.Path == nil {
			return nil, false
		}
		spec, err := strconv.Unquote(im.Path.Value)
		if err != nil || isForbiddenPkgImport(spec) {
			return nil, false
		}
	}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			if isLineDirective(c.Text) || isUnsafeLinkDirective(c.Text) {
				return nil, false
			}
		}
	}
	pkgOff := tf.Offset(f.Package)
	if pkgOff < 0 || pkgOff > len(src) {
		return nil, false
	}

	side := &goSide{
		pkgName: f.Name.Name,
		prefix:  src[:pkgOff],
	}
	seenFunc := map[string]bool{}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fd.Body == nil {
			return nil, false // bodyless function (assembly or //go:linkname)
		}
		if fd.Recv != nil {
			continue // methods stay verbatim in skeleton (strictly refused)
		}
		if fd.Name == nil || fd.Name.Name == "" || fd.Name.Name == "init" || fd.Name.Name == "_" || fd.Name.Name == "main" {
			continue // init(), main(), _ stay verbatim in skeleton
		}
		if seenFunc[fd.Name.Name] {
			return nil, false // duplicate top-level func name in same file
		}
		seenFunc[fd.Name.Name] = true
		lo := tf.Offset(fd.Body.Lbrace)
		hi := tf.Offset(fd.Body.Rbrace)
		if lo < 0 || hi <= lo || hi >= len(src) {
			return nil, false
		}
		if len(side.funcs) > 0 && lo <= side.funcs[len(side.funcs)-1].offHi {
			return nil, false
		}
		side.funcs = append(side.funcs, goFuncSpan{
			name:   fd.Name.Name,
			offLo:  lo,
			offHi:  hi,
			lineLo: fset.Position(fd.Body.Lbrace).Line,
			lineHi: fset.Position(fd.Body.Rbrace).Line,
		})
	}
	side.bodies = make([][]goTok, len(side.funcs))

	sfs := token.NewFileSet()
	sf := sfs.AddFile(name, -1, len(src))
	var sc scanner.Scanner
	scanFailed := false
	sc.Init(sf, src, func(token.Position, string) { scanFailed = true }, scanner.ScanComments)
	cur := 0
	for {
		pos, tok, lit := sc.Scan()
		if scanFailed {
			return nil, false
		}
		if tok == token.EOF {
			break
		}
		if tok == token.COMMENT && (isLineDirective(lit) || isUnsafeLinkDirective(lit)) {
			return nil, false
		}
		off := sf.Offset(pos)
		for cur < len(side.funcs) && off >= side.funcs[cur].offHi {
			cur++
		}
		if cur < len(side.funcs) && off > side.funcs[cur].offLo && off < side.funcs[cur].offHi {
			if tok == token.COMMENT {
				if isSkeletonDirective(lit) {
					return nil, false
				}
				continue
			}
			side.bodies[cur] = append(side.bodies[cur], goTok{tok, lit})
			continue
		}
		if tok == token.COMMENT && !isSkeletonDirective(lit) {
			continue
		}
		side.skel = append(side.skel, goTok{tok, lit})
		if cur < len(side.funcs) && off == side.funcs[cur].offLo {
			side.skel = append(side.skel, goTok{goBodyPlaceholder, ""})
		}
	}
	return side, true
}

func sameGoToks(a, b []goTok) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hunkInsideSpan(hk diffHunk, bf, hf goFuncSpan) bool {
	var baseOK bool
	if hk.b1 > hk.b0 {
		baseOK = hk.b0+1 >= bf.lineLo && hk.b1 <= bf.lineHi
	} else {
		baseOK = hk.b0 >= bf.lineLo && hk.b0 < bf.lineHi
	}
	if !baseOK {
		return false
	}
	if hk.h1 > hk.h0 {
		return hk.h0+1 >= hf.lineLo && hk.h1 <= hf.lineHi
	}
	return hk.h0 >= hf.lineLo && hk.h0 < hf.lineHi
}

func diffChangedTopLevelFuncs(p string, base, head tree.Tree) ([]string, string, bool) {
	baseSrc, err := base.Read(p)
	if err != nil {
		return nil, "", false
	}
	headSrc, err := head.Read(p)
	if err != nil {
		return nil, "", false
	}
	b, ok := parseGoSide(p, baseSrc)
	if !ok {
		return nil, "", false
	}
	h, ok := parseGoSide(p, headSrc)
	if !ok {
		return nil, "", false
	}
	if b.pkgName != h.pkgName || !sameGoHeader(b.prefix, h.prefix) || !sameGoToks(b.skel, h.skel) || len(b.funcs) != len(h.funcs) {
		return nil, "", false
	}
	for i := range b.funcs {
		if b.funcs[i].name != h.funcs[i].name {
			return nil, "", false
		}
	}

	bLines := strings.Split(string(baseSrc), "\n")
	hLines := strings.Split(string(headSrc), "\n")
	hunks, exact := myersDiffLines(bLines, hLines)
	if !exact {
		return nil, "", false
	}
	touched := map[string]bool{}
	for _, hk := range hunks {
		covered := false
		for i := range b.funcs {
			if hunkInsideSpan(hk, b.funcs[i], h.funcs[i]) {
				covered = true
				touched[b.funcs[i].name] = true
			}
		}
		if !covered {
			return nil, "", false // countUncovered > 0
		}
	}
	for i := range b.funcs {
		if !sameGoToks(b.bodies[i], h.bodies[i]) {
			touched[b.funcs[i].name] = true
		}
	}
	out := make([]string, 0, len(touched))
	for name := range touched {
		out = append(out, name)
	}
	slices.Sort(out)
	return out, b.pkgName, true
}

// --- Gate 2: intra-package reverse identifier reachability ---

func isCompiledNativeFile(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".c", ".h", ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx",
		".m", ".mm", ".s", ".sx", ".f", ".for", ".f90",
		".syso", ".swig", ".swigcxx", ".inc", ".def":
		return true
	}
	return false
}

func hasIgnoreBuildTag(src []byte, pkgOffset int) bool {
	if pkgOffset <= 0 || pkgOffset > len(src) {
		return false
	}
	for _, l := range strings.Split(string(src[:pkgOffset]), "\n") {
		l = strings.TrimSpace(l)
		if l == "//go:build ignore" || l == "// +build ignore" || l == "//+build ignore" {
			return true
		}
	}
	return false
}

// collectIdents records every non-blank identifier in n, excluding the field/method selector Sel of x.Sel
// (a selector can never name a top-level function of the same package in Go).
func collectIdents(n ast.Node, out map[string]bool) {
	if n == nil {
		return
	}
	ast.Inspect(n, func(cur ast.Node) bool {
		switch x := cur.(type) {
		case *ast.SelectorExpr:
			collectIdents(x.X, out)
			return false
		case *ast.Ident:
			if x.Name != "_" {
				out[x.Name] = true
			}
		}
		return true
	})
}

func reachableExports(pkgDir, pkgName string, changedFuncs, pkgFiles []string, base, head tree.Tree) ([]string, bool) {
	callersOf := map[string][]string{}
	forbiddenRefs := map[string]bool{}

	inspectSide := func(t tree.Tree, pf string) bool {
		src, err := t.Read(pf)
		if err != nil || len(src) > goscan.MaxFileSize {
			return false
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, pf, src, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil || f == nil || f.Name == nil {
			return false
		}
		tf := fset.File(f.Pos())
		if tf == nil {
			return false
		}
		if f.Name.Name != pkgName {
			// A //go:build ignore generator script in the same directory (e.g. gen.go with package main) is never compiled with pkgName.
			if hasIgnoreBuildTag(src, tf.Offset(f.Package)) {
				return true
			}
			return false
		}
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if isUnsafeLinkDirective(c.Text) {
					return false
				}
			}
		}
		for _, im := range f.Imports {
			if im.Path == nil {
				return false
			}
			spec, err := strconv.Unquote(im.Path.Value)
			if err != nil || isForbiddenPkgImport(spec) {
				return false
			}
		}
		for _, d := range f.Decls {
			switch decl := d.(type) {
			case *ast.FuncDecl:
				if decl.Body == nil {
					return false // bodyless function (assembly or //go:linkname)
				}
				if decl.Recv != nil {
					collectIdents(decl.Body, forbiddenRefs)
					continue
				}
				if decl.Name == nil || decl.Name.Name == "" || decl.Name.Name == "_" {
					continue
				}
				if decl.Name.Name == "init" || decl.Name.Name == "main" {
					collectIdents(decl.Body, forbiddenRefs)
					continue
				}
				refs := map[string]bool{}
				collectIdents(decl.Body, refs)
				caller := decl.Name.Name
				for ref := range refs {
					callersOf[ref] = append(callersOf[ref], caller)
				}
			case *ast.GenDecl:
				if decl.Tok != token.VAR {
					continue
				}
				for _, sp := range decl.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					if vs.Type != nil {
						collectIdents(vs.Type, forbiddenRefs)
					}
					for _, val := range vs.Values {
						collectIdents(val, forbiddenRefs)
					}
				}
			}
		}
		return true
	}

	foundAnyGo := false
	for _, pf := range pkgFiles {
		if path.Dir(pf) != pkgDir {
			continue // testdata/, _x/, .x/: not compiled into package P
		}
		if !strings.HasSuffix(pf, ".go") {
			if isCompiledNativeFile(pf) {
				return nil, false
			}
			continue
		}
		if strings.HasSuffix(pf, "_test.go") {
			continue
		}
		foundAnyGo = true
		headHas := head.Has(pf)
		baseHas := base.Has(pf)
		if !headHas && !baseHas {
			return nil, false
		}
		if headHas {
			if !inspectSide(head, pf) {
				return nil, false
			}
		}
		if baseHas {
			bk, hk := base.Key(pf), head.Key(pf)
			if !headHas || bk == "" || hk == "" || bk != hk {
				if !inspectSide(base, pf) {
					return nil, false
				}
			}
		}
	}
	if !foundAnyGo {
		return nil, false
	}

	reached := make(map[string]bool, len(changedFuncs))
	queue := make([]string, 0, len(changedFuncs))
	for _, fn := range changedFuncs {
		if !reached[fn] {
			reached[fn] = true
			queue = append(queue, fn)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if forbiddenRefs[cur] {
			return nil, false // reaches init(), main(), package-level var initializer, or a method
		}
		for _, caller := range callersOf[cur] {
			if !reached[caller] {
				reached[caller] = true
				queue = append(queue, caller)
			}
		}
	}

	var exported []string
	for name := range reached {
		if ast.IsExported(name) {
			exported = append(exported, name)
		}
	}
	slices.Sort(exported)
	return exported, true
}

// --- Gate 3: downstream importer inspection ---

func importerMayUse(depNode string, files []string, exportedSet map[string]bool, base, head tree.Tree, sc eco.Scanner) bool {
	if len(files) == 0 {
		return true
	}
	depDir, isLib, ok := parseLibOrUnitNode(depNode)
	if !ok {
		return true
	}
	sawGo := false
	for _, qf := range files {
		if !strings.HasSuffix(qf, ".go") {
			if isLib && path.Dir(qf) == depDir && isCompiledNativeFile(qf) {
				return true
			}
			continue
		}
		sawGo = true
		headHas := head.Has(qf)
		baseHas := base.Has(qf)
		if !headHas && !baseHas {
			return true
		}
		if headHas && fileMayUse(head, qf, exportedSet, sc) {
			return true
		}
		if baseHas {
			bk, hk := base.Key(qf), head.Key(qf)
			if (!headHas || bk == "" || hk == "" || bk != hk) && fileMayUse(base, qf, exportedSet, sc) {
				return true
			}
		}
	}
	return !sawGo
}

func fileMayUse(t tree.Tree, p string, exportedSet map[string]bool, sc eco.Scanner) bool {
	if sc != nil {
		sr, err := sc.Scan(t, p)
		if err != nil || sr.Uncertain || sr.Go == nil {
			return true
		}
		for _, im := range sr.Imports {
			if im.Spec == "C" || im.Spec == "unsafe" {
				return true
			}
			if len(exportedSet) > 0 && (im.Spec == "reflect" || im.Spec == "plugin") {
				return true
			}
		}
	}
	src, err := t.Read(p)
	if err != nil || len(src) > goscan.MaxFileSize {
		return true
	}
	sfs := token.NewFileSet()
	sf := sfs.AddFile(p, -1, len(src))
	var s scanner.Scanner
	scanFailed := false
	s.Init(sf, src, func(token.Position, string) { scanFailed = true }, scanner.ScanComments)
	for {
		_, tok, lit := s.Scan()
		if scanFailed {
			return true
		}
		if tok == token.EOF {
			break
		}
		if tok == token.COMMENT {
			if isUnsafeLinkDirective(lit) {
				return true
			}
			continue
		}
		if len(exportedSet) > 0 && tok == token.IDENT && exportedSet[lit] {
			return true
		}
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution)
	if err != nil || f == nil {
		return true
	}
	for _, im := range f.Imports {
		if im.Path == nil {
			return true
		}
		spec, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			return true
		}
		if spec == "C" || spec == "unsafe" {
			return true
		}
		if im.Name != nil && im.Name.Name == "." {
			return true
		}
		if len(exportedSet) > 0 && (spec == "reflect" || spec == "plugin") {
			return true
		}
	}
	return false
}
