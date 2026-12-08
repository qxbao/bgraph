package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

// harmlessPkgKeys are top-level package.json keys whose change is provably harmless to tests.
var harmlessPkgKeys = map[string]bool{"version": true, "description": true, "keywords": true, "author": true, "contributors": true,
	"homepage": true, "repository": true, "bugs": true, "license": true, "funding": true, "maintainers": true, "publishConfig": true}

// ClassifyChange classifies Node manifests/configs/lockfiles (docs/ecosystems/node.md; lockfile levels in docs/lockfiles.md, see classifyLock).
func (e *Eco) ClassifyChange(p string, base, head tree.Tree, a *eco.Analysis) ([]model.Widening, bool) {
	if inNodeModules(p) {
		return nil, false
	}
	var projects []eco.Project
	if a != nil {
		projects = a.Projects
	}
	scopeOf := func(p string) string {
		if pr, ok := eco.NearestProject(projects, p); ok {
			return pr.Dir
		}
		return path.Dir(p)
	}
	base1 := path.Base(p)
	switch {
	case base1 == "package.json":
		dir := path.Dir(p)
		if keys, ok := changedTopKeys(base, head, p); ok {
			if len(keys) == 0 {
				return nil, true
			}
			only := true
			for _, k := range keys {
				if !harmlessPkgKeys[k] {
					only = false
				}
			}
			if only {
				return nil, true
			}
			return []model.Widening{{Tier: model.TierModule, Reason: model.ReasonManifestChanged, Path: p, Scope: dir, Eco: Name,
				Detail: "keys changed: " + strings.Join(keys, ", "), Seeds: projectSeeds(dir, base, head, a)}}, true
		}
		return []model.Widening{{Tier: model.TierModule, Reason: model.ReasonManifestChanged, Path: p, Scope: dir, Eco: Name,
			Seeds: projectSeeds(dir, base, head, a)}}, true
	case base1 == "pnpm-workspace.yaml":
		return classifyPnpmWorkspace(p, base, head, a)
	case isLockfile(p):
		return e.classifyLock(p, base, head, a), true
	case isTSConfig(p) || extendedConfig(a, p):
		// A shared base with any file name (configs/base.json) that a tsconfig extends counts as a tsconfig: the extenders'
		// directories are affected (also those extending it through a workspace package name, known from the analysis).
		dirs := []string{path.Dir(p)}
		dirs = append(dirs, tsconfigExtenders(base, p)...)
		dirs = append(dirs, tsconfigExtenders(head, p)...)
		dirs = append(dirs, analysisExtenders(a, p)...)
		slices.Sort(dirs)
		dirs = slices.Compact(dirs)
		var ws []model.Widening
		for _, d := range dirs {
			ws = append(ws, model.Widening{Tier: model.TierModule, Reason: model.ReasonTestConfig, Path: p, Scope: d, Eco: Name, Detail: "tsconfig/jsconfig changed"})
		}
		return ws, true
	case configKind(p) != "":
		return []model.Widening{{Tier: model.TierModule, Reason: model.ReasonTestConfig, Path: p, Scope: scopeOf(p), Eco: Name,
			Detail: configKind(p) + " config changed"}}, true
	}
	return nil, false
}

