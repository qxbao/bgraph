package bgraph

import (
	"context"
	"fmt"
	"path"
	"slices"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/dynamic/dartdyn"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// dartExe resolves the Dart executable: Options.Dart, then bgraph.toml [dynamic_layer] dart, then dart on PATH.
func (ix *Index) dartExe(rf *rules.File) (string, error) {
	cfg := ""
	if rf != nil {
		cfg = rf.Dynamic.Dart
	}
	if ix.opt.Dart != "" {
		cfg = ix.opt.Dart
	}
	return dartdyn.ResolveDart(ix.repo.Root, cfg)
}

// flutterExe resolves the Flutter executable: Options.Flutter, then bgraph.toml [dynamic_layer] flutter, then flutter on PATH.
func (ix *Index) flutterExe(rf *rules.File) (string, error) {
	cfg := ""
	if rf != nil {
		cfg = rf.Dynamic.Flutter
	}
	if ix.opt.Flutter != "" {
		cfg = ix.opt.Flutter
	}
	return dartdyn.ResolveFlutter(ix.repo.Root, cfg)
}

// dartUnitEnvs returns a cached per-(project, runner) fingerprint lookup for Dart and Flutter units at tree t.
func (ix *Index) dartUnitEnvs(dartProbe dartdyn.Probe, flutterProbe *dartdyn.Probe, flutterErr error, t tree.Tree) func(project, runner string) (string, *dartdyn.PackageConfig, string) {
	type key struct{ project, runner string }
	type res struct {
		env string
		pc  *dartdyn.PackageConfig
		why string
	}
	seen := map[key]res{}
	return func(project, runner string) (string, *dartdyn.PackageConfig, string) {
		k := key{project: path.Clean(project), runner: runner}
		if r, ok := seen[k]; ok {
			return r.env, r.pc, r.why
		}
		var fp *dartdyn.Probe
		if runner == dartdyn.RunnerFlutter {
			if flutterErr != nil {
				r := res{why: "flutter: " + flutterErr.Error()}
				seen[k] = r
				return "", nil, r.why
			}
			fp = flutterProbe
		}
		env, pc, err := dartdyn.Fingerprint(dartProbe, fp, ix.repo.Root, k.project, t)
		if err != nil {
			r := res{why: err.Error()}
			seen[k] = r
			return "", nil, r.why
		}
		r := res{env: env, pc: pc}
		seen[k] = r
		return env, pc, ""
	}
}

// dartRecordUnits lists the narrowable Dart and Flutter test file units of an analysis, along with their static repo .dart
// import closure (so RecordOf keeps any statically imported file omitted by coverage in Deps without LineCov).
func dartRecordUnits(an *analyzed) ([]dartdyn.Unit, []string) {
	var units []model.TestUnit
	adj := map[string][]string{}
	for _, a := range an.Analyses {
		for _, u := range a.Tests {
			if u.Eco == dartdyn.Eco {
				units = append(units, u)
			}
		}
		for _, e := range a.Edges {
			if e.Kind == model.EdgeImport || e.Kind == model.EdgeReExport || e.Kind == model.EdgeInclude || e.Kind == model.EdgeImplicit {
				adj[e.From] = append(adj[e.From], e.To)
			}
		}
	}
	closure := func(start string) []string {
		seen := map[string]bool{start: true}
		q := []string{start}
		var out []string
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			for _, nxt := range adj[cur] {
				if seen[nxt] {
					continue
				}
				seen[nxt] = true
				q = append(q, nxt)
				if dart.DynamicSource(nxt) && an.Tree.Has(nxt) {
					out = append(out, nxt)
				}
			}
		}
		slices.Sort(out)
		return out
	}

	var out []dartdyn.Unit
	var skipped []string
	for _, u := range selector.DedupUnits(units) {
		switch {
		case u.Whole || dart.IsWholeUnitID(u.ID):
			skipped = append(skipped, u.ID+": whole-project unit (test files unknown)")
			continue
		case dartdyn.IsIntegrationTest(model.SelectedTest{Unit: u.ID, Project: u.Project}):
			skipped = append(skipped, u.ID+": Flutter integration test (requires a device or emulator)")
			continue
		}
		out = append(out, dartdyn.Unit{
			ID:         u.ID,
			Project:    u.Project,
			Runner:     u.Runner,
			Files:      u.Files,
			StaticDeps: closure(u.ID),
		})
	}
	return out, skipped
}

