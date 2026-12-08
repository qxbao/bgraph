package bgraph

import (
	"context"
	"fmt"
	"path"
	"slices"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/dynamic/elixirdyn"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// elixirExe resolves the Elixir executable: Options.Elixir, then bgraph.toml [dynamic_layer] elixir, then elixir on PATH.
func (ix *Index) elixirExe(rf *rules.File) (string, error) {
	cfg := ""
	if rf != nil {
		cfg = rf.Dynamic.Elixir
	}
	if ix.opt.Elixir != "" {
		cfg = ix.opt.Elixir
	}
	return elixirdyn.ResolveElixir(ix.repo.Root, cfg)
}

// elixirProbe runs (or reuses) the portable probe of the configured Elixir executable.
func (ix *Index) elixirProbe(ctx context.Context, rf *rules.File) (string, elixirdyn.Probe, error) {
	exe, err := ix.elixirExe(rf)
	if err != nil {
		return "", elixirdyn.Probe{}, fmt.Errorf("elixir: %w", err)
	}
	p, err := ix.elixirProbes.Get(ctx, exe)
	if err != nil {
		return "", elixirdyn.Probe{}, fmt.Errorf("elixir: %w", err)
	}
	return exe, p, nil
}

// elixirUnitEnvs returns a cached per-project fingerprint lookup for Elixir units at tree t.
func (ix *Index) elixirUnitEnvs(probe elixirdyn.Probe, t tree.Tree) func(project string) (string, string) {
	type res struct {
		env string
		why string
	}
	seen := map[string]res{}
	return func(project string) (string, string) {
		p := path.Clean(project)
		if p == "" {
			p = "."
		}
		if r, ok := seen[p]; ok {
			return r.env, r.why
		}
		env, err := elixirdyn.Fingerprint(probe, p, t)
		if err != nil {
			r := res{why: err.Error()}
			seen[p] = r
			return "", r.why
		}
		r := res{env: env}
		seen[p] = r
		return env, ""
	}
}

// elixirRecordUnits lists the narrowable Elixir ExUnit test file units of an analysis, along with their static
// repo .ex/.exs closure (so RecordOf keeps any statically imported file omitted by :cover in Deps without LineCov).
func elixirRecordUnits(an *analyzed) ([]elixirdyn.Unit, []string) {
	var units []model.TestUnit
	adj := map[string][]string{}
	for _, a := range an.Analyses {
		for _, u := range a.Tests {
			if u.Eco == elixirdyn.Eco {
				units = append(units, u)
			}
		}
		for _, e := range a.Edges {
			if elixirdyn.PlainEdge(e) {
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
				if elixir.DynamicSource(nxt) && an.Tree.Has(nxt) {
					out = append(out, nxt)
				}
			}
		}
		slices.Sort(out)
		return out
	}

	var out []elixirdyn.Unit
	var skipped []string
	for _, u := range selector.DedupUnits(units) {
		if u.Whole || elixir.IsWholeUnitID(u.ID) {
			skipped = append(skipped, u.ID+": whole-project unit (test files unknown)")
			continue
		}
		out = append(out, elixirdyn.Unit{
			ID:         u.ID,
			Project:    u.Project,
			Runner:     u.Runner,
			Files:      u.Files,
			StaticDeps: closure(u.ID),
		})
	}
	return out, skipped
}

// applyElixirTests runs the Elixir BEAM :cover dynamic layer on a selection: a selected ExUnit test file
// is removed when its complete passing record proves that no changed file affected any of its dependencies
// and no non-plain static edge (resource, template, rule, contract) taints it.
func (ix *Index) applyElixirTests(ctx context.Context, in selector.Input, res selector.Result, sel Selection) Selection {
	if !slices.ContainsFunc(sel.Tests, func(t model.SelectedTest) bool { return elixirdyn.Narrowable(t, res.UnitEco[t.Unit]) }) {
		return sel
	}
	changes := make([]dynamic.Change, 0, len(res.Changes))
	for _, c := range res.Changes {
		roles := c.Roles[elixirdyn.Eco]
		other := false
		for e, r := range c.Roles {
			other = other || e != elixirdyn.Eco && (r[0] != "" || r[1] != "")
		}
		changes = append(changes, dynamic.Change{
			Path: c.Path, Status: c.Status, OldMode: c.OldMode, NewMode: c.NewMode,
			BaseRole: roles[0], HeadRole: roles[1], Global: c.Global, Claimed: len(c.Claimed) > 0,
			Declared: dynamic.Declared(in.Rules, c.Path), Rule: c.Rule, Referenced: c.Dependents,
			OtherRole: other, Linked: c.Linked,
		})
	}
	changed, why := elixirdyn.Guard(sel, changes, in.BaseTree, in.HeadTree)
	if why != "" {
		return elixirSkip(sel, res.UnitEco, why)
	}
	if res.Graph == nil {
		return elixirSkip(sel, res.UnitEco, "no graph")
	}
	if ix.stateDir == "" {
		return elixirSkip(sel, res.UnitEco, "no state directory: no records")
	}
	recs, warns := dynamic.Load(dynamic.StorePath(ix.stateDir, elixirdyn.Eco))
	for _, w := range warns {
		sel.Warnings = append(sel.Warnings, model.Widening{Tier: model.TierNone, Reason: model.ReasonDynamicSkipped, Detail: w})
	}
	if len(recs) == 0 {
		return elixirSkip(sel, res.UnitEco, "no records (run `bgraph record --eco elixir`)")
	}
	elixirPath, probe, err := ix.elixirProbe(ctx, in.Rules)
	if err != nil {
		return elixirSkip(sel, res.UnitEco, err.Error())
	}
	// Compiler-verified AST check via batched Code.string_to_quoted/2: reject unparsable files or AST/span mismatches.
	files, pwhy := elixirdyn.ParseFiles(changed, in.BaseTree, in.HeadTree)
	if pwhy == "" {
		pwhy = elixirdyn.ParseCheck(ctx, elixirPath, files)
	}
	if pwhy != "" {
		return elixirSkip(sel, res.UnitEco, pwhy)
	}

	// Units the static graph reaches from a changed file through a non-plain edge (resource, template, rule, contract)
	// cannot be judged by BEAM :cover and stay kept fail-closed.
	reached := res.Graph.WalkTainted(res.ChangedSeeds, elixirdyn.PlainEdge)
	tainted := map[string]bool{}
	for _, t := range sel.Tests {
		if reached[t.Unit] || slices.ContainsFunc(t.Files, func(f string) bool { return reached[f] }) {
			tainted[t.Unit] = true
		}
	}

	envOf := ix.elixirUnitEnvs(probe, in.BaseTree)
	byUnit := map[string]model.SelectedTest{}
	for _, t := range sel.Tests {
		if elixirdyn.Narrowable(t, res.UnitEco[t.Unit]) {
			byUnit[t.Unit] = t
		}
	}
	recs = rekey(recs, ix.selectedKeys(in.Rules, sel.Tests), func(u string) string {
		t, ok := byUnit[u]
		if !ok {
			return ""
		}
		e, _ := envOf(t.Project)
		return e
	})
	return elixirdyn.Narrow(sel, elixirdyn.Params{
		Env: func(t model.SelectedTest) (string, string) {
			return envOf(t.Project)
		},
		Records: recs,
		Base:    in.BaseTree,
		UnitEco: res.UnitEco,
		Changed: changed,
		Tainted: tainted,
	})
}

// elixirSkip returns sel with a dynamic_skipped warning for the Elixir layer and attaches the reason to narrowable units.
func elixirSkip(sel Selection, unitEco map[string]string, why string) Selection {
	sel = dynamic.Skip(sel, elixirdyn.Eco, why)
	sel.Tests = slices.Clone(sel.Tests)
	for i, t := range sel.Tests {
		if elixirdyn.Narrowable(t, unitEco[t.Unit]) && t.Dynamic == "" {
			sel.Tests[i].Dynamic = "not narrowed by the Elixir dynamic layer: " + why
		}
	}
	return sel
}

// recordElixir records Elixir ExUnit test files, each in its own isolated BEAM process tree with OTP :cover.
func (ix *Index) recordElixir(ctx context.Context, opt RecordOptions, rf *rules.File, an *analyzed, wt tree.Tree, head string,
	now time.Time, keep func(string) bool, sum *RecordSummary) ([]dynamic.Record, []string, error) {
	all, skipped := elixirRecordUnits(an)
	var filtered []elixirdyn.Unit
	for _, u := range all {
		if keep(u.ID) {
			filtered = append(filtered, u)
		}
	}
	if len(filtered) == 0 {
		return nil, skipped, nil
	}
	elixirPath, probe, err := ix.elixirProbe(ctx, rf)
	if err != nil {
		return nil, skipped, fmt.Errorf("%w: %w", errEcoUnavailable, err)
	}
	mixPath := probe.MixExe
	if mixPath == "" {
		mixPath, err = elixirdyn.ResolveMix(elixirPath)
		if err != nil {
			return nil, skipped, fmt.Errorf("elixir: %w: %w", errEcoUnavailable, err)
		}
	}

	envOf := ix.elixirUnitEnvs(probe, wt)
	old := ix.resumeRecords(opt, elixirdyn.Eco)
	currentByEnv := map[string]map[string]dynamic.Record{}
	currentOf := func(env string) map[string]dynamic.Record {
		if !opt.Resume {
			return nil
		}
		if c, ok := currentByEnv[env]; ok {
			return c
		}
		c := resumable(opt, wt, dynamic.Current(old, elixirdyn.Eco, env, elixirdyn.CollectorID, wt))
		currentByEnv[env] = c
		return c
	}

	var todo []elixirdyn.Unit
	envByUnit := map[string]string{}
	for _, u := range filtered {
		env, why := envOf(u.Project)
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
		todo = append(todo, u)
		envByUnit[u.ID] = env
	}
	if len(todo) == 0 {
		return nil, skipped, nil
	}

	jobs := opt.Jobs
	if jobs <= 0 {
		jobs = elixirdyn.DefaultJobs()
	}
	byID := map[string]elixirdyn.Unit{}
	for _, u := range todo {
		byID[u.ID] = u
	}
	ropt := elixirdyn.RunOptions{
		Elixir:  elixirPath,
		Mix:     mixPath,
		Root:    ix.repo.Root,
		TmpDir:  ix.tmpDir(),
		Timeout: opt.Timeout,
		Jobs:    jobs,
		Env:     opt.runEnv(),
		Args:    opt.runnerArgs,
	}
	if opt.Progress != nil {
		ropt.Progress = func(done, total int, o elixirdyn.Outcome) {
			u := byID[o.Unit]
			opt.Progress(done, total, elixirdyn.RecordOf(o, u, wt, ix.repo.Root, envByUnit[o.Unit], head, now), o.Elapsed, o.Tail)
		}
	}
	outs, err := elixirdyn.Collect(ctx, ropt, todo)
	partial := err != nil && ctx.Err() != nil && len(outs) > 0
	if err != nil && !partial {
		return nil, skipped, err
	}
	sum.Units += len(outs)
	recs := make([]dynamic.Record, 0, len(outs))
	for _, o := range outs {
		u := byID[o.Unit]
		recs = append(recs, elixirdyn.RecordOf(o, u, wt, ix.repo.Root, envByUnit[o.Unit], head, now))
	}
	return recs, skipped, err
}

// elixirStatusEnvs builds the unit -> environment lookup for `bgraph dynamic status --eco elixir`.
func (ix *Index) elixirStatusEnvs(ctx context.Context, an *analyzed, ht tree.Tree) (map[string]string, string) {
	units, _ := elixirRecordUnits(an)
	if len(units) == 0 {
		return nil, ""
	}
	_, probe, err := ix.elixirProbe(ctx, an.Rules)
	if err != nil {
		return nil, err.Error()
	}
	envOf := ix.elixirUnitEnvs(probe, ht)
	envs := map[string]string{}
	var envErr string
	for _, u := range units {
		if e, why := envOf(u.Project); e != "" {
			envs[u.ID] = e
		} else if envErr == "" {
			envErr = u.ID + ": " + why
		}
	}
	return envs, envErr
}
