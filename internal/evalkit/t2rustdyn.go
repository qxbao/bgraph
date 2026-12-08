package evalkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/dynamic/rustdyn"
	"github.com/qxbao/bgraph/internal/eco/rust"
	"github.com/qxbao/bgraph/internal/model"
)

// Hybrid T2 of the Rust layer (see dyneval.go). The static oracle says which Cargo targets a mutant turns red; the layer
// filters test functions inside a target, so the per-function verdict comes from rerunning each red lib/bin/integration-test
// target alone (`cargo test -p <pkg> --lib|--bin|--test ... --no-fail-fast`) on the mutated working tree, minus the functions
// that already fail when the same target runs at R. Both reruns are cached under the work directory.

// RustDynNarrowable reports whether the Rust layer handles selected unit t.
func RustDynNarrowable(t model.SelectedTest) bool {
	return t.Runner == rust.Runner && rustdyn.Narrowable(t, rustdyn.Eco)
}

// rustDynRemoved reports whether a Narrowed entry is a Rust test function ("<target>#<function>").
func rustDynRemoved(u string) bool {
	unit, _, ok := strings.Cut(u, "#")
	if !ok {
		return false
	}
	_, _, _, ok = rust.ParseUnitID(unit)
	return ok
}

// rustUnitRun is the outcome of one target rerun alone.
type rustUnitRun struct {
	Status string   `json:"status"` // passed | failed | compile_error | timeout | absent
	Failed []string `json:"failed,omitempty"`
}

// RustFnVerdict is the per-function oracle of one killed mutant.
type RustFnVerdict struct {
	Units map[string]rustUnitRun `json:"units"`
	Ms    int64                  `json:"ms"`
	Error string                 `json:"error,omitempty"`
}

type rustFnCache struct {
	AtR     map[string]rustUnitRun   `json:"at_r"`    // target -> its run alone at R
	Mutants map[string]RustFnVerdict `json:"mutants"` // mutant ID -> verdict
}

func (c DynEvalConfig) rustFnCachePath() string {
	return filepath.Join(c.Work, "fnoracle-rust-"+c.Repo.Dir+".json")
}

// rustRunUnit runs one target alone in the clone's working tree; with fns, only those test functions (--exact).
func (c DynEvalConfig) rustRunUnit(ctx context.Context, rm *rustMap, unit string, fns ...string) (rustUnitRun, error) {
	sel, ok := rm.rustSelector(unit)
	if !ok {
		return rustUnitRun{}, fmt.Errorf("no cargo selector for %s", unit)
	}
	if len(fns) > 0 {
		sel = append(append(slices.Clone(sel), "--", "--exact"), fns...)
	}
	run, _, to, err := c.Repo.rustSuite(ctx, &T2Config{Dir: c.Work}, rm, 20*time.Minute, sel)
	switch {
	case err != nil:
		return rustUnitRun{}, err
	case to:
		return rustUnitRun{Status: "timeout"}, nil
	case run.CompileErr:
		return rustUnitRun{Status: "compile_error"}, nil
	}
	st := run.Units[unit]
	if st == "" {
		st = "absent"
	}
	return rustUnitRun{Status: st, Failed: run.Names[unit]}, nil
}

