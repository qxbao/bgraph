package contract

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/graph"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/tree"
)

// Pass holds the parsed contract specs and virtual bridge graph for one selection.
type Pass struct {
	Analysis          *eco.Analysis
	baseSpecs         map[string]SpecResult
	headSpecs         map[string]SpecResult
	unresolvedImports map[string][]string // specPath -> unresolved imported spec paths
	oversizedConsumer string              // non-empty if a consumer file exceeded MaxConsumerBytes
}

// Decision is how the contract bridge pass classifies one changed file.
type Decision struct {
	Claimed     bool
	EarlyCutoff bool
	Seeds       []string
	Widenings   []model.Widening
}

// Analyze builds the polyglot contract bridge pass across base and head trees for selection.
// Omits <sym> -> specPath edges so seeding specPath for raw fixture readers never leaks into unchanged symbols.
// Returns nil with zero allocations when neither tree contains any non-excluded contract files.
func Analyze(base, head tree.Tree, rf *rules.File) *Pass {
	return analyze(base, head, rf, false)
}

func analyze(base, head tree.Tree, rf *rules.File, includeSpecToSym bool) *Pass {
	if !HasContractFiles(rf, base, head) {
		return nil
	}
	p := &Pass{
		Analysis:          &eco.Analysis{Roles: map[string]model.Role{}},
		baseSpecs:         map[string]SpecResult{},
		headSpecs:         map[string]SpecResult{},
		unresolvedImports: map[string][]string{},
	}

	// Collect and parse all non-excluded contract files in base and head.
	specPaths := map[string]Kind{}
	collectTree := func(t tree.Tree, dst map[string]SpecResult) {
		if t == nil {
			return
		}
		for _, f := range t.Files() {
			kind, ok := IsContractFile(f)
			if !ok {
				continue
			}
			if rf != nil && rf.Excluded(f) {
				continue
			}
			specPaths[f] = kind
			src, err := t.Read(f)
			if err != nil {
				dst[f] = SpecResult{Path: f, Kind: kind, ParseErr: fmt.Sprintf("read %s: %v", f, err)}
				continue
			}
			dst[f] = ParseSpec(f, kind, src)
		}
	}
	collectTree(base, p.baseSpecs)
	collectTree(head, p.headSpecs)

	// Build unified symbol lookup tables and spec-to-symbol / spec-to-spec / internal-ref edges.
	type edgeKey struct{ from, to string }
	seenEdge := map[edgeKey]bool{}
	addEdge := func(from, to, spec string) {
		if from == "" || to == "" || from == to {
			return
		}
		k := edgeKey{from, to}
		if seenEdge[k] {
			return
		}
		seenEdge[k] = true
		p.Analysis.Edges = append(p.Analysis.Edges, model.Edge{
			From:       from,
			To:         to,
			Kind:       model.EdgeContract,
			Spec:       spec,
			Provenance: model.ProvScan,
		})
	}

	exactMap := map[string][]string{} // exact identifier -> []NodeID
	foldMap := map[string][]string{}  // lowercase identifier -> []NodeID
	minFoldLen, maxFoldLen := 0, 0
	protoStemNodes := map[string][]string{} // proto file stem -> []NodeID
	protoStemSpecs := map[string][]string{} // proto file stem -> []specPath

	allSpecFiles := make([]string, 0, len(specPaths))
	for f := range specPaths {
		allSpecFiles = append(allSpecFiles, f)
	}
	slices.Sort(allSpecFiles)

	registerSym := func(specPath string, kind Kind, sym Symbol) {
		if includeSpecToSym {
			addEdge(sym.NodeID, specPath, sym.Name)
		}
		if kind == KindProto {
			stem := strings.TrimSuffix(baseName(specPath), ".proto")
			if stem != "" {
				if !slices.Contains(protoStemNodes[stem], sym.NodeID) {
					protoStemNodes[stem] = append(protoStemNodes[stem], sym.NodeID)
				}
				if !slices.Contains(protoStemSpecs[stem], specPath) {
					protoStemSpecs[stem] = append(protoStemSpecs[stem], specPath)
				}
			}
		}
		for _, n := range sym.Names {
			if n == "" {
				continue
			}
			if sym.FoldCase {
				low := strings.ToLower(n)
				if !slices.Contains(foldMap[low], sym.NodeID) {
					foldMap[low] = append(foldMap[low], sym.NodeID)
				}
				if minFoldLen == 0 || len(low) < minFoldLen {
					minFoldLen = len(low)
				}
				if len(low) > maxFoldLen {
					maxFoldLen = len(low)
				}
			} else {
				if !slices.Contains(exactMap[n], sym.NodeID) {
					exactMap[n] = append(exactMap[n], sym.NodeID)
				}
			}
		}
	}

	for _, f := range allSpecFiles {
		p.Analysis.Roles[f] = model.RoleData
		for _, sr := range []SpecResult{p.baseSpecs[f], p.headSpecs[f]} {
			if sr.Path == "" {
				continue
			}
			for _, sym := range sr.Symbols {
				registerSym(f, sr.Kind, sym)
			}
			for fromNode, targets := range sr.Refs {
				for _, tgt := range targets {
					addEdge(fromNode, tgt, "ref")
				}
			}
			for _, imp := range sr.Imports {
				target := resolveSpecImport(f, imp, allSpecFiles, base, head)
				if target == "" {
					if !slices.Contains(p.unresolvedImports[f], imp) {
						p.unresolvedImports[f] = append(p.unresolvedImports[f], imp)
					}
					continue
				}
				// Importer spec symbols depend directly on imported spec symbols (and spec-to-spec edge
				// for Dependents queries) without needing <sym> -> specPath edges during selection.
				if includeSpecToSym {
					addEdge(f, target, imp)
				}
				for _, tsr := range []SpecResult{p.baseSpecs[target], p.headSpecs[target]} {
					for _, tsym := range tsr.Symbols {
						if includeSpecToSym {
							addEdge(f, tsym.NodeID, imp)
						}
						for _, fsr := range []SpecResult{p.baseSpecs[f], p.headSpecs[f]} {
							for _, fsym := range fsr.Symbols {
								addEdge(fsym.NodeID, tsym.NodeID, imp)
							}
						}
					}
				}
			}
		}
	}

	// Scan candidate cross-language consumer files and generated stubs across base and head.
	if len(exactMap) == 0 && len(foldMap) == 0 && len(protoStemSpecs) == 0 {
		return p
	}
	scannedKeys := map[string]bool{}
	scanConsumerTree := func(t tree.Tree) {
		if t == nil {
			return
		}
		for _, f := range t.Files() {
			if _, isSpec := IsContractFile(f); isSpec || isIgnoredPath(f) {
				continue
			}
			if rf != nil && rf.Excluded(f) {
				continue
			}
			if !isConsumerCodeFile(f) {
				continue
			}
			// Link generated proto stubs by filename stem directly to their proto symbols
			// (and to the spec path itself only for Dependents queries, not during selection).
			if stem := protoStubStem(f); stem != "" {
				for _, nid := range protoStemNodes[stem] {
					addEdge(f, nid, "generated_stub")
				}
				if includeSpecToSym {
					for _, sp := range protoStemSpecs[stem] {
						addEdge(f, sp, "generated_stub")
					}
				}
			}
			// Avoid re-scanning identical blobs across base and head.
			blobKey := f + "\x00" + t.Key(f)
			if scannedKeys[blobKey] {
				continue
			}
			scannedKeys[blobKey] = true

			src, err := t.Read(f)
			if err != nil {
				continue
			}
			if len(src) > MaxConsumerBytes {
				if p.oversizedConsumer == "" {
					p.oversizedConsumer = f
				}
				continue
			}
			scanConsumerBytes(f, src, exactMap, foldMap, minFoldLen, maxFoldLen, addEdge)
		}
	}
	scanConsumerTree(base)
	scanConsumerTree(head)

	return p
}

