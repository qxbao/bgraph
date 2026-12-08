package lockfile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// FormatNuGet is the .NET NuGet packages.lock.json format (versions 1 and 2).
const FormatNuGet = "nuget"

var nugetKnownTypes = map[string]bool{
	"Direct":            true,
	"Transitive":        true,
	"Project":           true,
	"CentralTransitive": true,
}

// ParseNuGet parses a NuGet packages.lock.json (v1 or v2) into a per-TFM resolved dependency graph (L1).
//
// Each TargetFramework (or TFM/RID) in "dependencies" holds Direct, Transitive, CentralTransitive, and Project
// entries with full transitive "dependencies" edges. Unknown versions or unknown top-level keys are stored in
// Extra or rejected so changes fail closed to L0. Pure whitespace, key-order, or "requested"-range-only edits
// that leave resolved versions, contentHashes, types, and edges identical produce equal closures.
func ParseNuGet(dir string, data []byte) (*Graph, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var top map[string]any
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("packages.lock.json: %w", err)
	}
	verNum, ok := top["version"].(json.Number)
	if !ok {
		return nil, fmt.Errorf("packages.lock.json: missing or non-numeric version")
	}
	ver := verNum.String()
	if ver != "1" && ver != "2" {
		return nil, fmt.Errorf("packages.lock.json: version %s not supported", ver)
	}
	rawDeps, ok := top["dependencies"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("packages.lock.json: missing dependencies object")
	}

	g := &Graph{
		Format:       FormatNuGet,
		Version:      ver,
		Nodes:        map[string]*Node{},
		Projects:     map[string]string{},
		ScriptsKnown: false,
	}
	extra := map[string]any{}
	for k, v := range top {
		if k != "version" && k != "dependencies" {
			extra[k] = v
		}
	}
	g.Extra = canonMap(extra)

	projID := "nuget-project:" + dir
	projNode := &Node{
		ID:      projID,
		Name:    dir,
		Ident:   "nuget-project " + dir,
		Project: dir,
		Local:   true,
		Deps:    map[string]string{},
	}
	g.Nodes[projID] = projNode
	g.Projects[dir] = projID

	tfms := make([]string, 0, len(rawDeps))
	for tfm := range rawDeps {
		tfms = append(tfms, tfm)
	}
	sort.Strings(tfms)

	for _, tfm := range tfms {
		entries, ok := rawDeps[tfm].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("packages.lock.json: TFM %q is not an object", tfm)
		}
		// Index lowercase package IDs present in this TFM (NuGet IDs are case-insensitive).
		present := map[string]bool{}
		pkgNames := make([]string, 0, len(entries))
		for pn := range entries {
			pkgNames = append(pkgNames, pn)
			present[strings.ToLower(pn)] = true
		}
		sort.Strings(pkgNames)

		inDegree := map[string]int{}
		var transitiveIDs []string

		for _, pn := range pkgNames {
			obj, ok := entries[pn].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("packages.lock.json: %s/%s is not an object", tfm, pn)
			}
			typ, _ := obj["type"].(string)
			if !nugetKnownTypes[typ] {
				return nil, fmt.Errorf("packages.lock.json: %s/%s has unsupported type %q", tfm, pn, typ)
			}
			lower := strings.ToLower(pn)
			id := "nuget:" + tfm + ":" + lower
			resolved, _ := obj["resolved"].(string)
			contentHash, _ := obj["contentHash"].(string)

			idFields := map[string]any{
				"type":        typ,
				"resolved":    resolved,
				"contentHash": contentHash,
			}
			// Keep requested when resolved is absent (except Project entries which have no resolved version).
			if resolved == "" && typ != "Project" {
				if req, has := obj["requested"]; has {
					idFields["requested"] = req
				}
			}
			// Preserve any unknown fields fail-closed.
			for k, v := range obj {
				switch k {
				case "type", "requested", "resolved", "contentHash", "dependencies":
				default:
					idFields["extra:"+k] = v
				}
			}

			n := &Node{
				ID:      id,
				Name:    lower,
				Package: lower,
				Version: resolved,
				Ident:   "nuget " + tfm + " " + lower + " " + canon(idFields),
				Deps:    map[string]string{},
				Scripts: true,
				Local:   typ == "Project",
			}
			if rawSub, has := obj["dependencies"]; has && rawSub != nil {
				sub, ok := rawSub.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("packages.lock.json: %s/%s dependencies is not an object", tfm, pn)
				}
				for dn := range sub {
					dl := strings.ToLower(dn)
					if present[dl] {
						n.Deps[dl] = "nuget:" + tfm + ":" + dl
						inDegree[dl]++
					} else {
						n.Deps[dl] = MissingID(dl)
					}
				}
			}
			g.Nodes[id] = n

			if typ != "Transitive" {
				projNode.Deps[tfm+"/"+lower] = id
			} else {
				transitiveIDs = append(transitiveIDs, lower)
			}
		}

		// Attach any orphan Transitive nodes (0 incoming edges) directly to projNode so nothing is dropped.
		for _, lower := range transitiveIDs {
			if inDegree[lower] == 0 {
				projNode.Deps[tfm+"/orphan:"+lower] = "nuget:" + tfm + ":" + lower
			}
		}
	}

	return g, nil
}
