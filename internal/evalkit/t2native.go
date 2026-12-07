package evalkit

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// nativeSuite is the per-ecosystem part of a T2 oracle that runs a repository's whole suite with its own toolchain (Elixir, Zig):
// buildOracleNative does the rest (baseline, seeded mutants, sharding, confirmation, the oracle cache).
type nativeSuite interface {
	// prepare fetches dependencies and discovers what the suite consists of; it runs once per oracle build on the clean tree at R.
	prepare(ctx context.Context) error
	// sources lists the mutable source files at R.
	sources(ctx context.Context) ([]RustMutantSource, error)
	// generate picks up to n mutants from the sources.
	generate(src []RustMutantSource, seed, idPrefix string, n int) []T2Mutant
	// compiles reports whether the mutated tree still builds (detail: the compiler's message); ok=true when the ecosystem
	// detects compile errors from the suite run instead.
	compiles(ctx context.Context, timeout time.Duration) (ok bool, detail string, err error)
	// run runs the whole suite: Units maps every unit the oracle knows to passed | failed (Names: failed test names per unit).
	// nocompile=true when the run shows the tree does not compile.
	run(ctx context.Context, timeout time.Duration) (run GoRun, nocompile bool, timedOut bool, err error)
}

func (r T2Repo) nativeBaseline(ctx context.Context, cfg *T2Config, s nativeSuite) (T2Baseline, error) {
	bp := filepath.Join(cfg.Dir, "baseline-"+r.Dir+".json")
	if !cfg.Rebaseline {
		if b, err := os.ReadFile(bp); err == nil {
			var bl T2Baseline
			if json.Unmarshal(b, &bl) == nil && bl.R == r.R {
				return bl, nil
			}
		}
	}
	bl := T2Baseline{Repo: r.Name, R: r.R}
	var runs []map[string]string
	var names []map[string][]string
	for i := 0; i < 2; i++ {
		t0 := time.Now()
		run, nocomp, to, err := s.run(ctx, 45*time.Minute)
		if err != nil {
			return bl, err
		}
		if to || nocomp || len(run.Units) == 0 {
			return bl, fmt.Errorf("%s: baseline run %d failed (timeout=%v, nocompile=%v): %s", r.Name, i+1, to, nocomp, run.Detail)
		}
		d := time.Since(t0)
		cfg.logf("%s: baseline %d/2 %d units, %s", r.Name, i+1, len(run.Units), d.Round(time.Second))
		runs = append(runs, run.Units)
		names = append(names, run.Names)
		bl.RunMs = append(bl.RunMs, d.Milliseconds())
	}
	all := map[string]bool{}
	for _, m := range runs {
		for u := range m {
			all[u] = true
		}
	}
	for u := range all {
		a, b := runs[0][u], runs[1][u]
		switch {
		case a == "failed" && b == "failed":
			bl.Failing = append(bl.Failing, u)
			if both := intersectStr(names[0][u], names[1][u]); len(both) > 0 {
				if bl.FailingTests == nil {
					bl.FailingTests = map[string][]string{}
				}
				bl.FailingTests[u] = both
			}
		case a != b:
			bl.Flaky = append(bl.Flaky, u)
		}
	}
	sort.Strings(bl.Failing)
	sort.Strings(bl.Flaky)
	bl.Files = len(all)
	for u := range all {
		bl.Known = append(bl.Known, u)
	}
	sort.Strings(bl.Known)
	b, _ := json.MarshalIndent(bl, "", " ")
	os.WriteFile(bp, b, 0o644)
	return bl, nil
}

