package bgraph

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/graph"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// ImpactRisk is the fail-closed blast-radius risk classification of a simulated change.
type ImpactRisk string

const (
	// RiskUnknown: scope=full, unresolved/dynamic imports in scope, or repository has 0 indexed test units.
	RiskUnknown ImpactRisk = "UNKNOWN"
	// RiskHigh: module/package/other widening triggered, or large blast share (>= 25% of suite or >= 25 units).
	RiskHigh ImpactRisk = "HIGH"
	// RiskMedium: strictly precise graph selection (0 widenings, 0 unresolved in scope) with moderate blast (> 3 units or >= 10% share).
	RiskMedium ImpactRisk = "MEDIUM"
	// RiskLow: strictly precise selection (0 widenings, 0 unresolved in scope, total_units > 0) with small blast (<= 3 units and < 10% share).
	RiskLow ImpactRisk = "LOW"
)

// ImpactChange describes one hypothetical file change in ImpactPreview.
type ImpactChange struct {
	Path   string `json:"path"`
	Status string `json:"status"` // "M" (modify), "A" (add), or "D" (delete)
}

// ImpactHub is an intermediate reverse-dependency bottleneck node on the backward path from the previewed files.
type ImpactHub struct {
	Path             string `json:"path"`
	TestsThrough     int    `json:"tests_through"`
	DirectDependents int    `json:"direct_dependents"`
}

// ImpactOptions configures Index.ImpactPreview.
type ImpactOptions struct {
	// Files: paths to simulate with Status (default "M").
	Files []string
	// Status: default status for Files ("", "M", "A", or "D").
	Status string
	// Changes: explicit per-file {Path, Status} entries (may be used instead of or together with Files).
	Changes []ImpactChange
	// Rev: commit or ref to simulate against; empty means the current working tree.
	Rev string
	// Dynamic: whether dynamic-layer records narrow widened units (DynamicDefault follows bgraph.toml).
	Dynamic DynamicMode
	// Order: "" (follows bgraph.toml [options] order, default "alpha"), "alpha", or "fail-fast".
	Order string
	// CommandOptions: options used when building preview runner Commands.
	CommandOptions CommandOptions
	// MaxHubs: cap on returned bottleneck Hubs (<= 0 defaults to 5).
	MaxHubs int
}

// ImpactResult is the output of Index.ImpactPreview.
type ImpactResult struct {
	Rev           string               `json:"rev,omitempty"`
	Order         string               `json:"order,omitempty"`
	Changes       []ImpactChange       `json:"changes"`
	Scope         Tier                 `json:"scope"`
	Risk          ImpactRisk           `json:"risk"`
	RiskReason    string               `json:"risk_reason"`
	SelectedTotal int                  `json:"selected_total"`
	PreciseTotal  int                  `json:"precise_total"`
	WidenedTotal  int                  `json:"widened_total"`
	NarrowedTotal int                  `json:"narrowed_total"`
	TotalUnits    int                  `json:"total_units"`
	BlastShare    float64              `json:"blast_share"`
	Tests         []SelectedTest       `json:"tests"`
	Narrowed      []model.NarrowedTest `json:"narrowed,omitempty"`
	Widening      []Widening           `json:"widening"`
	Warnings      []Widening           `json:"warnings"`
	Unresolved    []model.Unresolved   `json:"unresolved"`
	Hubs          []ImpactHub          `json:"hubs"`
	Commands      []Command            `json:"commands"`
	Notes         []string             `json:"notes"`
}

var errSimulatedEdit = errors.New("simulated pre-edit content modification")

func parseImpactStatus(s string) (byte, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "", "M":
		return 'M', nil
	case "A":
		return 'A', nil
	case "D":
		return 'D', nil
	default:
		return 0, fmt.Errorf("invalid status %q (want M, A or D)", s)
	}
}

