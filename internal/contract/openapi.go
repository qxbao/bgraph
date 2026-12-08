package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// openAPIDocFields are pure documentation/example keys stripped before semantic hashing (early cutoff).
var openAPIDocFields = map[string]bool{
	"description":    true,
	"summary":        true,
	"example":        true,
	"examples":       true,
	"externalDocs":   true,
	"termsOfService": true,
	"contact":        true,
	"license":        true,
}

var httpMethods = map[string]bool{
	"get": true, "put": true, "post": true, "delete": true,
	"options": true, "head": true, "patch": true, "trace": true,
}

// parseOpenAPI parses an OpenAPI 2.0/3.x YAML or JSON specification using yaml.v3.
// Strips comments, descriptions, summaries, and examples before computing semantic hashes (early cutoff).
// Extracts operationIds and component/definition schemas into <openapi:...> nodes and checks $ref links.
func parseOpenAPI(filePath string, src []byte) SpecResult {
	res := SpecResult{Path: filePath, Kind: KindOpenAPI, Refs: map[string][]string{}}
	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil {
		res.ParseErr = fmt.Sprintf("invalid YAML/JSON: %v", err)
		return res
	}
	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		res.ParseErr = "OpenAPI document root must be a mapping"
		return res
	}
	if yamlMapGet(root, "openapi") == nil && yamlMapGet(root, "swagger") == nil {
		res.ParseErr = "missing top-level 'openapi' or 'swagger' version key"
		return res
	}

	res.SemanticHash = hashYAMLNode(root, false, 0)

	// Header hash: top-level keys other than paths, definitions, info/tags (doc-only), plus any non-schema
	// sections inside components (parameters, responses, requestBodies, securitySchemes, etc.).
	var headerParts []string
	for i := 0; i+1 < len(root.Content); i += 2 {
		k := root.Content[i].Value
		v := root.Content[i+1]
		switch k {
		case "paths", "definitions", "tags":
			continue
		case "components":
			if v.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(v.Content); j += 2 {
					ck := v.Content[j].Value
					if ck == "schemas" {
						continue
					}
					headerParts = append(headerParts, "components."+ck+"="+hashYAMLNode(v.Content[j+1], false, 2))
				}
			}
		case "info":
			// Only version in info is semantic; title/description/contact/license are docs.
			if ver := yamlMapGet(v, "version"); ver != nil {
				headerParts = append(headerParts, "info.version="+ver.Value)
			}
		default:
			if !openAPIDocFields[k] {
				headerParts = append(headerParts, k+"="+hashYAMLNode(v, false, 1))
			}
		}
	}
	slices.Sort(headerParts)
	res.HeaderHash = sha256Hex(headerParts...)

	var syms []Symbol
	seenSym := map[string]bool{}
	addSym := func(sym Symbol) {
		if seenSym[sym.NodeID] {
			return
		}
		seenSym[sym.NodeID] = true
		syms = append(syms, sym)
	}

	// Collect all $refs inside a subtree, populating internal symbol deps, relative spec imports, or DynamicRef.
	collectRefs := func(ownerNode string, n *yaml.Node) {
		walkYAMLRefs(n, func(ref string, valid bool) {
			if !valid {
				if res.DynamicRef == "" {
					res.DynamicRef = "non-string $ref value"
				}
				return
			}
			switch {
			case strings.HasPrefix(ref, "#/components/schemas/"):
				target := strings.TrimPrefix(ref, "#/components/schemas/")
				if target != "" && !strings.Contains(target, "/") {
					res.Refs[ownerNode] = append(res.Refs[ownerNode], "<openapi:"+target+">")
				}
			case strings.HasPrefix(ref, "#/definitions/"):
				target := strings.TrimPrefix(ref, "#/definitions/")
				if target != "" && !strings.Contains(target, "/") {
					res.Refs[ownerNode] = append(res.Refs[ownerNode], "<openapi:"+target+">")
				}
			case strings.HasPrefix(ref, "#/"):
				// Internal non-schema ref (parameters/responses/etc.): safe, covered by full SemanticHash.
			case strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://"):
				if res.DynamicRef == "" {
					res.DynamicRef = "external remote $ref " + ref
				}
			default:
				filePart, _, _ := strings.Cut(ref, "#")
				if filePart == "" {
					return
				}
				if rel, ok := cleanRelJoin(filePath, filePart); ok {
					res.Imports = append(res.Imports, rel)
				} else if res.DynamicRef == "" {
					res.DynamicRef = "unresolved relative $ref " + ref
				}
			}
		})
	}

	// Also scan top-level $refs (e.g. path items referencing external files).
	collectRefs(filePath, root)

	// Extract operations from paths.<route>.<method>, folding Path-Item-level non-doc keys
	// (parameters, servers, $ref, x-*) into every operation's hash under that route.
	if paths := yamlMapGet(root, "paths"); paths != nil && paths.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(paths.Content); i += 2 {
			route := paths.Content[i].Value
			item := paths.Content[i+1]
			if item.Kind != yaml.MappingNode {
				res.UncoveredChange = true
				continue
			}
			var sharedParts []string
			for j := 0; j+1 < len(item.Content); j += 2 {
				k := item.Content[j].Value
				lk := strings.ToLower(k)
				if httpMethods[lk] || openAPIDocFields[k] {
					continue
				}
				sharedParts = append(sharedParts, k+"="+hashYAMLNode(item.Content[j+1], false, 3))
			}
			slices.Sort(sharedParts)
			sharedHash := ""
			if len(sharedParts) > 0 {
				sharedHash = sha256Hex(sharedParts...)
			}
			opsInRoute := 0
			for j := 0; j+1 < len(item.Content); j += 2 {
				method := strings.ToLower(item.Content[j].Value)
				op := item.Content[j+1]
				if !httpMethods[method] {
					continue
				}
				opsInRoute++
				if op.Kind != yaml.MappingNode {
					res.UncoveredChange = true
					continue
				}
				opIDNode := yamlMapGet(op, "operationId")
				if opIDNode == nil || strings.TrimSpace(opIDNode.Value) == "" {
					// Unnamed operation: cannot map precisely by operationId; mark uncovered so semantic changes widen fail-closed.
					res.UncoveredChange = true
					continue
				}
				opID := strings.TrimSpace(opIDNode.Value)
				nodeID := "<openapi:" + opID + ">"
				addSym(Symbol{
					NodeID: nodeID,
					Name:   opID,
					Names:  nameVariants(opID),
					Hash:   sha256Hex(route, method, sharedHash, hashYAMLNode(op, false, 3)),
				})
				collectRefs(nodeID, op)
			}
			if opsInRoute == 0 && sharedHash != "" {
				// Path Item with non-doc keys (e.g. $ref-only Path Item) and zero inline HTTP operations: fail closed.
				res.UncoveredChange = true
			}
		}
	}

	// Extract OpenAPI 3 components.schemas.<Name> and Swagger 2 definitions.<Name>.
	extractSchemas := func(schemas *yaml.Node) {
		if schemas == nil || schemas.Kind != yaml.MappingNode {
			return
		}
		for i := 0; i+1 < len(schemas.Content); i += 2 {
			name := strings.TrimSpace(schemas.Content[i].Value)
			val := schemas.Content[i+1]
			if name == "" {
				continue
			}
			nodeID := "<openapi:" + name + ">"
			addSym(Symbol{
				NodeID: nodeID,
				Name:   name,
				Names:  nameVariants(name),
				Hash:   hashYAMLNode(val, false, 3),
			})
			collectRefs(nodeID, val)
		}
	}
	if comp := yamlMapGet(root, "components"); comp != nil && comp.Kind == yaml.MappingNode {
		extractSchemas(yamlMapGet(comp, "schemas"))
	}
	extractSchemas(yamlMapGet(root, "definitions"))

	res.Symbols = syms
	return res
}

func yamlMapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func walkYAMLRefs(n *yaml.Node, fn func(ref string, valid bool)) {
	if n == nil {
		return
	}
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Value == "$ref" {
				if v.Kind == yaml.ScalarNode {
					fn(strings.TrimSpace(v.Value), true)
				} else {
					fn("", false)
				}
				continue
			}
			walkYAMLRefs(v, fn)
		}
	case yaml.SequenceNode, yaml.DocumentNode:
		for _, c := range n.Content {
			walkYAMLRefs(c, fn)
		}
	}
}

// hashYAMLNode hashes a YAML AST canonically while stripping comments and pure documentation fields.
func hashYAMLNode(n *yaml.Node, insideInfo bool, depth int) string {
	h := sha256.New()
	writeCanonicalYAML(h, n, insideInfo, false, depth)
	return hex.EncodeToString(h.Sum(nil))
}

func writeCanonicalYAML(h interface{ Write([]byte) (int, error) }, n *yaml.Node, insideInfo, inProperties bool, depth int) {
	if n == nil || depth > 64 {
		_, _ = h.Write([]byte("null\x00"))
		return
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			writeCanonicalYAML(h, c, insideInfo, inProperties, depth)
		}
	case yaml.AliasNode:
		if n.Alias != nil {
			writeCanonicalYAML(h, n.Alias, insideInfo, inProperties, depth+1)
		}
	case yaml.ScalarNode:
		_, _ = h.Write([]byte("S:"))
		_, _ = h.Write([]byte(n.Tag))
		_, _ = h.Write([]byte(":"))
		_, _ = h.Write([]byte(n.Value))
		_, _ = h.Write([]byte{0})
	case yaml.SequenceNode:
		_, _ = h.Write([]byte("[\x00"))
		for _, c := range n.Content {
			writeCanonicalYAML(h, c, false, false, depth+1)
		}
		_, _ = h.Write([]byte("]\x00"))
	case yaml.MappingNode:
		type kv struct {
			k string
			v *yaml.Node
		}
		pairs := make([]kv, 0, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i].Value
			// Inside a schema's `properties: { ... }` map, keys are data field names (e.g. `description: {type: string}`),
			// never OpenAPI doc metadata!
			if !inProperties {
				if openAPIDocFields[k] {
					continue
				}
				if insideInfo && k == "title" {
					continue
				}
				if depth == 0 && k == "tags" && n.Content[i+1].Kind == yaml.SequenceNode {
					// Top-level tags descriptions are documentation only (operation-level tags affect codegen grouping).
					continue
				}
			}
			pairs = append(pairs, kv{k: k, v: n.Content[i+1]})
		}
		slices.SortFunc(pairs, func(a, b kv) int { return strings.Compare(a.k, b.k) })
		_, _ = h.Write([]byte("{\x00"))
		for _, p := range pairs {
			_, _ = h.Write([]byte("K:"))
			_, _ = h.Write([]byte(p.k))
			_, _ = h.Write([]byte{0})
			writeCanonicalYAML(h, p.v, p.k == "info" && depth == 0, !inProperties && p.k == "properties", depth+1)
		}
		_, _ = h.Write([]byte("}\x00"))
	}
}
