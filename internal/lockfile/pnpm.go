package lockfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// pnpmIdentSkip are package/snapshot keys that describe who needs a package, not what is installed. Dependency maps are
// edges, compared through the closure.
var pnpmIdentSkip = map[string]bool{"dev": true, "optional": true, "dependencies": true, "optionalDependencies": true,
	"transitivePeerDependencies": true}

// pnpmGraphKeys are the top-level keys that make up the package graph; every other key is Extra.
var pnpmGraphKeys = map[string]bool{"importers": true, "packages": true, "snapshots": true,
	// a lockfile without importers (single project) lists the root's dependencies at the top level
	"dependencies": true, "devDependencies": true, "optionalDependencies": true, "dependenciesMeta": true, "specifiers": true,
	// catalog resolutions are mirrored in every importer's dependency versions, which the closures compare
	"catalogs": true,
	// overrides only steer resolution: their every effect is in the resolved graph (an overridden version is the
	// version an importer or a snapshot references; an override that matches nothing changes nothing)
	"overrides": true,
	// patches: compared on their own (Graph.Patches); the patched packages count as changed
	"patchedDependencies": true}

// ParsePnpm reads a pnpm-lock.yaml with lockfileVersion 6.x or 9.0.
// Call ParsePnpmFiles when tree files are available so pnpm v10 build-script allowlists
// (onlyBuiltDependencies / ignoredBuiltDependencies / allowBuilds) can unlock L2 narrowing.
func ParsePnpm(dir string, data []byte) (*Graph, error) {
	return ParsePnpmFiles(dir, data, nil)
}