// RunRustDynT2 runs the hybrid pass of the Rust layer on one repo against the cached static oracle.
func RunRustDynT2(ctx context.Context, cfg DynEvalConfig, only map[string]bool) DynT2Result {
	r := cfg.Repo
	res := DynT2Result{Eco: rustdyn.Eco, Repo: r.Name, R: r.R}
	if cfg.Shards > 1 {
		res.Shard = fmt.Sprintf("%d/%d", cfg.Shard, cfg.Shards)
	}
	killed, err := cfg.killedMutants(only)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if err := cfg.DynClone(ctx, r.R); err != nil {
		res.Error = err.Error()
		return res
	}
	rm, err := loadRustMap(ctx, cfg.clone())
	if err != nil {
		res.Error = err.Error()
		return res
	}
	cache := rustFnCache{AtR: map[string]rustUnitRun{}, Mutants: map[string]RustFnVerdict{}}
	if b, err := os.ReadFile(cfg.rustFnCachePath()); err == nil {
		json.Unmarshal(b, &cache)
	}
	save := func() error {
		b, _ := json.MarshalIndent(cache, "", " ")
		return os.WriteFile(cfg.rustFnCachePath(), b, 0o644)
	}
	idx := filepath.Join(cfg.Work, "idx")
	narrowableUnit := func(u string) bool {
		_, kind, _, ok := rust.ParseUnitID(u)
		return ok && (kind == rust.KindLib || kind == rust.KindBin || kind == rust.KindTest)
	}
	// Per-function verdicts: the narrowable red targets alone at R (once each), then on every mutated tree.
	for _, o := range killed {
		for _, u := range o.Red {
			if _, ok := cache.AtR[u]; ok || !narrowableUnit(u) {
				continue
			}
			if ctx.Err() != nil {
				res.Error = ctx.Err().Error()
				return res
			}
			run, err := cfg.rustRunUnit(ctx, rm, u)
			if err != nil {
				res.Error = "at R: " + err.Error()
				return res
			}
			cache.AtR[u] = run
			if err := save(); err != nil {
				res.Error = err.Error()
				return res
			}
		}
		if v, ok := cache.Mutants[o.Mutant.ID]; ok && v.Error == "" {
			continue
		}
		v := cfg.rustFnVerdict(ctx, rm, idx, o, narrowableUnit)
		cache.Mutants[o.Mutant.ID] = v
		cfg.logf("%s: per-function oracle %s", o.Mutant.ID, map[bool]string{true: "error " + v.Error, false: "ok"}[v.Error != ""])
		if err := save(); err != nil {
			res.Error = err.Error()
			return res
		}
		if ctx.Err() != nil {
			res.Error = ctx.Err().Error()
			return res
		}
	}
	if err := cfg.DynClone(ctx, r.R); err != nil {
		res.Error = err.Error()
		return res
	}
	opts := cfg.Opts
	opts.StateDir = filepath.Join(cfg.Work, "state", r.Dir)
	ix, err := bgraph.Open(ctx, cfg.clone(), opts)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer ix.Close()
	res.Record = cfg.record(ctx, ix, rustdyn.Eco)
	if res.Record.Error != "" {
		res.Error = "record: " + res.Record.Error
		return res
	}
	res.Status, _ = ix.DynamicStatusOf(ctx, rustdyn.Eco)
	for _, o := range killed {
		if ctx.Err() != nil {
			res.Error = ctx.Err().Error()
			return res
		}
		m := DynMutant{ID: o.Mutant.ID, File: o.Mutant.File, Line: o.Mutant.Line, Op: o.Mutant.Op, Red: o.Red}
		v := cache.Mutants[o.Mutant.ID]
		if v.Error != "" {
			m.Error = "per-function oracle: " + v.Error
			res.Mutants = append(res.Mutants, m)
			continue
		}
		m.RedFns, m.NotReproduced = rustRedFns(o.Red, v, cache.AtR, narrowableUnit)
		commit, _, err := r.MutantCommit(ctx, cfg.clone(), idx, o.Mutant)
		var st, hy model.Selection
		if err == nil {
			st, err = ix.Select(ctx, bgraph.Change{Base: r.R, Head: commit, Dynamic: bgraph.DynamicOff})
		}
		if err == nil {
			hy, err = ix.Select(ctx, bgraph.Change{Base: r.R, Head: commit, Dynamic: bgraph.DynamicOn})
		}
		if err != nil {
			m.Error = err.Error()
		} else {
			m.Static = dynSummarize(st, rustdyn.Eco, RustDynNarrowable, rustDynRemoved, o.Red, m.RedFns)
			m.Hybrid = dynSummarize(hy, rustdyn.Eco, RustDynNarrowable, rustDynRemoved, o.Red, m.RedFns)
			m.Violations = dynIntroduced(m.Static, m.Hybrid)
			m.Unattributed = rustUnattributed(o.Red, m.RedFns, m.NotReproduced, m.Hybrid)
			if len(m.Unattributed) > 0 {
				err = cfg.rustCheckFiltered(ctx, rm, idx, o.Mutant, &m)
				if err != nil {
					m.Error = "filtered rerun: " + err.Error()
				}
			}
		}
		cfg.logf("%s %s:%d %s: red %v fns %v; static %d targets, hybrid %d filtered (%d compile-only), %d functions removed%s%s",
			m.ID, m.File, m.Line, m.Op, m.Red, m.RedFns, m.Static.Units, len(m.Hybrid.Filtered), m.Hybrid.CompileOnly, len(m.Hybrid.Removed),
			map[bool]string{true: " VIOLATION " + strings.Join(m.Violations, ","), false: ""}[len(m.Violations) > 0],
			map[bool]string{true: "; skipped: " + m.Hybrid.Skip, false: ""}[m.Hybrid.Skip != ""]+m.Error)
		res.Mutants = append(res.Mutants, m)
	}
	return res
}

