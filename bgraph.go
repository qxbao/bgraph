// Package bgraph is the library API for Go programs embedding bgraph: multi-language affected-test selection, fail-closed.
//
//	idx, err := bgraph.Open(root, bgraph.Options{})
//	sel, err := idx.Select(ctx, bgraph.Change{Base: "origin/main", Worktree: true})
package bgraph

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/qxbao/bgraph/internal/audit"
	"github.com/qxbao/bgraph/internal/contract"
	"github.com/qxbao/bgraph/internal/dynamic/dartdyn"
	"github.com/qxbao/bgraph/internal/dynamic/elixirdyn"
	"github.com/qxbao/bgraph/internal/dynamic/godyn"
	"github.com/qxbao/bgraph/internal/dynamic/nodedyn"
	"github.com/qxbao/bgraph/internal/dynamic/phpdyn"
	"github.com/qxbao/bgraph/internal/dynamic/pydyn"
	"github.com/qxbao/bgraph/internal/dynamic/rbdyn"
	"github.com/qxbao/bgraph/internal/dynamic/rustdyn"
	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/cpp"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/eco/dotnet"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/eco/jvm"
	"github.com/qxbao/bgraph/internal/eco/node"
	"github.com/qxbao/bgraph/internal/eco/php"
	"github.com/qxbao/bgraph/internal/eco/python"
	"github.com/qxbao/bgraph/internal/eco/ruby"
	"github.com/qxbao/bgraph/internal/eco/rust"
	"github.com/qxbao/bgraph/internal/eco/swift"
	"github.com/qxbao/bgraph/internal/eco/zig"
	"github.com/qxbao/bgraph/internal/gitx"
	"github.com/qxbao/bgraph/internal/glob"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/resultcache"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// Public types (aliases of the internal types, to keep a single definition).
type (
	Selection    = model.Selection
	SelectedTest = model.SelectedTest
	Widening     = model.Widening
	Tier         = model.Tier
	// UnresolvedImport is an import the graph could not resolve (Index.Unresolved, DependentsResult.Unresolved).
	UnresolvedImport = model.Unresolved
	// CachedTest is a precise test unit elided by the opt-in TASTING verifying-trace result cache.
	CachedTest = model.CachedTest
)

// Options configures Index.
type Options struct {
	// StateDir: durable index directory (an embedding program may pass its own state directory). Empty → the user's cache directory
	// (scancache.DefaultDir). Open fails when it (or $BGRAPH_CACHE_DIR) lies inside the repository: its files would be changes
	// of the working tree.
	StateDir string
	// MemoryOnly: do not write the durable cache (tests, one-shot runs). The dynamic layer still reads and writes its records
	// under StateDir when one is given.
	MemoryOnly bool
	// OneShot: the Index serves a single command and is then closed (the CLI's affected, command, impact, audit...). It skips
	// capturing the working-tree freshness probe (a stat of every working-tree file and directory) whose only use is reusing
	// a snapshot across later calls on the same Index; every working-tree snapshot is then taken afresh. Long-lived callers
	// (MCP server, daemon, library users) leave it false.
	OneShot bool
	// Python: interpreter of the dynamic layer (docs/dynamic-layer.md §5), overriding bgraph.toml [dynamic_layer] python. A path with
	// a separator is relative to the repo root; a bare name is looked up on PATH.
	Python string
	// TrustNativeEnv forces [dynamic_layer] trust_native_env = true (records and fingerprints use the trusting collector ID).
	TrustNativeEnv bool
	// Node: node executable of the dynamic layer (docs/dynamic-layer.md §8), overriding bgraph.toml [dynamic_layer] node.
	Node string
	// Ruby: Ruby executable of the dynamic layer (docs/dynamic-layer.md §10), overriding bgraph.toml [dynamic_layer] ruby.
	Ruby string
	// PHP: PHP executable of the dynamic layer (docs/dynamic-layer.md §11), overriding bgraph.toml [dynamic_layer] php.
	PHP string
	// Go: go command of the dynamic layer, overriding bgraph.toml [dynamic_layer] go.
	Go string
	// Cargo: cargo command of the dynamic layer, overriding bgraph.toml [dynamic_layer] cargo.
	Cargo string
	// Dart: dart executable of the dynamic layer (docs/dynamic-layer.md §14), overriding bgraph.toml [dynamic_layer] dart.
	Dart string
	// Flutter: flutter executable of the dynamic layer (docs/dynamic-layer.md §14), overriding bgraph.toml [dynamic_layer] flutter.
	Flutter string
	// Elixir: elixir executable of the dynamic layer, overriding bgraph.toml [dynamic_layer] elixir.
	Elixir string
	// RunnerArgs: arguments the caller adds to a test runner's command (-tags dev, -m "not slow"...), by runner ("go", "pytest",
	// "jest"...) or "<runner>@<project directory>" (a project of a monorepo; wins over "<runner>"). They replace bgraph.toml
	// [runner_args] entries with the same key. The dynamic layer records with them and uses a record only when they still match
	// (docs/dynamic-layer.md "Runner arguments"); flags that only change reporting or scheduling (-v, -count=1...) are ignored.
	RunnerArgs map[string][]string
	// RunnerEnv: environment variables (KEY=VALUE) the caller sets for a test runner, same keys and rules as RunnerArgs (bgraph.toml
	// [runner_env]).
	RunnerEnv map[string][]string
}