// ParsePnpmFiles reads a pnpm-lock.yaml (6.x or 9.0) with access to sibling workspace manifests
// (pnpm-workspace.yaml, package.json, .pnpmfile.cjs, .npmrc) to determine pnpm v10 build-script allowlists.
func ParsePnpmFiles(dir string, data []byte, files Files) (*Graph, error) {
	top, env, err := pnpmDocuments(data)
	if err != nil {
		return nil, err
	}
	ver := fmt.Sprint(top["lockfileVersion"])
	v9 := ver == "9.0"
	if !v9 && !strings.HasPrefix(ver, "6.") {
		return nil, fmt.Errorf("pnpm-lock.yaml: lockfileVersion %s not supported", ver)
	}
	var buildPolicy pnpmBuildPolicy
	if v9 && files != nil {
		buildPolicy = loadPnpmBuildPolicy(dir, files)
	}
	g := &Graph{Format: FormatPnpm, Version: ver, Nodes: map[string]*Node{}, Projects: map[string]string{}, ScriptsKnown: !v9 || buildPolicy.known}
	extra := map[string]any{}
	for k, v := range top {
		if !pnpmGraphKeys[k] {
			extra[k] = v
		}
	}
	if env != nil {
		extra["<env lockfile>"] = env // the package manager's own pinned version: a change is outside the graph
	}
	if buildPolicy.known {
		extra["<pnpm build policy>"] = buildPolicy.canon
	}
	g.Extra = canonMap(extra)
	if pd, ok := top["patchedDependencies"].(map[string]any); ok {
		g.Patches = canonMap(pd) // 9.0: "name@version": hash (older 9.0 and 6.x: {hash, path})
	} else if top["patchedDependencies"] != nil {
		return nil, fmt.Errorf("pnpm-lock.yaml: patchedDependencies is not a map")
	}

	pkgs, _ := top["packages"].(map[string]any)
	snaps, _ := top["snapshots"].(map[string]any)
	importers, _ := top["importers"].(map[string]any)
	if importers == nil {
		importers = map[string]any{".": map[string]any{
			"dependencies": top["dependencies"], "devDependencies": top["devDependencies"], "optionalDependencies": top["optionalDependencies"]}}
	}
	importerDir := map[string]string{} // importer key → repo-relative dir
	for k := range importers {
		rel, ok := join(dir, k)
		if !ok {
			return nil, fmt.Errorf("pnpm-lock.yaml: importer %q outside the repo", k)
		}
		importerDir[path.Clean(k)] = rel
	}

	var perr error
	// snapKey maps a dependency reference to the key of its snapshot (9.0) or package (6.x) entry.
	snapKey := func(name, ref string) string {
		base := ref
		if i := strings.IndexByte(base, '('); i >= 0 {
			base = base[:i]
		}
		if v9 {
			if strings.LastIndexByte(base, '@') > 0 {
				return ref // alias: "string-width@4.2.3"
			}
			return name + "@" + ref
		}
		if strings.HasPrefix(ref, "/") || strings.Contains(base, ":") || (strings.Contains(base, "/") && !startsDigit(base)) {
			return ref
		}
		return "/" + name + "@" + ref
	}
	var nodeFor func(name, ref, from string) string
	nodeFor = func(name, ref, from string) string {
		if rest, ok := strings.CutPrefix(ref, "link:"); ok {
			p := path.Clean(path.Join(from, rest))
			if _, ok := importerDir[p]; ok {
				return "pnpm-importer:" + p
			}
			id := "pnpm-link:" + p
			if _, ok := g.Nodes[id]; !ok {
				g.Nodes[id] = &Node{ID: id, Name: name, Ident: "link " + p, Local: true, Deps: map[string]string{}}
			}
			return id
		}
		key := snapKey(name, ref)
		id := "pnpm:" + key
		if _, ok := g.Nodes[id]; ok {
			return id
		}
		var snap, meta map[string]any
		if v9 {
			s, ok := snaps[key]
			if !ok {
				perr = fmt.Errorf("pnpm-lock.yaml: no snapshot for %s %s", name, ref)
				return id
			}
			snap, _ = s.(map[string]any)
			mk := key
			if i := strings.IndexByte(mk, '('); i >= 0 {
				mk = mk[:i]
			}
			m, ok := pkgs[mk]
			if !ok {
				perr = fmt.Errorf("pnpm-lock.yaml: no package entry for %s", mk)
				return id
			}
			meta, _ = m.(map[string]any)
		} else {
			m, ok := pkgs[key]
			if !ok {
				perr = fmt.Errorf("pnpm-lock.yaml: no package entry for %s %s", name, ref)
				return id
			}
			meta, _ = m.(map[string]any)
			snap = meta
		}
		n := &Node{ID: id, Name: name, Deps: map[string]string{}}
		g.Nodes[id] = n
		pk := strings.TrimPrefix(key, "/")
		if i := strings.IndexByte(pk, '('); i >= 0 {
			pk = pk[:i]
		}
		if i := strings.LastIndexByte(pk, '@'); i > 0 {
			n.Package, n.Version = pk[:i], pk[i+1:]
		} else {
			n.Package, n.Version = name, pk
		}
		if v, ok := meta["version"].(string); ok && v != "" {
			n.Version = v // a tarball, git or directory package records its manifest version (the key holds the URL)
		}
		idm := map[string]any{}
		for k, v := range meta {
			if !pnpmIdentSkip[k] {
				idm[k] = v
			}
		}
		sidm := map[string]any{}
		if v9 {
			for k, v := range snap {
				if !pnpmIdentSkip[k] {
					sidm[k] = v
				}
			}
		}
		n.Ident = "pnpm " + name + " " + key + " " + canon(idm) + " " + canon(sidm)
		if res, ok := meta["resolution"].(map[string]any); ok {
			if _, ok := res["integrity"]; !ok {
				n.Local = true // directory, git or tarball resolution
			}
		}
		if v9 {
			if buildPolicy.known {
				n.Scripts = n.Local || buildPolicy.allowsBuild(n.Package, n.Name, n.Version)
			} else {
				n.Scripts = true // 9.0 dropped requiresBuild and no v10 build allowlist is configured: unknown
			}
		} else {
			n.Scripts = meta["requiresBuild"] == true
		}
		if meta["hasBin"] == true {
			n.Bins = []string{"*"}
		}
		if pd, ok := meta["peerDependencies"].(map[string]any); ok && len(pd) > 0 {
			n.Peer = true
		}
		if strings.Contains(key, "(") {
			n.Peer = true
		}
		for _, s := range []string{"dependencies", "optionalDependencies"} {
			m, _ := snap[s].(map[string]any)
			for dn, r := range m {
				rs, ok := r.(string)
				if !ok {
					perr = fmt.Errorf("pnpm-lock.yaml: bad reference %s → %s", key, dn)
					continue
				}
				n.Deps[dn] = nodeFor(dn, rs, ".")
			}
		}
		return id
	}

	keys := make([]string, 0, len(importers))
	for k := range importers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ck := path.Clean(k)
		id := "pnpm-importer:" + ck
		rel := importerDir[ck]
		n := &Node{ID: id, Name: rel, Ident: "project " + ck, Project: rel, Local: true, Deps: map[string]string{}}
		g.Nodes[id] = n
		g.Projects[rel] = id
	}
	for _, k := range keys {
		ck := path.Clean(k)
		n := g.Nodes["pnpm-importer:"+ck]
		imp, _ := importers[k].(map[string]any)
		for _, s := range []string{"dependencies", "devDependencies", "optionalDependencies"} {
			m, _ := imp[s].(map[string]any)
			for dn, v := range m {
				var ref string
				switch x := v.(type) {
				case map[string]any:
					ref, _ = x["version"].(string)
				case string:
					ref = x
				}
				if ref == "" {
					return nil, fmt.Errorf("pnpm-lock.yaml: importer %s: no version for %s", k, dn)
				}
				n.Deps[dn] = nodeFor(dn, ref, ck)
			}
		}
	}
	if perr != nil {
		return nil, perr
	}
	return g, nil
}