// rustRedFns returns, per red narrowable target, the functions that fail on the mutated tree and not at R, and the red
// targets whose rerun passed (not reproduced).
func rustRedFns(red []string, v RustFnVerdict, atR map[string]rustUnitRun, narrowableUnit func(string) bool) (map[string][]string, []string) {
	var fns map[string][]string
	var notRepro []string
	for _, u := range red {
		if !narrowableUnit(u) {
			continue
		}
		run, ok := v.Units[u]
		if !ok || run.Status == "passed" || run.Status == "absent" {
			notRepro = append(notRepro, u)
			continue
		}
		var f []string
		for _, n := range run.Failed {
			if !slices.Contains(atR[u].Failed, n) {
				f = append(f, n)
			}
		}
		if len(f) > 0 {
			if fns == nil {
				fns = map[string][]string{}
			}
			fns[u] = f
		}
	}
	return fns, notRepro
}

// rustUnattributed lists the red targets the hybrid selection filtered without a failing function to check them against.
func rustUnattributed(red []string, fns map[string][]string, notRepro []string, hy LayerSel) []string {
	var out []string
	for _, u := range red {
		if _, filtered := hy.Filtered[u]; filtered && len(fns[u]) == 0 && !slices.Contains(notRepro, u) {
			out = append(out, u)
		}
	}
	return out
}

// rustCheckFiltered settles the unattributed targets of m (red without a failing function libtest named: a crashed test
// binary) by running what the hybrid selection runs: each target with its filter, on the mutated working tree. A run that is
// still red caught the mutant (FilteredRed); one that passes, or a target the selection only compiles, is a violation.
func (c DynEvalConfig) rustCheckFiltered(ctx context.Context, rm *rustMap, idx string, mu T2Mutant, m *DynMutant) error {
	restore, err := c.applyMutant(ctx, idx, mu)
	if err != nil {
		return err
	}
	// On an error the unsettled targets stay in Unattributed (and the mutant counts as an error).
	for len(m.Unattributed) > 0 {
		u := m.Unattributed[0]
		fns := m.Hybrid.Filtered[u]
		st := "compile only"
		if len(fns) > 0 {
			run, err := c.rustRunUnit(ctx, rm, u, fns...)
			if err != nil {
				if why := restore(); why != "" {
					return fmt.Errorf("%w; %s", err, why)
				}
				return err
			}
			st = run.Status
		}
		switch st {
		case "failed", "timeout":
			m.FilteredRed = append(m.FilteredRed, u)
		default:
			m.Violations = append(m.Violations, fmt.Sprintf("%s (the filtered run: %s)", u, st))
		}
		m.Unattributed = m.Unattributed[1:]
	}
	m.Unattributed = nil
	if why := restore(); why != "" {
		return errors.New(why)
	}
	return nil
}

// rustFnVerdict applies the mutant to the clone's working tree (at R), reruns each narrowable red target alone and restores
// the tree.
func (c DynEvalConfig) rustFnVerdict(ctx context.Context, rm *rustMap, idx string, o T2Record, narrowableUnit func(string) bool) (v RustFnVerdict) {
	t0 := time.Now()
	defer func() { v.Ms = time.Since(t0).Milliseconds() }()
	restore, err := c.applyMutant(ctx, idx, o.Mutant)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	defer func() {
		if e := restore(); e != "" && v.Error == "" {
			v.Error = e
		}
	}()
	v.Units = map[string]rustUnitRun{}
	for _, u := range o.Red {
		if !narrowableUnit(u) {
			continue
		}
		run, err := c.rustRunUnit(ctx, rm, u)
		if err != nil {
			v.Error = err.Error()
			return v
		}
		v.Units[u] = run
	}
	return v
}

// applyMutant writes the mutated file into the clone's working tree; restore puts the tree back to R and reports a tree that
// stays dirty.
func (c DynEvalConfig) applyMutant(ctx context.Context, idx string, m T2Mutant) (restore func() string, err error) {
	_, mutated, err := c.Repo.MutantCommit(ctx, c.clone(), idx, m)
	if err != nil {
		return nil, err
	}
	wt := filepath.Join(c.clone(), filepath.FromSlash(m.File))
	orig, err := os.ReadFile(wt)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(wt, mutated, 0o644); err != nil {
		return nil, err
	}
	return func() string {
		os.WriteFile(wt, orig, 0o644)
		git(context.Background(), c.clone(), "checkout", "-q", "-f", "--", ".")
		if st, err := git(context.Background(), c.clone(), "status", "--porcelain", "--untracked-files=no"); err != nil || strings.TrimSpace(st) != "" {
			return fmt.Sprintf("working tree not clean after the rerun: %v %.200s", err, st)
		}
		return ""
	}, nil
}