// ImpactPreview runs the real fail-closed selector.Run + dynamic-layer pipeline over synthetic file changes against
// the current working tree (or opt.Rev) with zero disk mutation.
func (ix *Index) ImpactPreview(ctx context.Context, opt ImpactOptions) (ImpactResult, error) {
	order, ok := rules.NormalizeOrder(opt.Order)
	if !ok {
		return ImpactResult{}, fmt.Errorf("order: invalid value %q (want %q or %q)", opt.Order, rules.OrderAlpha, rules.OrderFailFast)
	}
	defStatus, err := parseImpactStatus(opt.Status)
	if err != nil {
		return ImpactResult{}, err
	}

	type simEntry struct {
		path   string
		status byte
	}
	seenPath := map[string]int{}
	var entries []simEntry
	addEntry := func(rawPath string, st byte) error {
		trimmed := strings.TrimSpace(rawPath)
		if trimmed == "" {
			return fmt.Errorf("file path must not be empty")
		}
		p := ix.normalizePath(trimmed)
		hasWinDrive := len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
		if p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") || filepath.IsAbs(p) || hasWinDrive {
			return fmt.Errorf("invalid repo-relative file path %q", rawPath)
		}
		if idx, exists := seenPath[p]; exists {
			entries[idx].status = st
			return nil
		}
		seenPath[p] = len(entries)
		entries = append(entries, simEntry{path: p, status: st})
		return nil
	}
	for _, f := range opt.Files {
		if err := addEntry(f, defStatus); err != nil {
			return ImpactResult{}, err
		}
	}
	for _, ch := range opt.Changes {
		st, err := parseImpactStatus(ch.Status)
		if err != nil {
			return ImpactResult{}, err
		}
		if err := addEntry(ch.Path, st); err != nil {
			return ImpactResult{}, err
		}
	}
	if len(entries) == 0 {
		return ImpactResult{}, fmt.Errorf("files must not be empty")
	}

	// Obtain the clean baseline tree (working tree when Rev == "", otherwise commit tree).
	var tree0 tree.Tree
	resolvedRev := ""
	if strings.TrimSpace(opt.Rev) == "" {
		head, err := ix.repo.RevParse(ctx, "HEAD")
		if err != nil {
			return ImpactResult{}, err
		}
		_, wt, err := ix.repo.Snapshot(ctx, head)
		if err != nil {
			return ImpactResult{}, err
		}
		tree0 = wt
	} else {
		oid, err := ix.repo.RevParse(ctx, strings.TrimSpace(opt.Rev))
		if err != nil {
			return ImpactResult{}, err
		}
		resolvedRev = oid
		ct, err := ix.memo.commitTree(ctx, ix.repo, oid)
		if err != nil {
			return ImpactResult{}, err
		}
		tree0 = ct
	}

	rf, rulesKey, rerr := ix.loadRules(tree0)

	// Build synthetic BaseTree, HeadTree, perturbedBaseTree (for fail-closed ClassifyChange & BodyGuard), and selector.Changed.
	baseRemoved := map[string]bool{}
	headRemoved := map[string]bool{}
	headAdded := map[string][]byte{}
	perturbedMod := map[string]bool{}
	var selChanged []selector.Changed
	var outChanges []ImpactChange

	for _, e := range entries {
		existsIn0 := tree0.Has(e.path)
		st := e.status
		switch st {
		case 'M':
			if !existsIn0 {
				// Previewing 'M' on a not-yet-created path: synthesize it in HeadTree as an added file so unknown/unreferenced/rule checks fire.
				headAdded[e.path] = placeholderBytes(e.path)
				selChanged = append(selChanged, selector.Changed{Path: e.path, Status: 'A', NewMode: "100644"})
			} else {
				perturbedMod[e.path] = true
				selChanged = append(selChanged, selector.Changed{Path: e.path, Status: 'M', OldMode: "100644", NewMode: "100644"})
			}
		case 'A':
			if existsIn0 {
				baseRemoved[e.path] = true
			} else {
				headAdded[e.path] = placeholderBytes(e.path)
			}
			selChanged = append(selChanged, selector.Changed{Path: e.path, Status: 'A', NewMode: "100644"})
		case 'D':
			if existsIn0 {
				headRemoved[e.path] = true
			} else {
				// Simulate deleting a hypothetical path that existed in base.
				headRemoved[e.path] = true
			}
			selChanged = append(selChanged, selector.Changed{Path: e.path, Status: 'D', OldMode: "100644"})
		}
		outChanges = append(outChanges, ImpactChange{Path: e.path, Status: string(st)})
	}

	analyzeBase := tree0
	if len(baseRemoved) > 0 {
		analyzeBase = newOverlayTree(tree0, nil, baseRemoved)
	}
	headTree := tree0
	if len(headAdded) > 0 || len(headRemoved) > 0 {
		headTree = newOverlayTree(tree0, headAdded, headRemoved)
	}
	classifyBase := analyzeBase
	if len(perturbedMod) > 0 {
		classifyBase = &perturbedTree{Tree: analyzeBase, unreadable: perturbedMod}
	}

	rawEcos := Ecosystems(rf)
	in := selector.Input{
		Base:        "current",
		Head:        "preview",
		Changed:     selChanged,
		BaseTree:    analyzeBase,
		HeadTree:    headTree,
		Scanner:     ix.cache,
		Rules:       rf,
		RulesErr:    rerr,
		DisableNoop: true,
	}
	for _, e := range rawEcos {
		me := memoEco{Ecosystem: e, m: &ix.memo, rules: rulesKey}
		in.Ecos = append(in.Ecos, impactEco{
			Ecosystem:    me,
			classifyBase: classifyBase,
		})
	}

	if selector.NeedsAnalysis(in) {
		if err := ix.prefetchTree(ctx, headTree, rf, rawEcos, rulesKey); err != nil {
			return ImpactResult{}, err
		}
		if analyzeBase != headTree {
			if err := ix.prefetchTree(ctx, analyzeBase, rf, rawEcos, rulesKey); err != nil {
				return ImpactResult{}, err
			}
		}
	}

	res := selector.Run(ctx, in)
	ix.memo.prune()
	ix.cache.Flush()

	// Dynamic narrowing: pass classifyBase as in.BaseTree so function-level body guards treat unedited 'M' files conservatively as whole-file edits,
	// while file-level dynamic records still narrow away unrelated widened test units.
	dynIn := in
	dynIn.BaseTree = classifyBase
	ch := Change{Base: "current", Head: "preview", Dynamic: opt.Dynamic, Order: order}
	sel := ix.applyDynamic(ctx, ch, dynIn, res)

	effOrder := order
	if effOrder == "" {
		effOrder = rf.TestOrder()
	}
	if effOrder == rules.OrderFailFast {
		selector.OrderFailFast(&sel, res, nil)
		sel.Order = rules.OrderFailFast
	}
	ix.attachRunnerSetup(rf, headTree, &sel)
	sel.ConfigStripCoverage = rf.StripCoverage()
	ix.annotateKnownFlaky(&sel)

	// Determine true TotalUnits and g.Unresolved even when selector.Run exited early on TierFull (e.g. Makefile / broken bgraph.toml).
	totalUnits := sel.IndexStats["units"]
	g := res.Graph
	if g == nil || (totalUnits == 0 && sel.Scope == model.TierFull) {
		var analyses []*eco.Analysis
		var units []model.TestUnit
		for _, e := range rawEcos {
			a, err := (memoEco{Ecosystem: e, m: &ix.memo, rules: rulesKey}).Analyze(ctx, headTree, ix.cache)
			if err != nil || a == nil {
				continue
			}
			analyses = append(analyses, a)
			units = append(units, a.Tests...)
		}
		totalUnits = len(selector.DedupUnits(units))
		if g == nil && len(analyses) > 0 {
			g = graph.Build(append(analyses, eco.LinkAnalysis(headTree))...)
		}
	}

	// Collect unresolved imports whose scope triggers on any previewed file or reached node.
	var inScopeUnres []model.Unresolved
	if g != nil {
		var tm eco.TriggerMatcher
		checkPaths := make([]string, 0, len(entries)+len(res.Reach))
		for _, e := range entries {
			checkPaths = append(checkPaths, e.path)
		}
		for p := range res.Reach {
			if !strings.HasPrefix(p, "<") {
				checkPaths = append(checkPaths, p)
			}
		}
		for _, u := range g.Unresolved {
			for _, p := range checkPaths {
				if tm.Triggers(u, p) {
					inScopeUnres = append(inScopeUnres, u)
					break
				}
			}
		}
	}

	cmdOpt := opt.CommandOptions
	if cmdOpt.Order == "" && effOrder == rules.OrderFailFast {
		cmdOpt.Order = rules.OrderFailFast
	}
	if cmdOpt.Root == "" {
		cmdOpt.Root = ix.Root()
	}
	plan, err := Commands(sel, cmdOpt)
	if err != nil {
		return ImpactResult{}, err
	}

	effScope := sel.Scope
	if plan.Scope == model.TierFull && effScope != model.TierFull {
		effScope = model.TierFull
	}

	selectedTotal := len(sel.Tests)
	preciseTotal := 0
	widenedTotal := 0
	for _, t := range sel.Tests {
		if t.Widened {
			widenedTotal++
		} else {
			preciseTotal++
		}
	}
	if effScope == model.TierFull {
		selectedTotal = totalUnits
		widenedTotal = totalUnits
		preciseTotal = 0
	}

	blastShare := 0.0
	if effScope == model.TierFull {
		blastShare = 1.0
	} else if totalUnits > 0 {
		blastShare = math.Round((float64(selectedTotal)/float64(totalUnits))*10000) / 10000
	}

	risk, riskReason := ComputeImpactRisk(effScope, selectedTotal, totalUnits, blastShare, sel.Widening, len(inScopeUnres))

	maxHubs := opt.MaxHubs
	if maxHubs <= 0 {
		maxHubs = 5
	}
	queriedSet := make(map[string]bool, len(entries))
	for _, e := range entries {
		queriedSet[e.path] = true
	}
	hubs := computeImpactHubs(g, res.Reach, sel.Tests, queriedSet, maxHubs)

	notes := slices.Clone(ix.Warnings())
	notes = append(notes, plan.Notes...)
	if notes == nil {
		notes = []string{}
	}
	tests := sel.Tests
	if tests == nil {
		tests = []SelectedTest{}
	}
	widenings := sel.Widening
	if widenings == nil {
		widenings = []Widening{}
	}
	warnings := sel.Warnings
	if warnings == nil {
		warnings = []Widening{}
	}
	if inScopeUnres == nil {
		inScopeUnres = []model.Unresolved{}
	}
	cmds := plan.Commands
	if cmds == nil {
		cmds = []Command{}
	}

	return ImpactResult{
		Rev:           resolvedRev,
		Order:         sel.Order,
		Changes:       outChanges,
		Scope:         effScope,
		Risk:          risk,
		RiskReason:    riskReason,
		SelectedTotal: selectedTotal,
		PreciseTotal:  preciseTotal,
		WidenedTotal:  widenedTotal,
		NarrowedTotal: len(sel.Narrowed),
		TotalUnits:    totalUnits,
		BlastShare:    blastShare,
		Tests:         tests,
		Narrowed:      sel.Narrowed,
		Widening:      widenings,
		Warnings:      warnings,
		Unresolved:    inScopeUnres,
		Hubs:          hubs,
		Commands:      cmds,
		Notes:         notes,
	}, nil
}