// applyDartTests runs the Dart/Flutter dynamic layer (docs/dynamic-layer.md §14) on a selection: a selected Dart/Flutter
// test file is removed when its complete passing record proves that no changed file affected any of its dependencies.
// Anything uncertain leaves the selection unchanged with a dynamic_skipped warning.
func (ix *Index) applyDartTests(ctx context.Context, in selector.Input, res selector.Result, sel Selection) Selection {
	needFlutter := false
	candidate := false
	for _, t := range sel.Tests {
		if dartdyn.Narrowable(t, res.UnitEco[t.Unit]) {
			candidate = true
			if t.Runner == dartdyn.RunnerFlutter {
				needFlutter = true
			}
		}
	}
	if !candidate {
		return sel
	}
	changes := make([]dynamic.Change, 0, len(res.Changes))
	for _, c := range res.Changes {
		roles := c.Roles[dartdyn.Eco]
		other := false
		for e, r := range c.Roles {
			other = other || e != dartdyn.Eco && (r[0] != "" || r[1] != "")
		}
		changes = append(changes, dynamic.Change{
			Path: c.Path, Status: c.Status, OldMode: c.OldMode, NewMode: c.NewMode,
			BaseRole: roles[0], HeadRole: roles[1], Global: c.Global, Claimed: len(c.Claimed) > 0,
			Declared: dynamic.Declared(in.Rules, c.Path), Rule: c.Rule, Referenced: c.Dependents,
			OtherRole: other, Linked: c.Linked,
		})
	}
	changed, why := dartdyn.Guard(sel, changes, in.BaseTree, in.HeadTree)
	if why != "" {
		return dartSkip(sel, res.UnitEco, why)
	}
	if res.Graph == nil {
		return dartSkip(sel, res.UnitEco, "no graph")
	}
	if ix.stateDir == "" {
		return dartSkip(sel, res.UnitEco, "no state directory: no records")
	}
	recs, warns := dynamic.Load(dynamic.StorePath(ix.stateDir, dartdyn.Eco))
	for _, w := range warns {
		sel.Warnings = append(sel.Warnings, model.Widening{Tier: model.TierNone, Reason: model.ReasonDynamicSkipped, Detail: w})
	}
	if len(recs) == 0 {
		return dartSkip(sel, res.UnitEco, "no records (run `bgraph record --eco dart`)")
	}
	dartPath, err := ix.dartExe(in.Rules)
	if err != nil {
		return dartSkip(sel, res.UnitEco, "dart: "+err.Error())
	}
	dartProbe, err := ix.dartProbes.GetDart(ctx, dartPath)
	if err != nil {
		return dartSkip(sel, res.UnitEco, "dart: "+err.Error())
	}
	var flutterProbe *dartdyn.Probe
	var flutterErr error
	if needFlutter {
		if fp, ferr := ix.flutterExe(in.Rules); ferr != nil {
			flutterErr = ferr
		} else if pr, perr := ix.dartProbes.GetFlutter(ctx, fp); perr != nil {
			flutterErr = perr
		} else {
			flutterProbe = &pr
		}
	}
	// Real compiler check: any body-only changed Dart file that does not compile at head breaks every importing test at load time.
	flutterForCheck := func() (string, error) { return ix.flutterExe(in.Rules) }
	if cwhy := dartdyn.CompileCheck(ctx, dartPath, flutterForCheck, ix.repo.Root, in.HeadTree, changed); cwhy != "" {
		return dartSkip(sel, res.UnitEco, cwhy)
	}

	// Units the static graph reaches from a changed file through an edge the records cannot judge
	// (fixture_data, pattern/glob, Flutter assets/host inputs, hooks...) stay kept.
	reached := res.Graph.WalkTainted(res.ChangedSeeds, dartdyn.PlainEdge)
	tainted := map[string]bool{}
	for _, t := range sel.Tests {
		files := t.Files
		if len(files) == 0 {
			files = []string{t.Unit}
		}
		if slices.ContainsFunc(files, func(f string) bool { return reached[f] }) {
			tainted[t.Unit] = true
		}
	}

	envOf := ix.dartUnitEnvs(dartProbe, flutterProbe, flutterErr, in.BaseTree)
	byUnit := map[string]model.SelectedTest{}
	for _, t := range sel.Tests {
		if dartdyn.Narrowable(t, res.UnitEco[t.Unit]) {
			byUnit[t.Unit] = t
		}
	}
	recs = rekey(recs, ix.selectedKeys(in.Rules, sel.Tests), func(u string) string {
		t, ok := byUnit[u]
		if !ok {
			return ""
		}
		e, _, _ := envOf(t.Project, t.Runner)
		return e
	})
	return dartdyn.Narrow(sel, dartdyn.Params{
		Env: func(t model.SelectedTest) (string, string) {
			e, _, w := envOf(t.Project, t.Runner)
			return e, w
		},
		Records: recs,
		Base:    in.BaseTree,
		UnitEco: res.UnitEco,
		Changed: changed,
		Tainted: tainted,
	})
}

