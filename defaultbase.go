package bgraph

import (
	"context"
	"errors"
	"time"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
)

// DefaultBase picks the default base for the CLI: the merge-base of HEAD with origin/HEAD, then origin/main, main, master.
// Returns an error if no ref is usable (the caller should pass an empty Base → Select returns full/no_base, or report the error).
func (ix *Index) DefaultBase(ctx context.Context) (string, error) {
	return ix.memo.defaultBase(ctx, ix.repo)
}

// defaultBaseWithRef is DefaultBase with the ref it was taken from (`bgraph doctor` reports it).
func (ix *Index) defaultBaseWithRef(ctx context.Context) (base, ref string, err error) {
	for _, r := range []string{"origin/HEAD", "origin/main", "main", "master"} {
		if _, err := ix.repo.RevParse(ctx, r); err != nil {
			continue
		}
		if mb, err := ix.repo.MergeBase(ctx, "HEAD", r); err == nil {
			return mb, r, nil
		}
	}
	return "", "", errors.New("no default base found (origin/HEAD, origin/main, main, master); use --base")
}

// Unresolved analyzes the working tree and returns every unresolved import (with its widening scope), in a stable order by ecosystem.
func (ix *Index) Unresolved(ctx context.Context) ([]model.Unresolved, error) {
	_, list, err := ix.UnresolvedAt(ctx, "")
	return list, err
}

// UnresolvedAt analyzes rev ("" for the working tree, otherwise the commit tree of rev) and returns the resolved commit OID
// ("" for the working tree) and every unresolved import (with its widening scope), in a stable order by ecosystem.
func (ix *Index) UnresolvedAt(ctx context.Context, rev string) (string, []model.Unresolved, error) {
	st, err := ix.AnalyzeRev(ctx, rev)
	return st.Rev, st.Unresolved, err
}

// AnalysisStats are statistics of a tree analysis.
type AnalysisStats struct {
	Rev   string
	Files int
	Edges int
	Units int // distinct test units (by ID)
	// Unresolved: every unresolved import, plus the stale bgraph.toml declarations reported as Unresolved without a widening
	// (see UnresolvedImports).
	Unresolved []model.Unresolved
	Elapsed    time.Duration
}

// UnresolvedImports counts the unresolved imports of the analysis: Unresolved without the stale bgraph.toml declarations.
// `bgraph index` and `bgraph doctor` report this count.
func (s AnalysisStats) UnresolvedImports() int {
	n := 0
	for _, u := range s.Unresolved {
		if !configDiagnostic(u) {
			n++
		}
	}
	return n
}

// configDiagnostic reports whether u is a stale bgraph.toml declaration (reported with no widening) rather than an import.
func configDiagnostic(u model.Unresolved) bool {
	return u.File == rules.FileName && u.ScopeTier == model.TierNone
}

// distinctUnits are the test units of analyses, one per ID (what `bgraph index` and `bgraph doctor` count).
func distinctUnits(analyses []*eco.Analysis) []model.TestUnit {
	var all []model.TestUnit
	for _, a := range analyses {
		all = append(all, a.Tests...)
	}
	return selector.DedupUnits(all)
}

// Analyze runs every ecosystem's analysis on the working tree (Snapshot versus HEAD).
func (ix *Index) Analyze(ctx context.Context) (AnalysisStats, error) {
	return ix.AnalyzeRev(ctx, "")
}

// AnalyzeRev runs every ecosystem's analysis on rev ("" for the working tree, otherwise the commit tree of rev).
func (ix *Index) AnalyzeRev(ctx context.Context, rev string) (AnalysisStats, error) {
	start := time.Now()
	var st AnalysisStats
	if rev != "" {
		oid, err := ix.memo.revParse(ctx, ix.repo, rev)
		if err != nil {
			return st, err
		}
		st.Rev = oid
		rev = oid
	}
	an, err := ix.analyzeRev(ctx, rev)
	if err != nil {
		return st, err
	}
	st.Files = len(an.Tree.Files())
	for _, a := range an.Analyses {
		st.Edges += len(a.Edges)
		st.Unresolved = append(st.Unresolved, a.Unresolved...)
	}
	st.Units = len(distinctUnits(an.Analyses))
	st.Elapsed = time.Since(start)
	return st, nil
}