// ComputeImpactRisk applies bgraph's fail-closed blast-radius risk policy.
func ComputeImpactRisk(scope Tier, selected, totalUnits int, blastShare float64, widenings []Widening, unresolvedInScope int) (ImpactRisk, string) {
	if scope == model.TierFull {
		return RiskUnknown, "scope=full requires running the entire test suite"
	}
	if unresolvedInScope > 0 {
		return RiskUnknown, fmt.Sprintf("%d unresolved/dynamic import(s) in scope may also depend on the target files", unresolvedInScope)
	}
	for _, w := range widenings {
		switch w.Reason {
		case model.ReasonUnknownImport, model.ReasonDynamicImport, model.ReasonAmbiguousImport, model.ReasonUncertainScan:
			return RiskUnknown, fmt.Sprintf("widened by %s (%s)", w.Reason, w.Path)
		}
	}
	if totalUnits == 0 {
		return RiskUnknown, "repository has 0 indexed test units"
	}
	if scope == model.TierModule || scope == model.TierPackage || len(widenings) > 0 {
		reason := fmt.Sprintf("scope widened to %s", scope)
		if len(widenings) > 0 {
			reason = fmt.Sprintf("triggered %s widening (%s)", widenings[0].Reason, widenings[0].Path)
		}
		return RiskHigh, reason
	}
	if blastShare >= 0.25 || selected >= 25 {
		return RiskHigh, fmt.Sprintf("large blast radius: %d/%d test units (%.1f%%)", selected, totalUnits, blastShare*100)
	}
	if selected > 3 || blastShare >= 0.10 {
		return RiskMedium, fmt.Sprintf("precise graph selection with moderate fan-out: %d/%d test units (%.1f%%)", selected, totalUnits, blastShare*100)
	}
	return RiskLow, fmt.Sprintf("strictly precise selection with 0 unresolved imports: %d/%d test units (%.1f%%)", selected, totalUnits, blastShare*100)
}