// Index is the index of one repo. It keeps the scan cache between Select calls (the MCP server lives for the whole session).
type Index struct {
	repo  *gitx.Repo
	cache *scancache.Cache
	opt   Options
	memo  memo
	// stateDir: where the dynamic layer keeps its records (empty: none, the layer cannot narrow).
	stateDir string
	probes   pydyn.ProbeCache
	// nodeProbes caches the node executable's description (docs/dynamic-layer.md §8.4).
	nodeProbes nodedyn.ProbeCache
	// rubyProbes caches the Ruby executable's description (docs/dynamic-layer.md §10.5).
	rubyProbes rbdyn.ProbeCache
	// phpProbes caches the PHP executable's probe (docs/dynamic-layer.md §11.5).
	phpProbes phpdyn.ProbeCache
	// goProbes caches the go command's probe (go env).
	goProbes godyn.ProbeCache
	// rustProbes caches the cargo/rustc toolchain probe.
	rustProbes rustdyn.ProbeCache
	// dartProbes caches the dart and flutter toolchain probes (docs/dynamic-layer.md §14.5).
	dartProbes dartdyn.ProbeCache
	// resCache is the lazily opened TASTING verifying-trace result cache (<stateDir>/results.sqlite).
	resCacheMu sync.Mutex
	resCache   *resultcache.Store
	// elixirProbes caches the Elixir/OTP toolchain probe.
	elixirProbes elixirdyn.ProbeCache
}

// Open opens the repo containing root.
func Open(ctx context.Context, root string, opt Options) (*Index, error) {
	r, err := gitx.Open(ctx, root)
	if err != nil {
		return nil, err
	}
	for _, m := range []map[string][]string{opt.RunnerArgs, opt.RunnerEnv} {
		for k := range m {
			if !runnerKeyValid(k) {
				return nil, fmt.Errorf("runner arguments: invalid key %q (want <runner> or <runner>@<project directory>)", k)
			}
		}
	}
	for k, env := range opt.RunnerEnv {
		for _, e := range env {
			if !rules.ValidEnvEntry(e) {
				return nil, fmt.Errorf("runner environment %q: %q is not KEY=VALUE", k, e)
			}
		}
	}
	stateDir := strings.TrimSpace(opt.StateDir)
	if stateDir != "" {
		absState, err := filepath.Abs(stateDir)
		if err != nil {
			return nil, fmt.Errorf("state dir: %w", err)
		}
		stateDir = absState
		if err := scancache.CheckOutsideRepo(stateDir, r.Root); err != nil {
			return nil, fmt.Errorf("state dir: %w", err)
		}
	}
	ix := &Index{repo: r, cache: scancache.New(), opt: opt, stateDir: stateDir}
	ix.memo.noProbe = opt.OneShot
	if !opt.MemoryOnly {
		dir := stateDir
		if dir == "" {
			dir, err = scancache.DefaultDir(r.Root)
			if errors.Is(err, scancache.ErrStateInRepo) {
				return nil, err
			}
			if err != nil {
				ix.cache.Warn("scancache: cannot locate default cache directory, using in-memory cache: %v", err)
			}
		}
		if err == nil && dir != "" {
			// scancache.Open fails only on an empty dir; a store it cannot use degrades to memory with its own warning.
			if c, err := scancache.Open(dir); err == nil {
				ix.cache = c
			}
			ix.memo.dir = dir
			ix.stateDir = dir
		}
	}
	r.LinkCache = ix.cache
	return ix, nil
}