// BuildAnalysis builds the contract bridge *eco.Analysis for a single tree (used by Index.Dependents).
// Includes <sym> -> specPath edges so Dependents(specPath) reaches all cross-language consumers and stubs.
// Returns nil with zero allocations when t has no non-excluded contract files.
func BuildAnalysis(t tree.Tree, rf *rules.File) *eco.Analysis {
	p := analyze(nil, t, rf, true)
	if p == nil {
		return nil
	}
	return p.Analysis
}

// Classify decides how a changed file path p affects selection:
//   - comment/description-only spec edit -> EarlyCutoff=true (0 contract seeds)
//   - parse error, dynamic/unresolved ref, oversized consumer, or unmatched changed symbol -> schema_contract_widened (TierFull)
//   - matched semantic symbol change -> Seeds containing only the changed virtual symbol nodes (<proto:...>, <openapi:...>, etc.)
//
// activeEcos is the number of ecosystems with projects or tests in the repo; testNodes lists test-unit file/node IDs.
// Unmatched symbols defer to non-contract edges without TierFull ONLY when activeEcos <= 1 and filePath has a non-test
// build/module owner (preserving single-ecosystem Maven/Go/Rust build-script ownership while failing closed in polyglot
// repos and test-only fixture-reader cases).
// When preview is true (hypothetical ImpactPreview with identical base/head bytes), status 'M' skips early cutoff
// and treats all declared symbols in the spec as potentially affected.
func (p *Pass) Classify(filePath string, status byte, g *graph.Graph, activeEcos int, testNodes map[string]bool, preview bool) Decision {
	if p == nil {
		return Decision{}
	}
	bs, hasBase := p.baseSpecs[filePath]
	hs, hasHead := p.headSpecs[filePath]
	if !hasBase && !hasHead {
		return Decision{}
	}
	widen := func(detail string) Decision {
		return Decision{
			Claimed: true,
			Widenings: []model.Widening{{
				Tier:   model.TierFull,
				Reason: model.ReasonSchemaContractWidened,
				Path:   filePath,
				Detail: detail,
			}},
		}
	}

	// 1. Fail closed on parse errors or dynamic/unresolved refs on either side.
	if hasBase && bs.ParseErr != "" {
		return widen("base contract parse error: " + bs.ParseErr)
	}
	if hasHead && hs.ParseErr != "" {
		return widen("head contract parse error: " + hs.ParseErr)
	}
	if hasBase && bs.DynamicRef != "" {
		return widen("base dynamic/unresolved contract reference: " + bs.DynamicRef)
	}
	if hasHead && hs.DynamicRef != "" {
		return widen("head dynamic/unresolved contract reference: " + hs.DynamicRef)
	}
	if unres := p.unresolvedImports[filePath]; len(unres) > 0 {
		return widen("unresolved contract import(s): " + strings.Join(unres, ", "))
	}

	// 2. Early cutoff on comment/description/formatting-only modification (never during hypothetical preview).
	if !preview && status == 'M' && hasBase && hasHead && bs.SemanticHash != "" && bs.SemanticHash == hs.SemanticHash {
		return Decision{Claimed: true, EarlyCutoff: true}
	}

	// Any semantic contract change while a consumer file exceeded MaxConsumerBytes must widen fail-closed.
	if p.oversizedConsumer != "" {
		return widen("consumer file " + p.oversizedConsumer + " exceeds contract scan size limit")
	}

	// 3. Semantic change: determine which virtual contract symbol nodes changed.
	if (hasBase && bs.UncoveredChange) || (hasHead && hs.UncoveredChange) {
		return widen("semantic contract change touches declarations outside named symbols")
	}

	baseMap := symbolHashMap(bs.Symbols)
	headMap := symbolHashMap(hs.Symbols)
	var changedNodes []string

	if preview || status != 'M' || !hasBase || !hasHead || bs.HeaderHash != hs.HeaderHash {
		// Added, deleted, or header-changed (package/option/import/servers changed): all symbols in base & head are affected.
		for id := range baseMap {
			changedNodes = append(changedNodes, id)
		}
		for id := range headMap {
			if _, ok := baseMap[id]; !ok {
				changedNodes = append(changedNodes, id)
			}
		}
	} else {
		for id, bh := range baseMap {
			if hh, ok := headMap[id]; !ok || hh != bh {
				changedNodes = append(changedNodes, id)
			}
		}
		for id := range headMap {
			if _, ok := baseMap[id]; !ok {
				changedNodes = append(changedNodes, id)
			}
		}
	}
	slices.Sort(changedNodes)
	if len(changedNodes) == 0 {
		return widen("semantic contract change could not be mapped to declared symbols")
	}

	// 4. Fail-closed check: every changed symbol must reach at least one non-virtual, non-spec consumer file.
	// Defer unmatched symbols without TierFull ONLY in single-ecosystem repos where filePath has a non-test
	// build/module owner edge (e.g. Maven module, Go package, Rust build.rs read_dir), never in polyglot repos
	// and never when the only non-contract edge is a RoleTest / test-unit fixture reader.
	var matched, unmatched []string
	for _, nid := range changedNodes {
		if hasRealConsumer(g, nid) {
			matched = append(matched, nid)
		} else {
			unmatched = append(unmatched, nid)
		}
	}
	if len(unmatched) > 0 {
		if activeEcos <= 1 && g != nil && g.HasNonTestOwner(filePath, testNodes) {
			return Decision{Claimed: true, Seeds: matched}
		}
		return widen("changed contract symbol(s) have no statically matched consumer: " + strings.Join(unmatched, ", "))
	}

	return Decision{Claimed: true, Seeds: matched}
}