// pnpmDocuments splits a pnpm-lock.yaml into its main document and, when present, the leading "env lockfile" document
// (recent pnpm writes the package manager's own pinned version and config dependencies as a first YAML document,
// followed by the project lockfile). Any other multi-document layout is an error.
func pnpmDocuments(data []byte) (main, env map[string]any, err error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var docs []map[string]any
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, nil, fmt.Errorf("pnpm-lock.yaml: %w", err)
		}
		docs = append(docs, d)
	}
	switch len(docs) {
	case 0:
		return nil, nil, fmt.Errorf("pnpm-lock.yaml: empty")
	case 1:
		return docs[0], nil, nil
	case 2:
		if !pnpmEnvDocument(docs[0]) {
			return nil, nil, fmt.Errorf("pnpm-lock.yaml: unrecognised first document of two")
		}
		return docs[1], docs[0], nil
	}
	return nil, nil, fmt.Errorf("pnpm-lock.yaml: %d YAML documents", len(docs))
}

// pnpmEnvDocument reports whether d is an env lockfile: its only importer is "." and it records nothing but
// configDependencies and packageManagerDependencies.
func pnpmEnvDocument(d map[string]any) bool {
	imps, ok := d["importers"].(map[string]any)
	if !ok || len(imps) != 1 {
		return false
	}
	root, ok := imps["."].(map[string]any)
	if !ok && imps["."] != nil {
		return false
	}
	for k := range root {
		if k != "configDependencies" && k != "packageManagerDependencies" {
			return false
		}
	}
	for k := range d {
		switch k {
		case "lockfileVersion", "importers", "packages", "snapshots":
		default:
			return false
		}
	}
	return true
}

func startsDigit(s string) bool { return s != "" && s[0] >= '0' && s[0] <= '9' }

// pnpmBuildPolicy represents pnpm v10's build-script allowlist read from pnpm-workspace.yaml
// and/or root package.json ("pnpm" object). When known is true, pnpm's default-deny build-script
// policy is active and only packages matching allowed (plus local packages) may run lifecycle scripts.
type pnpmBuildPolicy struct {
	known   bool
	allowed []string
	canon   string
}

func (p pnpmBuildPolicy) allowsBuild(pkg, name, ver string) bool {
	for _, pat := range p.allowed {
		if pnpmBuildPatternMatches(pat, pkg, name, ver) {
			return true
		}
	}
	return false
}

func pnpmBuildPatternMatches(pat, pkg, name, ver string) bool {
	if pat == "" {
		return false
	}
	if pat == "*" || pat == "**" {
		return true
	}
	if pat == pkg || pat == name {
		return true
	}
	if ver != "" && (pat == pkg+"@"+ver || pat == name+"@"+ver) {
		return true
	}
	// Versioned selector: "pkg@range" or "@scope/pkg@range" (split at last '@' after index 0).
	if i := strings.LastIndexByte(pat, '@'); i > 0 {
		pName, pVer := pat[:i], pat[i+1:]
		if !pnpmNameMatch(pName, pkg) && !pnpmNameMatch(pName, name) {
			return false
		}
		if ver == "" || pVer == "*" {
			return true
		}
		if strings.ContainsAny(pVer, "*?[") {
			ok, err := path.Match(pVer, ver)
			return err != nil || ok
		}
		ok, err := semverSatisfies(ver, pVer)
		return err != nil || ok
	}
	if strings.ContainsAny(pat, "*?[") {
		return pnpmNameMatch(pat, pkg) || pnpmNameMatch(pat, name)
	}
	return false
}