// Warnings returns warnings about the durable cache store (downgraded to memory, corrupt files replaced...). They do not affect correctness.
func (ix *Index) Warnings() []string { return ix.cache.Warnings() }

// Root is the repo root.
func (ix *Index) Root() string { return ix.repo.Root }

// StateDir is the durable state directory in use (scan cache, analysis snapshots, dynamic records); "" when the index is
// memory-only.
func (ix *Index) StateDir() string { return ix.stateDir }

// Close writes the durable cache and releases the long-lived git process.
func (ix *Index) Close() error {
	ix.closeResultStore()
	ix.cache.Close()
	return ix.repo.Close()
}

// Change describes the change to select tests for.
type Change struct {
	Base string // base ref or OID; empty â full (no_base)
	// Head: target commit; empty or Worktree=true â the working tree (including staged, unstaged and untracked parts).
	Head             string
	Worktree         bool
	PreviouslyFailed []string
	// Dynamic: whether the dynamic layer (docs/dynamic-layer.md) narrows widened units. DynamicDefault follows bgraph.toml
	// [dynamic_layer] ecosystems.
	Dynamic DynamicMode
	// SkipNoop: enable the pure-Go fail-closed semantic no-op diff filter (same as bgraph.toml [precision] semantic_noop = true).
	SkipNoop bool
	// ReusePassed opts into the TASTING verifying-trace result cache: precise units with zero unresolved/dynamic/pattern/fixture
	// edges in their closure and a verified passing cache hit (not in PreviouslyFailed) are elided into Selection.CachedPassed.
	ReusePassed bool
	// Exclude: glob patterns (bgraph.toml syntax, forward slashes, relative to the repository root, e.g. ".tool/state/**") of
	// changed files that are inputs of no test, such as an embedding program's own state files in the working tree. Matching
	// changed files are dropped from the change set before selection (not in Selection.Changed, no widening, no seed); the
	// trees and the graph are unchanged. A plain data file is dropped even inside a project or package; a file is kept, with a
	// rule_rejected warning, when something references it (import, embed, include, a path literal in a test...), when it is
	// code, a test, a manifest, a config, a lockfile or generated output, or when a symbolic link or a submodule is involved.
	// An invalid pattern makes Select return an error.
	Exclude []string
	// Order: "" (follows bgraph.toml [options] order, default "alpha"), "alpha", or "fail-fast" ("fail_fast" accepted).
	// Strictly decouples selection from ordering: permutes Selection.Tests without dropping or adding any test.
	Order string
}

