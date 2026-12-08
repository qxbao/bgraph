package bgraph

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/dynamic/rustdyn"
	"github.com/qxbao/bgraph/internal/eco/rust"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// cargoExe resolves the cargo command of the dynamic layer: Options.Cargo, then bgraph.toml [dynamic_layer] cargo, then cargo on PATH.
func (ix *Index) cargoExe(rf *rules.File) (string, error) {
	cfg := ""
	if rf != nil {
		cfg = rf.Dynamic.Cargo
	}
	if ix.opt.Cargo != "" {
		cfg = ix.opt.Cargo
	}
	return rustdyn.ResolveCargo(ix.repo.Root, cfg)
}

// rustProbe runs (or reuses) the probe of the configured cargo/rustc toolchain, from the repository root, with the extra
// environment of a recording (nil at selection time).
func (ix *Index) rustProbe(ctx context.Context, rf *rules.File, extra []string) (string, rustdyn.Probe, error) {
	exe, err := ix.cargoExe(rf)
	if err != nil {
		return "", rustdyn.Probe{}, fmt.Errorf("cargo: %w", err)
	}
	p, err := ix.rustProbes.Get(ctx, exe, ix.repo.Root, extra)
	if err != nil {
		return "", rustdyn.Probe{}, fmt.Errorf("cargo: %w", err)
	}
	return exe, p, nil
}

// rustFingerprint is the Rust environment fingerprint at selection time for tree t (no extra build arguments: runner_args are
// mixed in by rekey).
func (ix *Index) rustFingerprint(ctx context.Context, rf *rules.File, t tree.Tree) (string, error) {
	_, p, err := ix.rustProbe(ctx, rf, nil)
	if err != nil {
		return "", err
	}
	locks, err := rustdyn.LockFiles(ix.repo.Root, t)
	if err != nil {
		return "", err
	}
	return rustdyn.Fingerprint(p, nil, nil, locks), nil
}

// applyRustTests runs the Rust dynamic layer on a selection: a selected narrowable Cargo target (lib, bin, integration test)
// runs only the test functions whose records executed a changed concrete function (or cannot be judged), and still compiles
// (`cargo test --no-run`) when none is kept. Anything that prevents narrowing leaves the selection unchanged with a
// dynamic_skipped warning.
func (ix *Index) applyRustTests(ctx context.Context, in selector.Input, res selector.Result, sel Selection) Selection {
	if !slices.ContainsFunc(sel.Tests, func(t model.SelectedTest) bool { return rustdyn.Narrowable(t, res.UnitEco[t.Unit]) }) {
		return sel
	}
	changes := make([]dynamic.Change, 0, len(res.Changes))
	for _, c := range res.Changes {
		roles := c.Roles[rustdyn.Eco]
		other := false
		for e, r := range c.Roles {
			other = other || e != rustdyn.Eco && (r[0] != "" || r[1] != "")
		}
		changes = append(changes, dynamic.Change{Path: c.Path, Status: c.Status, OldMode: c.OldMode, NewMode: c.NewMode,
			BaseRole: roles[0], HeadRole: roles[1], Global: c.Global, Claimed: len(c.Claimed) > 0,
			Declared: dynamic.Declared(in.Rules, c.Path), Rule: c.Rule, Referenced: c.Dependents, OtherRole: other, Linked: c.Linked})
	}
	changed, why := rustdyn.Guard(sel, changes)
	if why != "" {
		return rustSkip(sel, res.UnitEco, why)
	}
	if in.BaseTree == nil || in.HeadTree == nil {
		return rustSkip(sel, res.UnitEco, "no base or head tree")
	}
	if res.Graph == nil {
		return rustSkip(sel, res.UnitEco, "no graph")
	}
	if changed, why = rustdyn.Refine(changed, in.BaseTree, in.HeadTree); why != "" {
		return rustSkip(sel, res.UnitEco, why)
	}
	if ix.stateDir == "" {
		return rustSkip(sel, res.UnitEco, "no state directory: no records")
	}
	recs, warns := dynamic.Load(dynamic.StorePath(ix.stateDir, rustdyn.Eco))
	for _, w := range warns {
		sel.Warnings = append(sel.Warnings, model.Widening{Tier: model.TierNone, Reason: model.ReasonDynamicSkipped, Detail: w})
	}
	if len(recs) == 0 {
		return rustSkip(sel, res.UnitEco, "no records (run `bgraph record --eco rust`)")
	}
	env, err := ix.rustFingerprint(ctx, in.Rules, in.BaseTree)
	if err != nil {
		return rustSkip(sel, res.UnitEco, "environment fingerprint: "+err.Error())
	}
	// Targets reached from a changed file through an edge the records cannot judge (include!, build script, binary dep...) stay whole.
	reached := res.Graph.WalkTainted(res.ChangedSeeds, rustdyn.PlainEdge)
	tainted := map[string]bool{}
	for _, t := range sel.Tests {
		if slices.ContainsFunc(t.Files, func(f string) bool { return reached[f] }) {
			tainted[t.Unit] = true
		}
	}
	recs = rekey(recs, ix.selectedKeys(in.Rules, sel.Tests), func(string) string { return env })
	return rustdyn.Narrow(sel, rustdyn.Params{Env: env, Records: recs, Base: in.BaseTree, Head: in.HeadTree, UnitEco: res.UnitEco,
		Changed: changed, Tainted: tainted})
}