func computeImpactHubs(g *graph.Graph, reach graph.Reach, tests []SelectedTest, queried map[string]bool, maxHubs int) []ImpactHub {
	if g == nil || len(reach) == 0 || maxHubs <= 0 {
		return []ImpactHub{}
	}
	throughCount := map[string]int{}
	normalizeHub := func(node string) (string, bool) {
		if queried[node] {
			return "", false
		}
		if strings.HasPrefix(node, "<") && strings.HasSuffix(node, ">") {
			// Map package/library virtual nodes like "<golib:internal/model>" to their package directory when distinct from queried dirs.
			inner := node[1 : len(node)-1]
			_, rest, ok := strings.Cut(inner, ":")
			if !ok || rest == "" {
				return "", false
			}
			// Only surface library/export hubs, not leaf test virtual nodes ("<go:...>", "<jvm:...>").
			if !strings.HasPrefix(inner, "golib:") && !strings.HasPrefix(inner, "dart-exports:") && !strings.HasPrefix(inner, "node-barrel:") {
				return "", false
			}
			if queried[rest] {
				return "", false
			}
			if strings.HasPrefix(inner, "node-barrel:") {
				return rest, true
			}
			for q := range queried {
				if path.Dir(q) == rest {
					return "", false
				}
			}
			return rest, true
		}
		if g.Role(node) == model.RoleTest {
			return "", false
		}
		return node, true
	}

	for _, t := range tests {
		if t.Widened {
			continue
		}
		start := ""
		if _, ok := reach[t.Unit]; ok {
			start = t.Unit
		} else {
			for _, f := range t.Files {
				if _, ok := reach[f]; ok {
					start = f
					break
				}
			}
		}
		if start == "" {
			continue
		}
		seenForUnit := map[string]bool{}
		cur := start
		for i := 0; i < 1000; i++ {
			st, ok := reach[cur]
			if !ok || st.Seed {
				break
			}
			if hub, keep := normalizeHub(cur); keep && !seenForUnit[hub] {
				seenForUnit[hub] = true
				throughCount[hub]++
			}
			cur = st.Via
		}
	}

	var hubs []ImpactHub
	for p, cnt := range throughCount {
		depCnt := len(g.DirectDependents(p))
		if depCnt == 0 {
			depCnt = len(g.DirectDependents("<golib:" + p + ">"))
		}
		if cnt < 2 && depCnt < 2 {
			continue
		}
		hubs = append(hubs, ImpactHub{
			Path:             p,
			TestsThrough:     cnt,
			DirectDependents: max(depCnt, cnt),
		})
	}
	slices.SortFunc(hubs, func(a, b ImpactHub) int {
		if a.TestsThrough != b.TestsThrough {
			return b.TestsThrough - a.TestsThrough
		}
		if a.DirectDependents != b.DirectDependents {
			return b.DirectDependents - a.DirectDependents
		}
		return strings.Compare(a.Path, b.Path)
	})
	if len(hubs) > maxHubs {
		hubs = hubs[:maxHubs]
	}
	if hubs == nil {
		return []ImpactHub{}
	}
	return hubs
}