// Select computes the selection. Infrastructure errors (git cannot run) return an error; everything else uncertain becomes a widening in the Selection.
func (ix *Index) Select(ctx context.Context, ch Change) (Selection, error) {
	order, ok := rules.NormalizeOrder(ch.Order)
	if !ok {
		return Selection{}, fmt.Errorf("order: invalid value %q (want %q or %q)", ch.Order, rules.OrderAlpha, rules.OrderFailFast)
	}
	in := selector.Input{Head: ch.Head, PreviouslyFailed: ch.PreviouslyFailed, Scanner: ix.cache, SkipNoop: ch.SkipNoop}
	for _, e := range ch.Exclude {
		p, err := glob.Compile(e)
		if err != nil {
			return Selection{}, fmt.Errorf("exclude: %w", err)
		}
		in.Exclude = append(in.Exclude, p)
	}
	if ch.Base == "" {
		return noBase(in, "no base"), nil
	}
	base, err := ix.memo.revParse(ctx, ix.repo, ch.Base)
	if err != nil {
		msg := err.Error()
		if sh, e2 := ix.repo.IsShallow(ctx); e2 == nil && sh {
			msg = "shallow clone has no base: " + msg
		}
		return noBase(in, msg), nil
	}
	in.Base = base
	var bt *gitx.CommitTree
	if ch.Worktree || ch.Head == "" {
		bt, err = ix.memo.commitTree(ctx, ix.repo, base)
		if err != nil {
			return Selection{}, err
		}
		change, wt, err := ix.snapshotWorkingTree(ctx, base, bt)
		if err != nil {
			return Selection{}, err
		}
		in.HeadTree = wt
		for _, f := range change.Files {
			if localRules(f) {
				continue
			}
			in.Changed = append(in.Changed, selector.Changed{Path: f.Path, Status: byte(f.Status), OldMode: f.OldMode, NewMode: f.NewMode})
		}
	} else {
		head, err := ix.memo.revParse(ctx, ix.repo, ch.Head)
		if err != nil {
			return Selection{}, fmt.Errorf("head: %w", err)
		}
		in.Head = head
		ht, err := ix.memo.commitTree(ctx, ix.repo, head)
		if err != nil {
			return Selection{}, err
		}
		in.HeadTree = ht
		// in.Head (a commit head fetched above) must survive an eviction triggered by fetching the base.
		bt, err = ix.memo.commitTree(ctx, ix.repo, base, in.Head)
		if err != nil {
			return Selection{}, err
		}
	}
	in.BaseTree = bt
	if in.Changed == nil && !ch.Worktree && ch.Head != "" {
		in.Changed = diffTrees(bt, in.HeadTree.(*gitx.CommitTree))
	}
	rf, rulesKey, rerr := ix.loadRules(in.HeadTree)
	in.Rules, in.RulesErr = rf, rerr
	for _, e := range Ecosystems(rf) {
		in.Ecos = append(in.Ecos, memoEco{Ecosystem: e, m: &ix.memo, rules: rulesKey})
	}
	// Scan the cache-missing parts of both trees in parallel only when selection will run tree analysis
	// (unchanged files hit the cache by blob OID and are not read; files excluded by [index] exclude or belonging
	// to already-cached commit-tree analyses are skipped).
	if selector.NeedsAnalysis(in) {
		if err := ix.prefetchTree(ctx, in.HeadTree, rf, in.Ecos, rulesKey); err != nil {
			return Selection{}, err
		}
		if err := ix.prefetchTree(ctx, bt, rf, in.Ecos, rulesKey); err != nil {
			return Selection{}, err
		}
	}
	res := selector.Run(ctx, in)
	ix.memo.prune()
	ix.cache.Flush()
	sel := ix.applyDynamic(ctx, ch, in, res)
	ix.attachRunnerSetup(rf, in.HeadTree, &sel)
	sel.ConfigStripCoverage = rf.StripCoverage()
	ix.annotateKnownFlaky(&sel)
	sel = ix.applyResultCache(ch, in, res, rulesKey, sel)
	effOrder := order
	if effOrder == "" {
		effOrder = rf.TestOrder()
	}
	if effOrder == rules.OrderFailFast {
		selector.OrderFailFast(&sel, res, ch.PreviouslyFailed)
		sel.Order = rules.OrderFailFast
	}
	return sel, nil
}

// UnitDurations returns recorded median execution durations (seconds) per test unit from durable audit history, or nil
// when no history database exists yet.
func (ix *Index) UnitDurations() map[string]float64 {
	return audit.LoadUnitDurations(ix.stateDir)
}

func (ix *Index) annotateKnownFlaky(sel *Selection) {
	if ix.stateDir == "" || len(sel.Tests) == 0 {
		return
	}
	flaky := audit.LoadKnownFlakyUnits(ix.stateDir)
	if len(flaky) == 0 {
		return
	}
	for i := range sel.Tests {
		if flaky[sel.Tests[i].Unit] {
			sel.Tests[i].Flaky = true
			continue
		}
		for _, f := range sel.Tests[i].Files {
			if flaky[f] {
				sel.Tests[i].Flaky = true
				break
			}
		}
	}
}

