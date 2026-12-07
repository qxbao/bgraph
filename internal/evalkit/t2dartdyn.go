package evalkit

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/dynamic/dartdyn"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/model"
)

// Hybrid T2 of the Dart/Flutter layer (see dyneval.go). The layer keeps or drops whole test files, which is also the unit of
// the static Dart oracle, so the oracle's red files are the verdict: a violation is a red file the static selection runs and
// the hybrid selection drops. The toolchain is the host's (dart, and flutter for a package whose pubspec depends on the
// Flutter SDK); `pub get` runs once per manifest package before recording.

// DartDynNarrowable reports whether the Dart layer handles selected unit t.
func DartDynNarrowable(t model.SelectedTest) bool {
	return (t.Runner == dart.RunnerDart || t.Runner == dart.RunnerFlutter) && dartdyn.Narrowable(t, dartdyn.Eco)
}

func dartDynRemoved(u string) bool { return strings.HasSuffix(u, ".dart") }

// RunDartDynT2 runs the hybrid pass of the Dart layer on one repo against the cached static oracle.
func RunDartDynT2(ctx context.Context, cfg DynEvalConfig, only map[string]bool) DynT2Result {
	r := cfg.Repo
	res := DynT2Result{Eco: dartdyn.Eco, Repo: r.Name, R: r.R}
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
	nr := r
	nr.Image = dartNativeImage
	c, err := startDartContainer(ctx, nr, cfg.clone())
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if err := c.pubGet(ctx, nr.dartPackages()); err != nil {
		res.Error = err.Error()
		return res
	}
	// The toolchain may rewrite tracked files (provider: Flutter rewrites analysis_options.yaml); record refuses a tree that
	// differs from HEAD, and such a write is not part of R. Restore tracked files only: the package config pub get made is
	// excluded from the snapshot (DynClone) and must stay.
	if st, err := git(ctx, cfg.clone(), "status", "--porcelain", "--untracked-files=no"); err != nil {
		res.Error = err.Error()
		return res
	} else if strings.TrimSpace(st) != "" {
		if _, err := git(ctx, cfg.clone(), "checkout", "-q", "--", "."); err != nil {
			res.Error = err.Error()
			return res
		}
		cfg.logf("%s: pub get rewrote tracked files (restored before recording): %s", r.Name, lastBytes(strings.TrimSpace(st), 300))
	}
	opts := cfg.Opts
	opts.StateDir = filepath.Join(cfg.Work, "state", r.Dir)
	ix, err := bgraph.Open(ctx, cfg.clone(), opts)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer ix.Close()
	res.Record = cfg.record(ctx, ix, dartdyn.Eco)
	if res.Record.Error != "" {
		res.Error = "record: " + res.Record.Error
		return res
	}
	res.Status, _ = ix.DynamicStatusOf(ctx, dartdyn.Eco)
	idx := filepath.Join(cfg.Work, "idx")
	for _, o := range killed {
		if ctx.Err() != nil {
			res.Error = ctx.Err().Error()
			return res
		}
		m := DynMutant{ID: o.Mutant.ID, File: o.Mutant.File, Line: o.Mutant.Line, Op: o.Mutant.Op, Red: o.Red}
		commit, _, err := r.MutantCommit(ctx, cfg.clone(), idx, o.Mutant)
		var st, hy model.Selection
		if err == nil {
			st, err = ix.Select(ctx, bgraph.Change{Base: r.R, Head: commit, Dynamic: bgraph.DynamicOff})
		}
		if err == nil {
			// The layer's compile check runs dart analyze on the working tree and refuses when it differs from the head
			// tree: put the mutated file on disk, as it is when a developer selects for their own change.
			var restore func() string
			if restore, err = cfg.applyMutant(ctx, idx, o.Mutant); err == nil {
				hy, err = ix.Select(ctx, bgraph.Change{Base: r.R, Head: commit, Dynamic: bgraph.DynamicOn})
				if why := restore(); why != "" && err == nil {
					err = errors.New(why)
				}
			}
		}
		if err != nil {
			m.Error = err.Error()
		} else {
			m.Static = dynSummarize(st, dartdyn.Eco, DartDynNarrowable, dartDynRemoved, o.Red, nil)
			m.Hybrid = dynSummarize(hy, dartdyn.Eco, DartDynNarrowable, dartDynRemoved, o.Red, nil)
			m.Violations = dynIntroduced(m.Static, m.Hybrid)
		}
		cfg.logf("%s %s:%d %s: red %v; static %d files, hybrid removed %d%s%s", m.ID, m.File, m.Line, m.Op, m.Red, m.Static.Units,
			len(m.Hybrid.Removed), map[bool]string{true: " VIOLATION " + strings.Join(m.Violations, ","), false: ""}[len(m.Violations) > 0],
			map[bool]string{true: "; skipped: " + m.Hybrid.Skip, false: ""}[m.Hybrid.Skip != ""]+m.Error)
		res.Mutants = append(res.Mutants, m)
	}
	return res
}