func placeholderBytes(p string) []byte {
	switch path.Ext(p) {
	case ".go":
		pkg := path.Base(path.Dir(p))
		if pkg == "." || pkg == "/" || pkg == "" {
			pkg = "main"
		}
		pkg = strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
				return r
			}
			return '_'
		}, pkg)
		return []byte("package " + pkg + "\n")
	case ".json":
		return []byte("{}\n")
	default:
		return []byte("\n")
	}
}

type impactEco struct {
	eco.Ecosystem
	classifyBase tree.Tree
}

func (ie impactEco) ClassifyChange(p string, _, head tree.Tree, a *eco.Analysis) ([]model.Widening, bool) {
	return ie.Ecosystem.ClassifyChange(p, ie.classifyBase, head, a)
}

type perturbedTree struct {
	tree.Tree
	unreadable map[string]bool
}

func (pt *perturbedTree) Read(p string) ([]byte, error) {
	if pt.unreadable[p] {
		return nil, errSimulatedEdit
	}
	return pt.Tree.Read(p)
}

func (pt *perturbedTree) Key(p string) string {
	if pt.unreadable[p] {
		return ""
	}
	return pt.Tree.Key(p)
}

func (pt *perturbedTree) Links() []tree.Link         { return tree.LinksOf(pt.Tree) }
func (pt *perturbedTree) Aliases() map[string]string { return tree.AliasesOf(pt.Tree) }

