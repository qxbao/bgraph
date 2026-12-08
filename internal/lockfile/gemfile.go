package lockfile

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// FormatGemfile is the Bundler Gemfile.lock / gems.locked format.
const FormatGemfile = "gemfile"

// GemfileSharedRootID returns the synthetic node ID holding root DEPENDENCIES that are not local PATH subprojects.
// Comparing its closure tells Ruby L1 whether shared root gems changed (widen all projects under dir) vs only
// specific PATH subprojects (narrow to those subprojects + exact root).
func GemfileSharedRootID(dir string) string { return "gem-root-shared:" + dir }

// GemfileSharedRootChanged reports whether the root shared-dependencies closure (excluding local PATH subprojects)
// changed between d.Base and d.Head.
func GemfileSharedRootChanged(d *Diff, dir string) bool {
	if d == nil || d.Base == nil || d.Head == nil {
		return true
	}
	id := GemfileSharedRootID(dir)
	bn, ok1 := d.Base.Nodes[id]
	hn, ok2 := d.Head.Nodes[id]
	if !ok1 || !ok2 {
		return true
	}
	if bn.Ident != hn.Ident {
		return true
	}
	return d.Base.closureHash(id) != d.Head.closureHash(id)
}

type gemBlock struct {
	kind  string // "GEM", "PATH", "GIT"
	meta  []string
	rem   string
	glob  string
	specs []gemSpec
}

type gemSpec struct {
	name string
	ver  string
	deps []gemDep
}

type gemDep struct {
	name       string
	constraint string
}