// dartSkip returns sel with a dynamic_skipped warning for the Dart layer and attaches the reason to narrowable Dart units.
func dartSkip(sel Selection, unitEco map[string]string, why string) Selection {
	sel = dynamic.Skip(sel, dartdyn.Eco, why)
	sel.Tests = slices.Clone(sel.Tests)
	for i, t := range sel.Tests {
		if dartdyn.Narrowable(t, unitEco[t.Unit]) && t.Dynamic == "" {
			sel.Tests[i].Dynamic = "not narrowed by the Dart dynamic layer: " + why
		}
	}
	return sel
}

// recordDart records the Dart and Flutter test files (docs/dynamic-layer.md §14.4): each in its own isolated process tree
// with coverage enabled (`dart test --coverage` / `flutter test --coverage`).
func (ix *Index) recordDart(ctx context.Context, opt RecordOptions, rf *rules.File, an *analyzed, wt tree.Tree, head string,
	now time.Time, keep func(string) bool, sum *RecordSummary) ([]dynamic.Record, []string, error) {
	all, skipped := dartRecordUnits(an)
	var filtered []dartdyn.Unit
	needFlutter := false
	for _, u := range all {
		if !keep(u.ID) {
			continue
		}
		filtered = append(filtered, u)
		if u.Runner == dartdyn.RunnerFlutter {
			needFlutter = true
		}
	}
	if len(filtered) == 0 {
		return nil, skipped, nil
	}
	dartPath, err := ix.dartExe(rf)
	if err != nil {
		return nil, skipped, fmt.Errorf("dart: %w: %w", errEcoUnavailable, err)
	}
	dartProbe, err := ix.dartProbes.GetDart(ctx, dartPath)
	if err != nil {
		return nil, skipped, fmt.Errorf("dart: %w: %w", errEcoUnavailable, err)
	}
	var flutterPath string
	var flutterProbe *dartdyn.Probe
	var flutterErr error
	if needFlutter {
		if fp, ferr := ix.flutterExe(rf); ferr != nil {
			flutterErr = ferr
		} else if pr, perr := ix.dartProbes.GetFlutter(ctx, fp); perr != nil {
			flutterErr = perr
		} else {
			flutterPath = fp
			flutterProbe = &pr
		}
	}

	envOf := ix.dartUnitEnvs(dartProbe, flutterProbe, flutterErr, wt)
	old := ix.resumeRecords(opt, dartdyn.Eco)
	currentByEnv := map[string]map[string]dynamic.Record{}
	currentOf := func(env string) map[string]dynamic.Record {
		if !opt.Resume {
			return nil
		}
		if c, ok := currentByEnv[env]; ok {
			return c
		}
		// Same rules as Python, Node, Ruby and PHP: dependencies unchanged, same caller Env, same tree paths (resumable).
		c := resumable(opt, wt, dynamic.Current(old, dartdyn.Eco, env, dartdyn.CollectorID, wt))
		currentByEnv[env] = c
		return c
	}

	var todo []dartdyn.Unit
	envByUnit := map[string]string{}
	for _, u := range filtered {
		env, pc, why := envOf(u.Project, u.Runner)
		if env == "" {
			skipped = append(skipped, u.ID+": no environment fingerprint: "+why)
			continue
		}
		env = mixEnv(env, opt.runnerKey)
		sum.Env = env
		if opt.Resume {
			if _, ok := currentOf(env)[u.ID]; ok {
				sum.Reused++
				continue
			}
		}
		u.PkgConfig = pc
		todo = append(todo, u)
		envByUnit[u.ID] = env
	}
	if len(todo) == 0 {
		return nil, skipped, nil
	}

	jobs := opt.Jobs
	if jobs <= 0 {
		jobs = dartdyn.DefaultJobs()
	}
	byID := map[string]dartdyn.Unit{}
	for _, u := range todo {
		byID[u.ID] = u
	}
	ropt := dartdyn.RunOptions{
		Dart:    dartPath,
		Flutter: flutterPath,
		Root:    ix.repo.Root,
		TmpDir:  ix.tmpDir(),
		Timeout: opt.Timeout,
		Jobs:    jobs,
		Env:     opt.runEnv(),
		Args:    opt.runnerArgs,
	}
	if opt.Progress != nil {
		ropt.Progress = func(done, total int, o dartdyn.Outcome) {
			u := byID[o.Unit]
			opt.Progress(done, total, dartdyn.RecordOf(o, u, wt, ix.repo.Root, envByUnit[o.Unit], head, now), o.Elapsed, o.Tail)
		}
	}
	outs, err := dartdyn.Collect(ctx, ropt, todo)
	partial := err != nil && ctx.Err() != nil && len(outs) > 0
	if err != nil && !partial {
		return nil, skipped, err
	}
	sum.Units += len(outs)
	recs := make([]dynamic.Record, 0, len(outs))
	for _, o := range outs {
		u := byID[o.Unit]
		recs = append(recs, dartdyn.RecordOf(o, u, wt, ix.repo.Root, envByUnit[o.Unit], head, now))
	}
	return recs, skipped, err
}