// rustSkip returns sel with a dynamic_skipped warning for the Rust layer, and the reason on every narrowable Rust unit.
func rustSkip(sel Selection, unitEco map[string]string, why string) Selection {
	sel = dynamic.Skip(sel, rustdyn.Eco, why)
	sel.Tests = slices.Clone(sel.Tests)
	for i, t := range sel.Tests {
		if rustdyn.Narrowable(t, unitEco[t.Unit]) && t.Dynamic == "" {
			sel.Tests[i].Dynamic = "not narrowed by the Rust layer: " + why
		}
	}
	return sel
}

// rustRecordUnits lists the narrowable Cargo target units (lib, bin, integration test) of the working tree.
func rustRecordUnits(an *analyzed) []rustdyn.Unit {
	var units []model.TestUnit
	for _, a := range an.Analyses {
		for _, u := range a.Tests {
			if u.Eco == rust.Name && !u.Whole {
				units = append(units, u)
			}
		}
	}
	var out []rustdyn.Unit
	for _, u := range selector.DedupUnits(units) {
		dir, kind, name, ok := rust.ParseUnitID(u.ID)
		if !ok {
			continue
		}
		switch kind {
		case rust.KindLib, rust.KindBin, rust.KindTest:
			out = append(out, rustdyn.Unit{ID: u.ID, Dir: dir, Package: u.Package, Kind: kind, Name: name})
		}
	}
	return out
}