// buildOracleNative runs this shard's mutants (sequentially: the working tree holds one mutation at a time) until its share of the
// killed-mutant target is in the oracle, its mutants run out or the budget deadline passes.
func (r T2Repo) buildOracleNative(ctx context.Context, cfg *T2Config, store *OracleStore, have map[string]T2Record, s nativeSuite) error {
	root := filepath.Join(cfg.Dir, r.Dir)
	if err := r.ensureClean(ctx, root); err != nil {
		return err
	}
	if err := s.prepare(ctx); err != nil {
		return fmt.Errorf("%s: prepare: %w", r.Name, err)
	}
	if err := r.ensureClean(ctx, root); err != nil {
		return fmt.Errorf("after preparing: %w", err)
	}
	bl, err := r.nativeBaseline(ctx, cfg, s)
	if err != nil {
		return err
	}
	if err := r.ensureClean(ctx, root); err != nil {
		return fmt.Errorf("after the baseline: %w", err)
	}
	cfg.logf("%s: baseline %d units, %d pre-broken, %d flaky", r.Name, bl.Files, len(bl.Failing), len(bl.Flaky))
	excl := bl.excluded()
	mp := filepath.Join(cfg.Dir, "mutants-"+r.Dir+".json")
	var muts []T2Mutant
	if b, err := os.ReadFile(mp); err == nil {
		var c struct {
			R       string     `json:"r"`
			Seed    string     `json:"seed"`
			Count   int        `json:"count"`
			Mutants []T2Mutant `json:"mutants"`
		}
		if json.Unmarshal(b, &c) == nil && c.R == r.R && c.Seed == r.Seed && c.Count == r.rustTries() {
			muts = c.Mutants
		}
	}
	if muts == nil {
		srcs, err := s.sources(ctx)
		if err != nil {
			return err
		}
		muts = s.generate(srcs, r.Seed, r.Dir, r.rustTries())
		b, _ := json.MarshalIndent(map[string]any{"r": r.R, "seed": r.Seed, "count": r.rustTries(), "mutants": muts}, "", " ")
		os.WriteFile(mp, b, 0o644)
	}
	mine := cfg.shardMutants(muts)
	target := cfg.shardKillTarget(r.Mutants)
	cfg.logf("%s: %d mutants generated, %d in this shard, aiming at %d killed", r.Name, len(muts), len(mine), target)
	timeout := time.Duration(medianInt64(bl.RunMs))*4*time.Millisecond + 3*time.Minute
	if timeout > 25*time.Minute {
		timeout = 25 * time.Minute
	}
	killed := 0
	for _, m := range mine {
		if x, ok := have[(T2Record{Repo: r.Name, R: r.R, Mutant: m}).key()]; ok && x.Status == "killed" {
			killed++
		}
	}
	for _, m := range mine {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if killed >= target {
			break
		}
		if !cfg.Deadline.IsZero() && time.Now().After(cfg.Deadline) {
			cfg.logf("%s: budget exhausted, stopping at %d killed", r.Name, killed)
			break
		}
		rec := T2Record{Repo: r.Name, R: r.R, Mutant: m}
		if old, ok := have[rec.key()]; ok && !cfg.Rebuild && old.Status != "error" {
			continue
		}
		t0 := time.Now()
		c, mutated, err := r.MutantCommit(ctx, root, filepath.Join(cfg.Dir, "idx"), m)
		if err != nil {
			rec.Status, rec.Detail = "error", err.Error()
			store.Append(rec)
			continue
		}
		rec.Commit = c
		wt := filepath.Join(root, filepath.FromSlash(m.File))
		orig, err := os.ReadFile(wt)
		if err != nil {
			rec.Status, rec.Detail = "error", err.Error()
			store.Append(rec)
			continue
		}
		func() {
			defer func() {
				os.WriteFile(wt, orig, 0o644)
				git(context.Background(), root, "checkout", "-q", "--", ".")
			}()
			if err := os.WriteFile(wt, mutated, 0o644); err != nil {
				rec.Status, rec.Detail = "error", err.Error()
				return
			}
			ok, detail, err := s.compiles(ctx, timeout)
			switch {
			case err != nil:
				rec.Status, rec.Detail = "error", err.Error()
				return
			case !ok:
				rec.Status, rec.Detail = "nocompile", detail
				return
			}
			run, nocomp, to, err := s.run(ctx, timeout)
			switch {
			case err != nil:
				rec.Status, rec.Detail = "error", err.Error()
				return
			case to:
				rec.Status, rec.Detail = "timeout", "timed out after "+timeout.String()
				if run.Detail != "" {
					rec.Detail = run.Detail
				}
				return
			case nocomp:
				rec.Status, rec.Detail = "nocompile", run.Detail
				return
			case len(run.Units) == 0:
				rec.Status, rec.Detail = "error", "no unit ran: "+run.Detail
				return
			}
			rec.TestFiles = len(run.Units)
			rec.Red, rec.RedExcluded = goRedUnits(run, bl, excl)
			if len(rec.Red) > 0 { // confirm: the units must be red again in a second whole-suite run
				again, nocomp2, to2, err := s.run(ctx, timeout)
				if err != nil {
					rec.Status, rec.Detail = "error", err.Error()
					return
				}
				cand := rec.Red
				rec.Red, rec.Confirmed = nil, true
				red2 := map[string]bool{}
				if !to2 && !nocomp2 {
					r2, _ := goRedUnits(again, bl, excl)
					for _, u := range r2 {
						red2[u] = true
					}
				}
				for _, u := range cand {
					if red2[u] {
						rec.Red = append(rec.Red, u)
					} else {
						rec.RedUnconfirmed = append(rec.RedUnconfirmed, u)
					}
				}
			}
			rec.Status = "survived"
			if len(rec.Red) > 0 {
				rec.Status = "killed"
			}
		}()
		rec.Ms = time.Since(t0).Milliseconds()
		if st, err := git(ctx, root, "status", "--porcelain", "--untracked-files=no"); err != nil || strings.TrimSpace(st) != "" {
			return fmt.Errorf("%s: working tree not clean after %s: %v %.200s", r.Name, m.ID, err, st)
		}
		if err := store.Append(rec); err != nil {
			return err
		}
		if rec.Status == "killed" {
			killed++
		}
		cfg.logf("%s: %s %s %s:%d `%s` -> `%s`: %s (red %v) %s", r.Name, m.ID, m.Op, m.File, m.Line, short(m.Before), short(m.After), rec.Status, rec.Red, time.Duration(rec.Ms)*time.Millisecond)
	}
	return r.ensureClean(ctx, root)
}

// t2Packages is the list of project directories of r ("." by default).
func (r T2Repo) t2Packages() []string {
	if len(r.Packages) == 0 {
		return []string{"."}
	}
	return r.Packages
}

// lsTreeAt lists the files of the repository at R.
func (r T2Repo) lsTreeAt(ctx context.Context, root string) ([]string, error) {
	ls, err := git(ctx, root, "ls-tree", "-r", "--name-only", r.R)
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSpace(ls), "\n"), nil
}

// includedFile applies the manifest's Include (path prefixes; empty = everything) and Exclude (path prefixes) lists.
func (r T2Repo) includedFile(f string) bool {
	for _, e := range r.Exclude {
		if f == e || strings.HasPrefix(f, strings.TrimSuffix(e, "/")+"/") {
			return false
		}
	}
	if len(r.Include) == 0 {
		return true
	}
	for _, in := range r.Include {
		if f == in || strings.HasPrefix(f, strings.TrimSuffix(in, "/")+"/") {
			return true
		}
	}
	return false
}