// projectSeeds returns the Node files within dir to seed into the graph walk when a package.json changes,
// so downstream workspace packages importing files from dir (e.g. via `@scope/lib` -> `packages/lib/src/index.ts`)
// are selected even though they have no direct edge to `packages/lib/package.json`.
func projectSeeds(dir string, base, head tree.Tree, a *eco.Analysis) []string {
	seen := map[string]bool{}
	if a != nil {
		for f, r := range a.Roles {
			if (r == model.RoleSource || r == model.RoleTest || r == model.RoleConfig || r == model.RoleData) && eco.Within(f, dir) && !inNodeModules(f) {
				seen[f] = true
			}
		}
		for _, ed := range a.Edges {
			if ed.Kind != model.EdgePattern && !strings.HasPrefix(ed.To, "<") && eco.Within(ed.To, dir) && !inNodeModules(ed.To) {
				seen[ed.To] = true
			}
		}
	}
	// Also seed JS/TS/SFC (and package-local JSON) files from base and head trees so deleting a workspace package.json
	// or switching exports away from a removed entry point still seeds base-graph edges to downstream consumers.
	for _, t := range []tree.Tree{base, head} {
		if t == nil {
			continue
		}
		for _, f := range t.Files() {
			if !eco.Within(f, dir) || inNodeModules(f) {
				continue
			}
			if isJS(f) || isSFC(f) || (dir != "." && strings.EqualFold(path.Ext(f), ".json") && path.Base(f) != "package.json") {
				seen[f] = true
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	slices.Sort(out)
	return out
}

// changedTopKeys returns the top-level keys that differ between two JSON versions; ok=false if one side is unreadable
// (added/deleted files also return ok=false → widen).
func changedTopKeys(base, head tree.Tree, p string) ([]string, bool) {
	if base == nil || head == nil {
		return nil, false
	}
	ob, err1 := base.Read(p)
	nb, err2 := head.Read(p)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	var o, n map[string]json.RawMessage
	if json.Unmarshal(ob, &o) != nil || json.Unmarshal(nb, &n) != nil {
		return nil, false
	}
	var keys []string
	for k, v := range o {
		if w, ok := n[k]; !ok || !jsonEqual(v, w) {
			keys = append(keys, k)
		}
	}
	for k := range n {
		if _, ok := o[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys, true
}

func jsonEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return bytes.Equal(a, b)
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

// extendedConfig: p is a .json file that a tsconfig/jsconfig of the analysis extends (an "extends" edge points to it).
func extendedConfig(a *eco.Analysis, p string) bool {
	if a == nil || !strings.HasSuffix(p, ".json") || a.Roles[p] != model.RoleConfig {
		return false
	}
	return len(analysisExtenders(a, p)) > 0
}

// analysisExtenders returns the directory of every config whose extends (transitively) reach target, from the analysis's
// "extends" edges.
func analysisExtenders(a *eco.Analysis, target string) []string {
	if a == nil {
		return nil
	}
	from := map[string][]string{} // extended file → configs extending it
	for _, e := range a.Edges {
		if e.Kind == model.EdgeImplicit && e.Spec == "extends" {
			from[e.To] = append(from[e.To], e.From)
		}
	}
	seen := map[string]bool{target: true}
	queue := []string{target}
	var dirs []string
	for len(queue) > 0 {
		c := queue[0]
		queue = queue[1:]
		for _, f := range from[c] {
			if !seen[f] {
				seen[f] = true
				dirs = append(dirs, path.Dir(f))
				queue = append(queue, f)
			}
		}
	}
	return dirs
}

// tsconfigExtenders returns the directory of every tsconfig/jsconfig in t whose `extends` (transitively) points to target.
func tsconfigExtenders(t tree.Tree, target string) []string {
	if t == nil {
		return nil
	}
	var cfgs []string
	for _, f := range t.Files() {
		if isTSConfig(f) && !inNodeModules(f) {
			cfgs = append(cfgs, f)
		}
	}
	parents := map[string][]string{} // cfg → files it extends (repo-relative paths only)
	for _, c := range cfgs {
		b, err := t.Read(c)
		if err != nil {
			continue
		}
		for _, ext := range extendsOf(b) {
			if !strings.HasPrefix(ext, "./") && !strings.HasPrefix(ext, "../") {
				// extends to a package: hard to know if it is a workspace; superset: treat it as a possible target when the name matches the suffix
				if strings.HasSuffix(target, strings.TrimPrefix(ext, "@")) {
					parents[c] = append(parents[c], target)
				}
				continue
			}
			pth := path.Join(path.Dir(c), ext)
			if !strings.HasSuffix(pth, ".json") && !t.Has(pth) {
				pth += ".json"
			}
			parents[c] = append(parents[c], pth)
		}
	}
	affected := map[string]bool{target: true}
	for changed := true; changed; {
		changed = false
		for c, ps := range parents {
			if affected[c] {
				continue
			}
			for _, p := range ps {
				if affected[p] {
					affected[c] = true
					changed = true
					break
				}
			}
		}
	}
	var dirs []string
	for c := range affected {
		if c != target {
			dirs = append(dirs, path.Dir(c))
		}
	}
	slices.Sort(dirs)
	return dirs
}

// extendsOf reads the extends field (string or array) of a JSONC tsconfig; error → nil.
func extendsOf(b []byte) []string {
	s := stripJSComments(string(b))
	idx := keyIndexes(s, "extends")
	var out []string
	for _, i := range idx {
		if v, ok := literalValue(s[i:]); ok {
			out = append(out, v)
		} else if arr, ok := stringArray(s[i:]); ok {
			out = append(out, arr...)
		}
	}
	return out
}

// classifyPnpmWorkspace narrows pnpm-workspace.yaml edits that touch ONLY "catalog" / "catalogs" keys
// when a sibling pnpm-lock.yaml exists on both sides. Any edit to "packages", build-script allowlists,
// overrides, or any other non-catalog key — or a missing lockfile or YAML parse error — returns (nil, false)
// so selector.go falls back to classify.Global (TierFull / nested_global_inputs).
func classifyPnpmWorkspace(p string, base, head tree.Tree, a *eco.Analysis) ([]model.Widening, bool) {
	if base == nil || head == nil || !base.Has(p) || !head.Has(p) {
		return nil, false
	}
	dir := path.Dir(p)
	lockPath := path.Join(dir, "pnpm-lock.yaml")
	if !base.Has(lockPath) || !head.Has(lockPath) {
		return nil, false
	}
	ob, err1 := base.Read(p)
	nb, err2 := head.Read(p)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	oldDoc, ok1 := decodeSingleYAMLMap(ob)
	newDoc, ok2 := decodeSingleYAMLMap(nb)
	if !ok1 || !ok2 {
		return nil, false
	}
	// Every top-level key other than "catalog" and "catalogs" must be canonically identical.
	allKeys := map[string]bool{}
	for k := range oldDoc {
		allKeys[k] = true
	}
	for k := range newDoc {
		allKeys[k] = true
	}
	for k := range allKeys {
		if k == "catalog" || k == "catalogs" {
			continue
		}
		ov, okO := oldDoc[k]
		nv, okN := newDoc[k]
		if okO != okN {
			return nil, false
		}
		oc, okOC := canonAny(ov)
		nc, okNC := canonAny(nv)
		if !okOC || !okNC || !bytes.Equal(oc, nc) {
			return nil, false
		}
	}

	// If sibling pnpm-lock.yaml also changed, delegate exact consumer narrowing to pnpm-lock.yaml L1/L2.
	bl, err1 := base.Read(lockPath)
	hl, err2 := head.Read(lockPath)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	if !bytes.Equal(bl, hl) {
		return nil, true
	}

	// Sibling pnpm-lock.yaml did not change: diff changed catalog entries and widen only workspaces
	// whose package.json references a changed catalog entry.
	changed, ok := diffPnpmCatalogs(oldDoc, newDoc)
	if !ok {
		return nil, false
	}
	if len(changed) == 0 {
		return nil, true
	}
	matched, ok := pnpmCatalogConsumers(dir, changed, base, head)
	if !ok {
		return nil, false
	}
	if len(matched) == 0 {
		return nil, true
	}
	var roles map[string]model.Role
	if a != nil {
		roles = a.Roles
	}
	var ws []model.Widening
	for _, wd := range matched {
		w := model.Widening{
			Tier:   model.TierModule,
			Reason: model.ReasonManifestChanged,
			Path:   p,
			Scope:  wd,
			Eco:    Name,
			Detail: "pnpm-workspace.yaml catalog changed (without lockfile update)",
		}
		for f, r := range roles {
			if (r == model.RoleSource || r == model.RoleTest || r == model.RoleConfig || r == model.RoleData) && eco.Within(f, wd) && !inNodeModules(f) {
				w.Seeds = append(w.Seeds, f)
			}
		}
		slices.Sort(w.Seeds)
		ws = append(ws, w)
	}
	return ws, true
}

func decodeSingleYAMLMap(b []byte) (map[string]any, bool) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return map[string]any{}, true
		}
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return nil, false
	} else if err == nil {
		return nil, false // multiple YAML documents: fail closed
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return doc, true
}

func canonAny(v any) ([]byte, bool) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return b, true
}

// diffPnpmCatalogs returns changed[catalogName][pkgName] = true (with catalogName == "" for default "catalog").
// Returns ok=false if either catalog structure is not a map of maps/strings.
func diffPnpmCatalogs(oldDoc, newDoc map[string]any) (map[string]map[string]bool, bool) {
	changed := map[string]map[string]bool{}
	mark := func(cat, pkg string) {
		if changed[cat] == nil {
			changed[cat] = map[string]bool{}
		}
		changed[cat][pkg] = true
	}
	diffMap := func(cat string, ov, nv any) bool {
		var om, nm map[string]any
		if ov != nil {
			var ok bool
			if om, ok = ov.(map[string]any); !ok {
				return false
			}
		}
		if nv != nil {
			var ok bool
			if nm, ok = nv.(map[string]any); !ok {
				return false
			}
		}
		for k, v := range om {
			w, ok := nm[k]
			if !ok {
				mark(cat, k)
				continue
			}
			a, ok1 := canonAny(v)
			b, ok2 := canonAny(w)
			if !ok1 || !ok2 {
				return false
			}
			if !bytes.Equal(a, b) {
				mark(cat, k)
			}
		}
		for k := range nm {
			if _, ok := om[k]; !ok {
				mark(cat, k)
			}
		}
		return true
	}

	if !diffMap("", oldDoc["catalog"], newDoc["catalog"]) {
		return nil, false
	}
	var ocs, ncs map[string]any
	if v := oldDoc["catalogs"]; v != nil {
		var ok bool
		if ocs, ok = v.(map[string]any); !ok {
			return nil, false
		}
	}
	if v := newDoc["catalogs"]; v != nil {
		var ok bool
		if ncs, ok = v.(map[string]any); !ok {
			return nil, false
		}
	}
	catNames := map[string]bool{}
	for k := range ocs {
		catNames[k] = true
	}
	for k := range ncs {
		catNames[k] = true
	}
	for cname := range catNames {
		if !diffMap(cname, ocs[cname], ncs[cname]) {
			return nil, false
		}
	}
	return changed, true
}

func pnpmCatalogConsumers(dir string, changed map[string]map[string]bool, base, head tree.Tree) ([]string, bool) {
	matched := map[string]bool{}
	for _, t := range []tree.Tree{base, head} {
		if t == nil {
			continue
		}
		for _, f := range t.Files() {
			if path.Base(f) != "package.json" || inNodeModules(f) || !eco.Within(f, dir) {
				continue
			}
			b, err := t.Read(f)
			if err != nil {
				return nil, false
			}
			var doc map[string]json.RawMessage
			if err := json.Unmarshal(b, &doc); err != nil {
				return nil, false
			}
			for _, sec := range []string{"dependencies", "devDependencies", "optionalDependencies", "peerDependencies"} {
				raw, ok := doc[sec]
				if !ok {
					continue
				}
				var deps map[string]string
				if err := json.Unmarshal(raw, &deps); err != nil {
					return nil, false
				}
				for pkg, spec := range deps {
					cname, isCat := strings.CutPrefix(spec, "catalog:")
					if !isCat {
						continue
					}
					if cname == "" || cname == "default" {
						if changed[""][pkg] || changed["default"][pkg] {
							matched[path.Dir(f)] = true
						}
					} else if changed[cname][pkg] {
						matched[path.Dir(f)] = true
					}
				}
			}
		}
	}
	out := make([]string, 0, len(matched))
	for d := range matched {
		out = append(out, d)
	}
	slices.Sort(out)
	return out, true
}
