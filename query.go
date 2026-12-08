package bgraph

import (
	"context"
	"errors"
	"runtime"
	"sync"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/tree"
)

// analyzed is one tree with every ecosystem's analysis of it.
type analyzed struct {
	Tree     tree.Tree
	Rules    *rules.File
	RulesKey string
	Analyses []*eco.Analysis
}

// analyzeRev analyzes a tree: rev == "" → the working tree (tracked + untracked non-ignored, relative to HEAD);
// otherwise the commit tree of rev. Analyses go through the memo (and its durable snapshots), like Select,
// and run across all ecosystems in parallel preserving deterministic output and error precedence.
// A malformed bgraph.toml is an error here: callers that query the graph cannot fail closed by widening.
func (ix *Index) analyzeRev(ctx context.Context, rev string) (*analyzed, error) {
	var t tree.Tree
	if rev == "" {
		head, err := ix.memo.revParse(ctx, ix.repo, "HEAD")
		if err != nil {
			return nil, err
		}
		_, wt, err := ix.snapshotWorkingTree(ctx, head, nil)
		if err != nil {
			return nil, err
		}
		t = wt
	} else {
		oid, err := ix.memo.revParse(ctx, ix.repo, rev)
		if err != nil {
			return nil, err
		}
		ct, err := ix.memo.commitTree(ctx, ix.repo, oid)
		if err != nil {
			return nil, err
		}
		t = ct
	}
	rf, rulesKey, err := ix.loadRules(t)
	if err != nil {
		return nil, err
	}
	ecos := Ecosystems(rf)
	// Files excluded by bgraph.toml [index] exclude or belonging to already-cached analyses are never prefetched.
	if err := ix.prefetchTree(ctx, t, rf, ecos, rulesKey); err != nil {
		return nil, err
	}
	defer ix.cache.Flush()
	defer ix.memo.prune()
	analyses, err := ix.analyzeEcos(ctx, t, ecos, rulesKey)
	if err != nil {
		return nil, err
	}
	return &analyzed{Tree: t, Rules: rf, RulesKey: rulesKey, Analyses: analyses}, nil
}

// analyzeEcos runs every ecosystem's Analyze on t concurrently through memoEco,
// preserving exact ecosystem slice order and deterministic first-error precedence.
func (ix *Index) analyzeEcos(ctx context.Context, t tree.Tree, ecos []eco.Ecosystem, rulesKey string) ([]*eco.Analysis, error) {
	if len(ecos) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	analyses := make([]*eco.Analysis, len(ecos))
	errs := make([]error, len(ecos))
	workers := min(len(ecos), max(2, runtime.NumCPU()))
	actx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch := make(chan int, len(ecos))
	for i := range ecos {
		ch <- i
	}
	close(ch)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				if actx.Err() != nil {
					return
				}
				a, err := memoEco{Ecosystem: ecos[i], m: &ix.memo, rules: rulesKey}.Analyze(actx, t, ix.cache)
				analyses[i], errs[i] = a, err
				if err != nil {
					cancel()
				}
			}
		}()
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var firstCancel error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if !errors.Is(err, context.Canceled) {
			return nil, err
		}
		if firstCancel == nil {
			firstCancel = err
		}
	}
	if firstCancel != nil {
		return nil, firstCancel
	}
	return analyses, nil
}