// prefetchTree prefetches cache-missing files of t, skipping files whose ecosystem analyses are already cached
// (in memory or on disk for commit trees, and via pointer or per-ecosystem content digest for working trees).
func (ix *Index) prefetchTree(ctx context.Context, t tree.Tree, rf *rules.File, ecos []eco.Ecosystem, rulesKey string) error {
	var cached map[string]bool
	switch tr := t.(type) {
	case *gitx.CommitTree:
		cached = ix.memo.cachedEcos(tr, ecos, rulesKey)
	case *gitx.WorkTree:
		cached = ix.memo.cachedWorkTreeEcos(tr, ecos, rulesKey)
	}
	if len(cached) > 0 {
		if len(cached) == len(ecos) {
			return nil
		}
		files := withoutExcluded(t.Files(), rf)
		var need []string
		for _, p := range files {
			if scancache.NeedsPrefetch(p, cached) {
				need = append(need, p)
			}
		}
		if len(need) == 0 {
			return nil
		}
		return ix.cache.Prefetch(ctx, t, need, 0)
	}
	return ix.cache.Prefetch(ctx, t, withoutExcluded(t.Files(), rf), 0)
}

// Ecosystems are the supported ecosystems; with bgraph.toml [index] exclude they analyze the trees without the excluded files.
func Ecosystems(rf *rules.File) []eco.Ecosystem {
	return withExclude([]eco.Ecosystem{node.New(rf), rust.New(rf), python.New(rf), dotnet.New(rf), jvm.New(rf), golang.New(rf), php.New(rf), ruby.New(rf), swift.New(), cpp.New(), dart.New(rf), elixir.New(rf), zig.New()}, rf)
}

// loadRules reads bgraph.toml of tree t, or, when t has none, the one on disk at the repository root: a bgraph.toml that git
// ignores or that is in no commit (a local configuration the repository does not share) still applies, in the working tree and
// with Change.Head naming a commit without it. key is the content (memo key of the analyses), empty without a file.
func (ix *Index) loadRules(t tree.Tree) (rf *rules.File, key string, err error) {
	var b []byte
	if t.Has(rules.FileName) {
		if b, err = t.Read(rules.FileName); err != nil {
			return nil, "", err
		}
	} else if b, err = os.ReadFile(filepath.Join(ix.repo.Root, rules.FileName)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("%s: %w", rules.FileName, err)
	}
	rf, err = rules.Parse(rules.FileName, b)
	return rf, string(b), err
}

// diskIndexExcludes reads explicit [index] exclude patterns from <repoRoot>/bgraph.toml on disk for accelerating
// `git status --untracked-files=all` on working-tree snapshots. Returns nil on missing or invalid bgraph.toml (fail-closed),
// and skips any pattern that could match bgraph.toml or overlap a [[rule]]/[[generated]]/[[config]]/[[dynamic]] declaration.
func (ix *Index) diskIndexExcludes() []string {
	b, err := os.ReadFile(filepath.Join(ix.repo.Root, rules.FileName))
	if err != nil {
		return nil
	}
	rf, err := rules.Parse(rules.FileName, b)
	if err != nil || !rf.HasExclude() {
		return nil
	}
	var guarded []*glob.Pattern
	addPat := func(raw string) {
		if p, err := glob.Compile(raw); err == nil {
			guarded = append(guarded, p)
		}
	}
	for _, r := range rf.Rules {
		guarded = append(guarded, r.Paths...)
	}
	for _, g := range rf.Generated {
		guarded = append(guarded, g.Outputs...)
		guarded = append(guarded, g.Sources...)
	}
	for _, c := range rf.Configs {
		addPat(c.File)
		for _, s := range c.Sources {
			addPat(s)
		}
	}
	for _, d := range rf.Dynamics {
		addPat(d.File)
		guarded = append(guarded, d.Loads...)
	}
	var out []string
	for i, raw := range rf.Index.RawExclude {
		if i >= len(rf.Index.Exclude) {
			break
		}
		ep := rf.Index.Exclude[i]
		if ep.Match(rules.FileName) {
			continue
		}
		epPrefix := ep.StaticPrefix()
		if epPrefix == "" && len(guarded) > 0 {
			continue
		}
		overlaps := false
		for _, gp := range guarded {
			gpPrefix := gp.StaticPrefix()
			if gpPrefix == "" || epPrefix == gpPrefix ||
				strings.HasPrefix(epPrefix, gpPrefix+"/") || strings.HasPrefix(gpPrefix, epPrefix+"/") {
				overlaps = true
				break
			}
		}
		if !overlaps {
			out = append(out, raw)
		}
	}
	return out
}