// dartStatusEnvs builds the unit -> environment lookup for `bgraph dynamic status --eco dart`.
func (ix *Index) dartStatusEnvs(ctx context.Context, an *analyzed, ht tree.Tree) (map[string]string, string) {
	units, _ := dartRecordUnits(an)
	if len(units) == 0 {
		return nil, ""
	}
	dartPath, err := ix.dartExe(an.Rules)
	if err != nil {
		return nil, "dart: " + err.Error()
	}
	dartProbe, err := ix.dartProbes.GetDart(ctx, dartPath)
	if err != nil {
		return nil, "dart: " + err.Error()
	}
	needFlutter := slices.ContainsFunc(units, func(u dartdyn.Unit) bool { return u.Runner == dartdyn.RunnerFlutter })
	var flutterProbe *dartdyn.Probe
	var flutterErr error
	if needFlutter {
		if fp, ferr := ix.flutterExe(an.Rules); ferr != nil {
			flutterErr = ferr
		} else if pr, perr := ix.dartProbes.GetFlutter(ctx, fp); perr != nil {
			flutterErr = perr
		} else {
			flutterProbe = &pr
		}
	}
	envOf := ix.dartUnitEnvs(dartProbe, flutterProbe, flutterErr, ht)
	envs := map[string]string{}
	var envErr string
	for _, u := range units {
		if e, _, why := envOf(u.Project, u.Runner); e != "" {
			envs[u.ID] = e
		} else if envErr == "" {
			envErr = u.ID + ": " + why
		}
	}
	return envs, envErr
}