// ParseGemfile parses a Bundler Gemfile.lock / gems.locked into a resolved dependency graph (L1).
//
// Global sections (PLATFORMS, RUBY VERSION, BUNDLED WITH, and any unknown section) are stored in Graph.Extra so
// any change fails closed to L0. CHECKSUMS are folded into each gem's Ident. Local PATH blocks with a relative
// directory below the lockfile directory (and without a multi-dir glob) become distinct projects in Graph.Projects
// so multi-gem and Rails-engine monorepos narrow to the affected engines.
func ParseGemfile(dir string, data []byte) (*Graph, error) {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	var (
		blocks      []*gemBlock
		platforms   []string
		deps        []string
		checksums   []string
		rubyVer     []string
		bundledWith []string
		unknownSec  = map[string][]string{}
		hasDepsSec  bool
		section     string
		curBlock    *gemBlock
		inSpecs     bool
		curSpec     *gemSpec
	)

	for i, raw := range lines {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		indent := countLeadingSpaces(raw)
		if indent == 0 {
			if strings.HasPrefix(raw, "\t") {
				return nil, fmt.Errorf("lockfile Gemfile.lock line %d: unexpected tab", i+1)
			}
			hdr := strings.TrimSpace(raw)
			section = hdr
			curBlock = nil
			inSpecs = false
			curSpec = nil
			switch hdr {
			case "GEM", "PATH", "GIT":
				curBlock = &gemBlock{kind: hdr}
				blocks = append(blocks, curBlock)
			case "PLATFORMS", "CHECKSUMS", "RUBY VERSION", "BUNDLED WITH":
			case "DEPENDENCIES":
				hasDepsSec = true
			default:
				unknownSec[hdr] = append(unknownSec[hdr], "")
			}
			continue
		}
		if section == "" {
			return nil, fmt.Errorf("lockfile Gemfile.lock line %d: content before section header", i+1)
		}
		trim := strings.TrimSpace(raw)
		switch section {
		case "GEM", "PATH", "GIT":
			if curBlock == nil {
				return nil, fmt.Errorf("lockfile Gemfile.lock line %d: missing block", i+1)
			}
			if indent == 2 {
				inSpecs = false
				curSpec = nil
				if trim == "specs:" {
					inSpecs = true
					continue
				}
				curBlock.meta = append(curBlock.meta, trim)
				if v, ok := strings.CutPrefix(trim, "remote:"); ok {
					v = strings.TrimSpace(v)
					if curBlock.rem == "" {
						curBlock.rem = v
					}
				} else if v, ok := strings.CutPrefix(trim, "glob:"); ok {
					curBlock.glob = strings.TrimSpace(v)
				}
				continue
			}
			if !inSpecs {
				return nil, fmt.Errorf("lockfile Gemfile.lock line %d: unexpected indentation outside specs", i+1)
			}
			if indent == 4 {
				name, ver, ok := parseGemSpecLine(trim)
				if !ok {
					return nil, fmt.Errorf("lockfile Gemfile.lock line %d: malformed spec %q", i+1, trim)
				}
				curBlock.specs = append(curBlock.specs, gemSpec{name: name, ver: ver})
				curSpec = &curBlock.specs[len(curBlock.specs)-1]
				continue
			}
			if indent == 6 {
				if curSpec == nil {
					return nil, fmt.Errorf("lockfile Gemfile.lock line %d: dependency without spec", i+1)
				}
				dn, dc, ok := parseGemDepLine(trim)
				if !ok {
					return nil, fmt.Errorf("lockfile Gemfile.lock line %d: malformed dependency %q", i+1, trim)
				}
				curSpec.deps = append(curSpec.deps, gemDep{name: dn, constraint: dc})
				continue
			}
			return nil, fmt.Errorf("lockfile Gemfile.lock line %d: unexpected spec indentation %d", i+1, indent)
		case "PLATFORMS":
			platforms = append(platforms, trim)
		case "DEPENDENCIES":
			deps = append(deps, trim)
		case "CHECKSUMS":
			checksums = append(checksums, trim)
		case "RUBY VERSION":
			rubyVer = append(rubyVer, trim)
		case "BUNDLED WITH":
			bundledWith = append(bundledWith, trim)
		default:
			unknownSec[section] = append(unknownSec[section], raw)
		}
	}

	if !hasDepsSec || len(blocks) == 0 {
		return nil, fmt.Errorf("lockfile Gemfile.lock: missing source blocks or DEPENDENCIES section")
	}

	g := &Graph{
		Format:       FormatGemfile,
		Version:      "1",
		Nodes:        map[string]*Node{},
		Projects:     map[string]string{},
		ScriptsKnown: false,
	}
	extra := map[string]any{}
	slices.Sort(platforms)
	extra["PLATFORMS"] = platforms
	if len(rubyVer) > 0 {
		extra["RUBY VERSION"] = rubyVer
	}
	if len(bundledWith) > 0 {
		extra["BUNDLED WITH"] = bundledWith
	}
	for k, v := range unknownSec {
		extra["section:"+k] = v
	}

	type gemAcc struct {
		name     string
		version  string
		local    bool
		variants []string
		deps     map[string][]string // dep name -> sorted constraint strings
		sums     []string
	}
	gems := map[string]*gemAcc{}
	getGem := func(name string) *gemAcc {
		ga := gems[name]
		if ga == nil {
			ga = &gemAcc{name: name, deps: map[string][]string{}}
			gems[name] = ga
		}
		return ga
	}

	// Track local PATH blocks that define subprojects under dir.
	pathProjs := map[string][]string{} // projDir -> gem names declared in that PATH block
	subprojGem := map[string]bool{}    // gem name owned by a subproject PATH block (pd != dir)

	for _, b := range blocks {
		metaCopy := slices.Clone(b.meta)
		slices.Sort(metaCopy)
		metaStr := b.kind + " " + strings.Join(metaCopy, ";")
		var projDir string
		if b.kind == "PATH" && b.rem != "" && b.glob == "" {
			if pd, ok := join(dir, b.rem); ok && pd != dir {
				projDir = pd
			}
		}
		for _, sp := range b.specs {
			ga := getGem(sp.name)
			if ga.version == "" {
				ga.version = sp.ver
			}
			if b.kind == "PATH" || b.kind == "GIT" {
				ga.local = true
			}
			ga.variants = append(ga.variants, metaStr+" "+sp.ver)
			for _, d := range sp.deps {
				ga.deps[d.name] = append(ga.deps[d.name], d.constraint)
			}
			if projDir != "" {
				pathProjs[projDir] = append(pathProjs[projDir], sp.name)
				subprojGem[sp.name] = true
			}
		}
	}

	// Fold CHECKSUMS into per-gem Ident; any unmatched checksum goes to Extra (fail-closed).
	var unmatchedSums []string
	for _, line := range checksums {
		name, _, ok := parseGemChecksumLine(line)
		if !ok {
			return nil, fmt.Errorf("lockfile Gemfile.lock: malformed checksum %q", line)
		}
		if ga, exists := gems[name]; exists {
			ga.sums = append(ga.sums, line)
		} else {
			unmatchedSums = append(unmatchedSums, line)
		}
	}
	if len(unmatchedSums) > 0 {
		slices.Sort(unmatchedSums)
		extra["CHECKSUMS:unmatched"] = unmatchedSums
	}
	g.Extra = canonMap(extra)

	// Build gem nodes.
	gemNames := make([]string, 0, len(gems))
	for name := range gems {
		gemNames = append(gemNames, name)
	}
	sort.Strings(gemNames)
	for _, name := range gemNames {
		ga := gems[name]
		slices.Sort(ga.variants)
		ga.variants = slices.Compact(ga.variants)
		slices.Sort(ga.sums)
		ga.sums = slices.Compact(ga.sums)
		depCanon := map[string][]string{}
		depMap := map[string]string{}
		for dn, cs := range ga.deps {
			slices.Sort(cs)
			cs = slices.Compact(cs)
			depCanon[dn] = cs
			if _, ok := gems[dn]; ok {
				depMap[dn] = "gem:" + dn
			} else {
				depMap[dn] = MissingID(dn)
			}
		}
		id := "gem:" + name
		g.Nodes[id] = &Node{
			ID:      id,
			Name:    name,
			Package: name,
			Version: ga.version,
			Ident:   "gem " + name + " " + canon(map[string]any{"v": ga.variants, "s": ga.sums, "d": depCanon}),
			Deps:    depMap,
			Scripts: true,
			Local:   ga.local,
		}
	}

	// Build subproject nodes for PATH blocks.
	projDirs := make([]string, 0, len(pathProjs))
	for pd := range pathProjs {
		projDirs = append(projDirs, pd)
	}
	sort.Strings(projDirs)
	for _, pd := range projDirs {
		gs := pathProjs[pd]
		slices.Sort(gs)
		gs = slices.Compact(gs)
		id := "gem-project:" + pd
		pn := &Node{
			ID:      id,
			Name:    pd,
			Ident:   "gem-project " + pd + " " + canon(gs),
			Project: pd,
			Local:   true,
			Deps:    map[string]string{},
		}
		for _, gn := range gs {
			pn.Deps[gn] = "gem:" + gn
		}
		g.Nodes[id] = pn
		g.Projects[pd] = id
	}

	// Build root project node (all DEPENDENCIES) and shared-root node (non-subproject DEPENDENCIES).
	var allDepLines, sharedDepLines []string
	rootID := "gem-project:" + dir
	sharedID := GemfileSharedRootID(dir)
	rootNode := &Node{ID: rootID, Name: dir, Project: dir, Local: true, Deps: map[string]string{}}
	sharedNode := &Node{ID: sharedID, Name: sharedID, Local: true, Deps: map[string]string{}}
	for _, line := range deps {
		dn, _, ok := parseGemDepLine(strings.TrimSuffix(line, "!"))
		if !ok {
			return nil, fmt.Errorf("lockfile Gemfile.lock: malformed dependency %q", line)
		}
		target := MissingID(dn)
		if _, exists := gems[dn]; exists {
			target = "gem:" + dn
		}
		rootNode.Deps[dn] = target
		allDepLines = append(allDepLines, line)
		if !subprojGem[dn] {
			sharedNode.Deps[dn] = target
			sharedDepLines = append(sharedDepLines, line)
		}
	}
	slices.Sort(allDepLines)
	slices.Sort(sharedDepLines)
	rootNode.Ident = "gem-project " + dir + " " + canon(allDepLines)
	sharedNode.Ident = "gem-root-shared " + dir + " " + canon(sharedDepLines)
	g.Nodes[rootID] = rootNode
	g.Nodes[sharedID] = sharedNode
	g.Projects[dir] = rootID

	return g, nil
}