// hasRealConsumer reports whether walking backwards from virtual symbol node nid reaches at least one
// real non-contract repository file (not just other virtual <...> nodes or importing contract spec files).
func hasRealConsumer(g *graph.Graph, nid string) bool {
	if g == nil || !g.HasDependents(nid) {
		return false
	}
	reached := g.Walk([]graph.Seed{{Path: nid}})
	for p := range reached {
		if strings.HasPrefix(p, "<") {
			continue
		}
		if _, isSpec := IsContractFile(p); isSpec {
			continue
		}
		return true
	}
	return false
}

func symbolHashMap(syms []Symbol) map[string]string {
	m := make(map[string]string, len(syms))
	for _, s := range syms {
		m[s.NodeID] = s.Hash
	}
	return m
}

func resolveSpecImport(specPath, imp string, allSpecs []string, base, head tree.Tree) string {
	has := func(p string) bool {
		return (base != nil && base.Has(p)) || (head != nil && head.Has(p))
	}
	if rel, ok := cleanRelJoin(specPath, imp); ok && has(rel) {
		return rel
	}
	cleanImp := path.Clean(strings.ReplaceAll(imp, "\\", "/"))
	if cleanImp != "" && cleanImp != "." && !strings.HasPrefix(cleanImp, "../") && has(cleanImp) {
		return cleanImp
	}
	// Proto include-path match (e.g. `import "common.proto"` resolving to `proto/common.proto`).
	suffix := "/" + strings.TrimPrefix(cleanImp, "./")
	var matches []string
	for _, sp := range allSpecs {
		if sp == cleanImp || strings.HasSuffix(sp, suffix) {
			matches = append(matches, sp)
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

// scanConsumerBytes scans src in a single pass for ASCII identifier tokens matching exactMap or foldMap.
func scanConsumerBytes(file string, src []byte, exactMap, foldMap map[string][]string, minFold, maxFold int, addEdge func(from, to, spec string)) {
	n := len(src)
	checkFold := len(foldMap) > 0
	var lowerBuf [128]byte
	for i := 0; i < n; {
		c := src[i]
		if !isIdentStart(c) {
			i++
			continue
		}
		start := i
		i++
		for i < n && isIdentCont(src[i]) {
			i++
		}
		wLen := i - start
		if wLen < 2 {
			continue
		}
		word := string(src[start:i])
		if nodes, ok := exactMap[word]; ok {
			for _, nid := range nodes {
				addEdge(file, nid, word)
			}
		}
		if checkFold && wLen >= minFold && wLen <= maxFold && wLen <= len(lowerBuf) {
			for k := 0; k < wLen; k++ {
				b := src[start+k]
				if b >= 'A' && b <= 'Z' {
					b += 'a' - 'A'
				}
				lowerBuf[k] = b
			}
			if nodes, ok := foldMap[string(lowerBuf[:wLen])]; ok {
				for _, nid := range nodes {
					addEdge(file, nid, string(lowerBuf[:wLen]))
				}
			}
		}
	}
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentCont(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func isConsumerCodeFile(p string) bool {
	switch path.Ext(p) {
	case ".go", ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs",
		".py", ".rs", ".java", ".kt", ".kts", ".scala", ".sc", ".groovy",
		".cs", ".fs", ".rb", ".php", ".dart", ".swift", ".ex", ".exs",
		".c", ".cc", ".cpp", ".cxx", ".h", ".hh", ".hpp", ".zig",
		".vue", ".svelte", ".astro":
		return true
	}
	return false
}

// protoStubStem returns the proto stem if p is a generated protobuf/gRPC stub filename (e.g. "order.pb.go" -> "order").
func protoStubStem(p string) string {
	b := baseName(p)
	for _, suf := range []string{
		"_grpc.pb.go", ".pb.go",
		"_grpc_pb.ts", "_grpc_pb.js", "_pb.ts", "_pb.js", "_pb.d.ts",
		"_pb2_grpc.py", "_pb2.py", "_pb2.pyi",
		".pb.cc", ".pb.h", ".grpc.pb.cc", ".grpc.pb.h",
		".pb.dart", ".pbgrpc.dart", ".pbenum.dart", ".pbjson.dart",
		".pb.rs", ".pb.ex", "_pb.rb",
	} {
		if strings.HasSuffix(b, suf) {
			return strings.TrimSuffix(b, suf)
		}
	}
	return ""
}