// snapshotWorkingTree captures a working-tree snapshot against base, accelerating `git status --untracked-files=all`
// with explicit [index] exclude pathspecs ONLY for patterns proven disjoint from every analyzed graph edge
// (direct or EdgePattern), unresolved import scope/trigger/spec, contract bridge edge, and symlink across wt (and bt
// when non-nil). Any overlapping exclude pattern is dropped fail-closed and re-snapshotted so untracked files under
// excluded directories remain visible as plain leaf files and still fire dependents / unresolved import scopes.
func (ix *Index) snapshotWorkingTree(ctx context.Context, base string, bt *gitx.CommitTree) (gitx.Change, *gitx.WorkTree, error) {
	rawExcludes := ix.diskIndexExcludes()
	change, wt, err := ix.memo.snapshotWithExcludes(ctx, ix.repo, base, rawExcludes)
	if err != nil || len(rawExcludes) == 0 {
		return change, wt, err
	}
	rf, rulesKey, rerr := ix.loadRules(wt)
	if rerr != nil || rf == nil || !rf.HasExclude() {
		return ix.memo.snapshotWithExcludes(ctx, ix.repo, base, nil)
	}
	safeExcludes, err := ix.filterSafeSnapshotExcludes(ctx, rawExcludes, wt, bt, rf, rulesKey)
	if err != nil {
		return gitx.Change{}, nil, err
	}
	if len(safeExcludes) == len(rawExcludes) {
		return change, wt, nil
	}
	return ix.memo.snapshotWithExcludes(ctx, ix.repo, base, safeExcludes)
}

func (ix *Index) filterSafeSnapshotExcludes(ctx context.Context, rawExcludes []string, wt *gitx.WorkTree, bt *gitx.CommitTree, rf *rules.File, rulesKey string) ([]string, error) {
	pats := make([]*glob.Pattern, len(rawExcludes))
	overlapped := make([]bool, len(rawExcludes))
	for i, raw := range rawExcludes {
		p, err := glob.Compile(raw)
		if err != nil {
			overlapped[i] = true
			continue
		}
		pats[i] = p
	}
	markAll := func() {
		for i := range overlapped {
			overlapped[i] = true
		}
	}
	allOverlapped := func() bool {
		for _, ov := range overlapped {
			if !ov {
				return false
			}
		}
		return true
	}
	markPath := func(p string) {
		p = cleanSlashPath(p)
		if p == "" {
			return
		}
		for i, ep := range pats {
			if overlapped[i] || ep == nil {
				continue
			}
			if ep.Match(p) || prefixesOverlap(ep.StaticPrefix(), p) {
				overlapped[i] = true
			}
		}
	}
	markPrefix := func(pref string) {
		pref = cleanSlashPath(pref)
		for i, ep := range pats {
			if overlapped[i] || ep == nil {
				continue
			}
			if prefixesOverlap(ep.StaticPrefix(), pref) {
				overlapped[i] = true
			}
		}
	}
	markGlob := func(raw string) {
		gp, err := glob.Compile(raw)
		if err != nil {
			markAll()
			return
		}
		markPrefix(gp.StaticPrefix())
	}

	ecos := Ecosystems(rf)
	trees := []tree.Tree{wt}
	if bt != nil {
		trees = append(trees, bt)
	}
	for _, t := range trees {
		if allOverlapped() {
			break
		}
		if err := ix.prefetchTree(ctx, t, rf, ecos, rulesKey); err != nil {
			return nil, err
		}
		analyses, err := ix.analyzeEcos(ctx, t, ecos, rulesKey)
		ix.cache.Flush()
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			// Fail closed on any analysis error: drop all snapshot excludes so full tree is visible.
			return nil, nil
		}
		if ca := contract.BuildAnalysis(t, rf); ca != nil {
			analyses = append(analyses, ca)
		}
		for _, a := range analyses {
			if a == nil || allOverlapped() {
				continue
			}
			for _, ed := range a.Edges {
				if allOverlapped() {
					break
				}
				if ed.Kind == model.EdgePattern {
					markGlob(ed.To)
					continue
				}
				if strings.HasPrefix(ed.To, "<") {
					continue
				}
				markPath(ed.To)
			}
			for _, u := range a.Unresolved {
				if allOverlapped() {
					break
				}
				if u.ScopeTier != model.TierNone {
					if u.ScopeTier == model.TierFull || u.ScopeDir == "" || u.ScopeDir == "." {
						markAll()
						break
					}
					markPrefix(u.ScopeDir)
				}
				for _, tg := range u.TriggerGlobs {
					markGlob(tg)
				}
				if u.Spec != "" {
					spec := strings.ReplaceAll(strings.TrimSpace(u.Spec), "\\", "/")
					if u.File != "" && (strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../")) {
						rel := path.Clean(path.Join(path.Dir(u.File), spec))
						if rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
							markPath(rel)
						}
					}
					if cleaned := cleanSlashPath(spec); cleaned != "" && cleaned != ".." && !strings.HasPrefix(cleaned, "../") {
						markPath(cleaned)
					}
					if !strings.Contains(spec, "/") && strings.Contains(spec, ".") && !strings.HasPrefix(spec, ".") {
						if dotted := cleanSlashPath(strings.ReplaceAll(spec, ".", "/")); dotted != "" {
							markPath(dotted)
						}
					}
				}
				if u.Detail != "" {
					for i, ep := range pats {
						if overlapped[i] || ep == nil {
							continue
						}
						epPrefix := ep.StaticPrefix()
						if epPrefix == "" || strings.Contains(u.Detail, epPrefix+"/") || strings.Contains(u.Detail, epPrefix) {
							overlapped[i] = true
						}
					}
				}
			}
		}
		for _, l := range tree.LinksOf(t) {
			if allOverlapped() {
				break
			}
			if l.Problem != "" {
				markAll()
				break
			}
			markPath(l.Path)
			if l.Real != "" {
				markPath(l.Real)
			}
		}
	}

	var safe []string
	for i, raw := range rawExcludes {
		if !overlapped[i] {
			safe = append(safe, raw)
		}
	}
	return safe, nil
}

func cleanSlashPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return ""
	}
	p = strings.Trim(path.Clean(p), "/")
	if p == "." {
		return ""
	}
	return p
}

func prefixesOverlap(a, b string) bool {
	a = cleanSlashPath(a)
	b = cleanSlashPath(b)
	if a == "" || b == "" {
		return true
	}
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// localRules: f is a bgraph.toml at the repository root that git does not track (untracked, not ignored). It is a local
// configuration of this working tree, not a change of the code: it configures the selection (loadRules) and is not in its
// change set, so it neither widens to full nor blocks Record. A tracked bgraph.toml that changes is a change like any other.
func localRules(f gitx.ChangedFile) bool { return f.Untracked && f.Path == rules.FileName }

func noBase(in selector.Input, detail string) Selection {
	return Selection{Scope: model.TierFull, Base: in.Base, Head: in.Head, Changed: []string{},
		Widening: []model.Widening{{Tier: model.TierFull, Reason: model.ReasonNoBase, Detail: detail}}}
}

// diffTrees compares the entries of two commit trees by blob OID and mode (no git spawn cost). Symbolic links are entries here
// (a changed target text is a changed link), not followed.
func diffTrees(a, b *gitx.CommitTree) []selector.Changed {
	var out []selector.Changed
	for _, p := range b.Entries() {
		if a.Mode(p) == "" {
			out = append(out, selector.Changed{Path: p, Status: 'A', NewMode: b.Mode(p)})
		} else if a.EntryOID(p) != b.EntryOID(p) || a.Mode(p) != b.Mode(p) {
			out = append(out, selector.Changed{Path: p, Status: 'M', OldMode: a.Mode(p), NewMode: b.Mode(p)})
		}
	}
	for _, p := range a.Entries() {
		if b.Mode(p) == "" {
			out = append(out, selector.Changed{Path: p, Status: 'D', OldMode: a.Mode(p)})
		}
	}
	sa, sb := a.Submodules(), b.Submodules()
	for _, p := range sb {
		if !slices.Contains(sa, p) {
			out = append(out, selector.Changed{Path: p, Status: 'A', NewMode: "160000"})
		}
	}
	for _, p := range sa {
		if !slices.Contains(sb, p) {
			out = append(out, selector.Changed{Path: p, Status: 'D', OldMode: "160000"})
		} else if oa, ob := a.SubmoduleOID(p), b.SubmoduleOID(p); oa == "" || oa != ob {
			// The gitlink points elsewhere (or its OID is unknown): changed (widening).
			out = append(out, selector.Changed{Path: p, Status: 'M', OldMode: "160000", NewMode: "160000"})
		}
	}
	return out
}