type overlayTree struct {
	base    tree.Tree
	added   map[string][]byte
	removed map[string]bool
	files   []string
	dirs    map[string]bool
	fold    map[string][]string
}

func newOverlayTree(base tree.Tree, added map[string][]byte, removed map[string]bool) *overlayTree {
	ot := &overlayTree{
		base:    base,
		added:   added,
		removed: removed,
		dirs:    map[string]bool{},
		fold:    map[string][]string{},
	}
	seen := map[string]bool{}
	for _, f := range base.Files() {
		if removed[f] {
			continue
		}
		seen[f] = true
		ot.files = append(ot.files, f)
	}
	for f := range added {
		if !removed[f] && !seen[f] {
			seen[f] = true
			ot.files = append(ot.files, f)
		}
	}
	slices.Sort(ot.files)
	for _, f := range ot.files {
		for d := path.Dir(f); d != "." && d != "/" && d != ""; d = path.Dir(d) {
			ot.dirs[d] = true
		}
		if len(ot.files) > 0 {
			ot.dirs["."] = true
		}
		k := strings.ToLower(f)
		ot.fold[k] = append(ot.fold[k], f)
	}
	return ot
}

func (ot *overlayTree) Files() []string { return ot.files }

func (ot *overlayTree) Has(p string) bool {
	if ot.removed[p] {
		return false
	}
	if _, ok := ot.added[p]; ok {
		return true
	}
	return ot.base.Has(p)
}

func (ot *overlayTree) IsDir(p string) bool { return ot.dirs[p] }

func (ot *overlayTree) Read(p string) ([]byte, error) {
	if ot.removed[p] {
		return nil, fs.ErrNotExist
	}
	if b, ok := ot.added[p]; ok {
		return slices.Clone(b), nil
	}
	return ot.base.Read(p)
}

func (ot *overlayTree) Key(p string) string {
	if ot.removed[p] {
		return ""
	}
	if b, ok := ot.added[p]; ok {
		return tree.BlobKey(b)
	}
	return ot.base.Key(p)
}

func (ot *overlayTree) FoldLookup(p string) []string { return ot.fold[strings.ToLower(p)] }
func (ot *overlayTree) Links() []tree.Link           { return tree.LinksOf(ot.base) }
func (ot *overlayTree) Aliases() map[string]string   { return tree.AliasesOf(ot.base) }