func countLeadingSpaces(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

func parseGemSpecLine(s string) (name, ver string, ok bool) {
	i := strings.IndexByte(s, ' ')
	if i <= 0 || !strings.HasSuffix(s, ")") || i+2 >= len(s) || s[i+1] != '(' {
		return "", "", false
	}
	name = s[:i]
	ver = s[i+2 : len(s)-1]
	if name == "" || ver == "" || strings.ContainsAny(name, " \t()") {
		return "", "", false
	}
	return name, ver, true
}

func parseGemDepLine(s string) (name, constraint string, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", false
	}
	if i := strings.IndexByte(s, ' '); i > 0 {
		name = s[:i]
		rest := strings.TrimSpace(s[i+1:])
		rest = strings.TrimSuffix(rest, "!")
		if !strings.HasPrefix(rest, "(") || !strings.HasSuffix(rest, ")") {
			return "", "", false
		}
		constraint = rest[1 : len(rest)-1]
	} else {
		name = strings.TrimSuffix(s, "!")
	}
	if name == "" || strings.ContainsAny(name, " \t()") {
		return "", "", false
	}
	return name, constraint, true
}

func parseGemChecksumLine(s string) (name, ver string, ok bool) {
	i := strings.IndexByte(s, ' ')
	if i <= 0 {
		return "", "", false
	}
	name = s[:i]
	rest := strings.TrimSpace(s[i+1:])
	if !strings.HasPrefix(rest, "(") {
		return "", "", false
	}
	closeIdx := strings.IndexByte(rest, ')')
	if closeIdx <= 1 {
		return "", "", false
	}
	return name, rest[1:closeIdx], true
}