// recordRust records narrowable Rust Cargo targets: one instrumented test binary per target (`-C instrument-coverage`), then
// every listed test function alone in its own process tree with LLVM source-based coverage.
func (ix *Index) recordRust(ctx context.Context, opt RecordOptions, rf *rules.File, an *analyzed, wt tree.Tree, head string,
	now time.Time, keep func(string) bool, sum *RecordSummary) ([]dynamic.Record, []string, error) {
	all := rustRecordUnits(an)
	// --units matches target unit IDs or test-function sub-unit IDs (<unit>#<name>); a pattern with '#' needs every target listed first.
	var units []rustdyn.Unit
	for _, u := range all {
		if keep(u.ID) || strings.Contains(opt.Units, "#") {
			units = append(units, u)
		}
	}
	if len(units) == 0 {
		return nil, nil, nil
	}
	if why := rustdyn.CheckFlags(opt.buildArgs(), opt.runEnv()); why != "" {
		return nil, nil, fmt.Errorf("rust: %s", why)
	}
	// The base probe (the caller's environment) makes the fingerprint, as at selection time, which then mixes in the runner key;
	// the build and the test processes run with the runner environment too, so the toolchain they use (rustc, sysroot,
	// llvm-profdata, llvm-cov) is probed with it: a [runner_env] RUSTUP_TOOLCHAIN or RUSTC picks another toolchain.
	exe, baseProbe, err := ix.rustProbe(ctx, rf, opt.Env)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errEcoUnavailable, err)
	}
	probe := baseProbe
	if len(opt.runnerEnv) > 0 {
		if _, probe, err = ix.rustProbe(ctx, rf, opt.runEnv()); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", errEcoUnavailable, err)
		}
	}
	if why := rustdyn.Check(probe); why != "" {
		return nil, nil, fmt.Errorf("rust: %w: %s", errEcoUnavailable, why)
	}
	if why := rustdyn.CheckRustflags(ix.repo.Root, opt.runEnv(), opt.buildArgs(), probe.Host); why != "" {
		return nil, nil, fmt.Errorf("rust: %w: %s", errEcoUnavailable, why)
	}
	// cargo resolves a missing Cargo.lock on the first build anyway: resolve it before the fingerprint pins its content.
	// One run resolves a whole workspace, so look again after each.
	for tried := map[string]bool{}; ; {
		un := slices.DeleteFunc(rustdyn.Unpinned(ix.repo.Root, wt), func(m string) bool { return tried[m] })
		if len(un) == 0 {
			break
		}
		m := un[0]
		tried[m] = true
		cmd := exec.CommandContext(ctx, exe, "generate-lockfile", "--manifest-path", filepath.Join(ix.repo.Root, filepath.FromSlash(m)))
		cmd.Dir = ix.repo.Root
		cmd.Env = append(os.Environ(), opt.runEnv()...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, nil, fmt.Errorf("rust: %w: %s: cargo generate-lockfile: %v: %s", errEcoUnavailable, m, err, strings.TrimSpace(string(out)))
		}
	}
	locks, err := rustdyn.LockFiles(ix.repo.Root, wt)
	if err != nil {
		return nil, nil, fmt.Errorf("rust: %w: %w", errEcoUnavailable, err)
	}
	env := mixEnv(rustdyn.Fingerprint(baseProbe, opt.BuildArgs, opt.Env, locks), opt.runnerKey)
	var current map[string]bool
	if opt.Resume {
		current = rustdyn.Current(ix.resumeRecords(opt, rustdyn.Eco), env, wt)
	}
	ropt := rustdyn.RunOptions{Cargo: exe, Probe: probe, Root: ix.repo.Root, TmpDir: ix.tmpDir(), Timeout: opt.Timeout, Jobs: opt.Jobs,
		Env: opt.runEnv(), BuildArgs: opt.buildArgs(), TestArgs: opt.runnerTest, Keep: func(unit, sub string) bool {
			if !keep(unit) && !keep(sub) {
				return false
			}
			if current[sub] {
				sum.Reused++
				return false
			}
			return true
		}}
	if ropt.Jobs <= 0 {
		ropt.Jobs = rustdyn.DefaultJobs()
	}
	edges := map[string][]model.Edge{}
	for _, a := range an.Analyses {
		for _, e := range a.Edges {
			edges[e.From] = append(edges[e.From], e)
		}
	}
	var dmu sync.Mutex
	dataOf := map[string][]string{}
	data := func(u rustdyn.Unit) []string {
		dmu.Lock()
		defer dmu.Unlock()
		if d, ok := dataOf[u.ID]; ok {
			return d
		}
		var ue []model.Edge
		ue = append(ue, edges[rust.Node(u.ID)]...)
		pkgN := "<rust:" + u.Dir + "::pkg>"
		for _, e := range edges[pkgN] {
			ue = append(ue, e)
			if e.Spec == "build script" {
				ue = append(ue, edges[e.To]...)
			}
		}
		d := rustdyn.DataFiles(wt, u.Dir, ue)
		dataOf[u.ID] = d
		return d
	}
	if opt.Progress != nil {
		ropt.Progress = func(done, total int, o rustdyn.Outcome) {
			opt.Progress(done, total, rustdyn.RecordOf(o, wt, ix.repo.Root, env, head, now, data(o.Target.Unit)), o.Elapsed, o.Tail)
		}
	}
	targets, outs, err := rustdyn.Collect(ctx, ropt, units)
	partial := err != nil && ctx.Err() != nil && len(outs) > 0
	if err != nil && !partial {
		return nil, nil, err
	}
	var recs []dynamic.Record
	recorded := map[string]bool{}
	for _, o := range outs {
		recs = append(recs, rustdyn.RecordOf(o, wt, ix.repo.Root, env, head, now, data(o.Target.Unit)))
		recorded[o.Target.Unit.ID] = true
	}
	sum.Units += len(outs)
	sum.Env = env
	var skipped []string
	for _, tg := range targets {
		if tg.Err != "" {
			sum.Warnings = append(sum.Warnings, tg.Unit.ID+": "+tg.Err+" (no record: the target will not be narrowed)")
			continue
		}
		if !recorded[tg.Unit.ID] && (partial || !keep(tg.Unit.ID)) {
			continue
		}
		r := rustdyn.ListRecordOf(tg, wt, ix.repo.Root, env, head, now, data(tg.Unit))
		if !r.Complete {
			skipped = append(skipped, tg.Unit.ID+": "+r.Incomplete)
		}
		recs = append(recs, r)
	}
	return recs, skipped, err
}