func pnpmNameMatch(pat, target string) bool {
	if pat == target || pat == "*" || pat == "**" {
		return true
	}
	if !strings.ContainsAny(pat, "*?[") {
		return false
	}
	ok, err := path.Match(pat, target)
	return err != nil || ok
}

func loadPnpmBuildPolicy(dir string, files Files) pnpmBuildPolicy {
	// A .pnpmfile.cjs hook can mutate manifests/scripts arbitrarily: fail closed.
	if _, err := files.Read(path.Join(dir, ".pnpmfile.cjs")); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return pnpmBuildPolicy{}
	}
	// Check .npmrc for directives that disable the allowlist or override build script execution.
	if b, err := files.Read(path.Join(dir, ".npmrc")); err == nil {
		for _, raw := range strings.Split(string(b), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			lk := strings.ToLower(strings.TrimSpace(k))
			lv := strings.ToLower(strings.TrimSpace(v))
			switch lk {
			case "dangerously-allow-all-builds":
				if lv != "false" {
					return pnpmBuildPolicy{}
				}
			case "only-built-dependencies-file":
				if lv != "" {
					return pnpmBuildPolicy{}
				}
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return pnpmBuildPolicy{}
	}

	var sources []map[string]any
	if b, err := files.Read(path.Join(dir, "pnpm-workspace.yaml")); err == nil {
		var doc map[string]any
		if err := yaml.Unmarshal(b, &doc); err != nil {
			return pnpmBuildPolicy{}
		}
		if doc != nil {
			sources = append(sources, doc)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return pnpmBuildPolicy{}
	}

	if b, err := files.Read(path.Join(dir, "package.json")); err == nil {
		var doc map[string]any
		if err := json.Unmarshal(b, &doc); err != nil {
			return pnpmBuildPolicy{}
		}
		if raw, ok := doc["pnpm"]; ok && raw != nil {
			pm, ok := raw.(map[string]any)
			if !ok {
				return pnpmBuildPolicy{}
			}
			sources = append(sources, pm)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return pnpmBuildPolicy{}
	}

	hasPolicy := false
	allowedSet := map[string]bool{}
	ignoredSet := map[string]bool{}
	for _, src := range sources {
		if v, ok := src["onlyBuiltDependenciesFile"]; ok && v != nil {
			if s, ok := v.(string); !ok || s != "" {
				return pnpmBuildPolicy{}
			}
		}
		if v, ok := src["dangerouslyAllowAllBuilds"]; ok && v != nil {
			if b, ok := v.(bool); !ok || b {
				return pnpmBuildPolicy{}
			}
		}
		if v, ok := src["onlyBuiltDependencies"]; ok && v != nil {
			arr, ok := v.([]any)
			if !ok {
				return pnpmBuildPolicy{}
			}
			hasPolicy = true
			for _, el := range arr {
				s, ok := el.(string)
				if !ok || s == "" {
					return pnpmBuildPolicy{}
				}
				allowedSet[s] = true
			}
		}
		if v, ok := src["ignoredBuiltDependencies"]; ok && v != nil {
			arr, ok := v.([]any)
			if !ok {
				return pnpmBuildPolicy{}
			}
			hasPolicy = true
			for _, el := range arr {
				s, ok := el.(string)
				if !ok || s == "" {
					return pnpmBuildPolicy{}
				}
				ignoredSet[s] = true
			}
		}
		if v, ok := src["allowBuilds"]; ok && v != nil {
			m, ok := v.(map[string]any)
			if !ok {
				return pnpmBuildPolicy{}
			}
			hasPolicy = true
			for k, raw := range m {
				bv, ok := raw.(bool)
				if !ok || k == "" {
					return pnpmBuildPolicy{}
				}
				if bv {
					allowedSet[k] = true
				} else {
					ignoredSet[k] = true
				}
			}
		}
	}
	if !hasPolicy {
		return pnpmBuildPolicy{}
	}
	allowed := make([]string, 0, len(allowedSet))
	for k := range allowedSet {
		allowed = append(allowed, k)
	}
	slices.Sort(allowed)
	ignored := make([]string, 0, len(ignoredSet))
	for k := range ignoredSet {
		ignored = append(ignored, k)
	}
	slices.Sort(ignored)
	return pnpmBuildPolicy{
		known:   true,
		allowed: allowed,
		canon:   canon(map[string]any{"allowed": allowed, "ignored": ignored}),
	}
}
