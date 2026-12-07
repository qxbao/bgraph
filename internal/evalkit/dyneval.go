package evalkit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/model"
)

// Evaluation of the Rust (E1) and Dart/Flutter (E2) dynamic layers, built to run on CI (docs/evaluation.md, "Rust and Dart
// dynamic layers"). Two checks, neither with the collector as oracle:
//
//   - Hybrid T2 (RunRustDynT2, RunDartDynT2): records made once at R in a clone of the repository, then for every killed mutant
//     of the cached static T2 oracle (`bgraph-eval t2 --ecosystem rust|dart` with the same manifest) the static selection and the
//     selection with the layer on, R→M. A violation is a red unit (Dart: test file; Rust: Cargo target) the hybrid selection
//     drops while the static selection had it, or, for Rust, a test function that fails on the mutated tree in a target the
//     layer filtered and that is not among the functions it keeps.
//   - Guard rate (RunDynGuardRate): over first-parent commits, the selection parent→commit with the layer on and no records:
//     the layer refuses (a guard), does not run (no narrowable unit selected), or passes every guard and stops at "no records".
//
// The code shared by both layers is here; the per-layer parts are in t2rustdyn.go and t2dartdyn.go.

// DynEvalConfig configures the evaluation of one repo.
type DynEvalConfig struct {
	T2       T2Config // the static T2 set of the same manifest (oracle.jsonl, baselines, checkouts); read only
	Repo     T2Repo
	Work     string // this evaluation's clones, state and caches
	Jobs     int    // recording parallelism (0: the layer's default)
	Rerecord bool
	// Shard, Shards: only the killed mutants whose index (in oracle order) mod Shards is Shard-1 (Shards 0 or 1: all). Every
	// shard records at R on its own; their t2.json files are concatenated with `--render --from`.
	Shard, Shards int
	// Opts: handed to bgraph.Open (the toolchain executables: Cargo, or Dart and Flutter); StateDir is set per repo.
	Opts bgraph.Options
}

func (c DynEvalConfig) logf(f string, a ...any) {
	c.T2.logf("%s: "+f, append([]any{c.Repo.Name}, a...)...)
}

func (c DynEvalConfig) clone() string { return filepath.Join(c.Work, c.Repo.Dir) }

// ParseShard parses "K/N" (1 <= K <= N); "" is 0/0 (no sharding).
func ParseShard(s string) (k, n int, err error) {
	if s == "" {
		return 0, 0, nil
	}
	a, b, ok := strings.Cut(s, "/")
	k, err1 := strconv.Atoi(a)
	n, err2 := strconv.Atoi(b)
	if !ok || err1 != nil || err2 != nil || n < 1 || k < 1 || k > n {
		return 0, 0, fmt.Errorf("--shard %q: want K/N with 1 <= K <= N", s)
	}
	return k, n, nil
}

// inShard reports whether the i-th (0-based) killed mutant belongs to this shard.
func (c DynEvalConfig) inShard(i int) bool {
	return c.Shards <= 1 || i%c.Shards == c.Shard-1
}

// DynClone makes the evaluation clone at rev: from the static T2 checkout when it exists, else from the manifest's remote
// (full history, which the guard rate needs).
func (c DynEvalConfig) DynClone(ctx context.Context, rev string) error {
	if err := GoDynClone(ctx, c.cloneSource(), c.clone(), rev); err != nil {
		return err
	}
	// The toolchains write lockfiles and build output into the checkout (Cargo.lock and pubspec.lock are often untracked in
	// libraries): keep them out of the snapshot so that recording sees the clean tree at R. Tracked files are not affected.
	return os.WriteFile(filepath.Join(c.clone(), ".git", "info", "exclude"), []byte(dynEvalExclude), 0o644)
}

const dynEvalExclude = "Cargo.lock\n/target/\npubspec.lock\n.dart_tool/\n/build/\n"

func (c DynEvalConfig) cloneSource() string {
	src := filepath.Join(c.T2.Dir, c.Repo.Dir)
	if _, err := os.Stat(filepath.Join(src, ".git")); err == nil {
		return src
	}
	return c.Repo.Remote
}

// killedMutants returns the latest oracle record of every killed mutant of the repo at R, in oracle order, filtered by only
// and by the shard.
func (c DynEvalConfig) killedMutants(only map[string]bool) ([]T2Record, error) {
	recs, err := loadOracle(c.T2.oraclePath())
	if err != nil {
		return nil, err
	}
	latest := map[string]T2Record{}
	var keys []string
	for _, x := range recs {
		if x.Repo != c.Repo.Name || x.R != c.Repo.R {
			continue
		}
		if _, ok := latest[x.key()]; !ok {
			keys = append(keys, x.key())
		}
		latest[x.key()] = x
	}
	var out []T2Record
	i := 0
	for _, k := range keys {
		o := latest[k]
		if o.Status != "killed" {
			continue
		}
		in := c.inShard(i)
		i++
		if !in || only != nil && !only[o.Mutant.ID] {
			continue
		}
		out = append(out, o)
	}
	return out, nil
}

// LayerRecordStat is one recording of the layer at R.
type LayerRecordStat struct {
	Reused  bool                  `json:"reused,omitempty"`
	Summary *bgraph.RecordSummary `json:"summary,omitempty"`
	Ms      int64                 `json:"ms"`
	Error   string                `json:"error,omitempty"`
}

func (c DynEvalConfig) record(ctx context.Context, ix *bgraph.Index, eco string) LayerRecordStat {
	if !c.Rerecord {
		if cur, err := ix.DynamicStatusOf(ctx, eco); err == nil && cur.CurrentEnv > 0 && cur.Usable > 0 {
			return LayerRecordStat{Reused: true}
		}
	}
	t0 := time.Now()
	sum, err := ix.Record(ctx, bgraph.RecordOptions{Eco: eco, Jobs: c.Jobs, Timeout: 10 * time.Minute})
	st := LayerRecordStat{Ms: time.Since(t0).Milliseconds()}
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Summary = &sum
	c.logf("record: %d units, %d complete, %d incomplete, %d failed in %s %v %v", sum.Units, sum.Complete, sum.Incomplete, sum.Failed,
		time.Duration(st.Ms)*time.Millisecond, sum.Reasons, sum.Warnings)
	return st
}

// ---- selection summary ----

// LayerSel summarizes the part of one selection the layer handles.
type LayerSel struct {
	Scope string `json:"scope"`
	// Units: selected units the layer may narrow (Rust: lib/bin/integration-test targets; Dart: test files).
	Units int `json:"units"`
	// Filtered (Rust): target -> the test functions it still runs (the layer filtered the target; none = compile only).
	Filtered    map[string][]string `json:"filtered,omitempty"`
	CompileOnly int                 `json:"compile_only,omitempty"`
	// Removed: what the layer dropped (Rust: "<target>#<function>"; Dart: test files).
	Removed []string `json:"removed,omitempty"`
	// Missed: red units (or "<target>#<function>" red functions) this selection does not run.
	Missed []string `json:"missed,omitempty"`
	Skip   string   `json:"skip,omitempty"` // why the layer did not run (dynamic_skipped)
}

// dynSummarize summarizes sel for layer eco. narrowable picks the units the layer handles; red are the oracle's red units
// and redFns their failing test functions (Rust; nil for Dart). removed picks the Narrowed entries of this layer.
func dynSummarize(sel model.Selection, eco string, narrowable func(model.SelectedTest) bool, removed func(string) bool, red []string, redFns map[string][]string) LayerSel {
	s := LayerSel{Scope: string(sel.Scope), Skip: ecoSkipReason(sel, eco)}
	byUnit := map[string]model.SelectedTest{}
	for _, t := range sel.Tests {
		byUnit[t.Unit] = t
		if !narrowable(t) {
			continue
		}
		s.Units++
		if t.ClassFilter {
			if s.Filtered == nil {
				s.Filtered = map[string][]string{}
			}
			s.Filtered[t.Unit] = slices.Clone(t.Classes)
			if len(t.Classes) == 0 {
				s.CompileOnly++
			}
		}
	}
	for _, n := range sel.Narrowed {
		if removed(n.Unit) {
			s.Removed = append(s.Removed, n.Unit)
		}
	}
	sort.Strings(s.Removed)
	full := sel.Scope == model.TierFull
	for _, u := range red {
		t, ok := byUnit[u]
		if !ok {
			if !full {
				s.Missed = append(s.Missed, u)
			}
			continue
		}
		if !t.ClassFilter {
			continue
		}
		for _, fn := range redFns[u] {
			if !slices.Contains(t.Classes, fn) {
				s.Missed = append(s.Missed, u+"#"+fn)
			}
		}
	}
	sort.Strings(s.Missed)
	return s
}

// dynIntroduced returns the misses of the hybrid selection that the static selection did not have: the layer's violations.
func dynIntroduced(static, hybrid LayerSel) []string {
	var out []string
	for _, m := range hybrid.Missed {
		unit, _, _ := strings.Cut(m, "#")
		if slices.Contains(static.Missed, m) || slices.Contains(static.Missed, unit) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// ---- hybrid T2 result ----

// DynMutant is one killed mutant checked with the layer.
type DynMutant struct {
	ID     string              `json:"id"`
	File   string              `json:"file"`
	Line   int                 `json:"line"`
	Op     string              `json:"op"`
	Red    []string            `json:"red"`
	RedFns map[string][]string `json:"red_fns,omitempty"` // Rust: red target -> failing test functions on the mutated tree
	// NotReproduced (Rust): oracle-red targets that passed when rerun alone on the mutated tree (kept as target-level red).
	NotReproduced []string `json:"not_reproduced,omitempty"`
	// Unattributed (Rust): red targets without a failing test function (a crash, a compile error of the target) that the hybrid
	// selection filtered: not a violation by definition, listed for a manual check.
	Unattributed []string `json:"unattributed,omitempty"`
	Static       LayerSel `json:"static"`
	Hybrid       LayerSel `json:"hybrid"`
	Violations   []string `json:"violations,omitempty"` // dynIntroduced(Static, Hybrid)
	Error        string   `json:"error,omitempty"`
}

// DynT2Result is the hybrid pass over one repo (or one shard of it).
type DynT2Result struct {
	Eco     string               `json:"eco"`
	Repo    string               `json:"repo"`
	R       string               `json:"r"`
	Shard   string               `json:"shard,omitempty"`
	Record  LayerRecordStat      `json:"record"`
	Status  bgraph.DynamicStatus `json:"status"`
	Mutants []DynMutant          `json:"mutants"`
	Error   string               `json:"error,omitempty"`
}

// Violations counts the layer's violations.
func (r DynT2Result) Violations() int {
	n := 0
	for _, m := range r.Mutants {
		n += len(m.Violations)
	}
	return n
}

// DynT2Markdown renders hybrid T2 results (shards of one repo are merged).
func DynT2Markdown(rs []DynT2Result) string {
	type agg struct {
		eco, r                                         string
		mutants, errs, viol, staticMiss, skipped, unat int
		narrowed, removed, filtered, compileOnly       int
		units                                          int
		records, usable                                int
		recErr                                         []string
		skips                                          map[string]int
	}
	byRepo := map[string]*agg{}
	var order []string
	for _, r := range rs {
		a := byRepo[r.Repo]
		if a == nil {
			a = &agg{eco: r.Eco, r: r.R, skips: map[string]int{}}
			byRepo[r.Repo] = a
			order = append(order, r.Repo)
		}
		if r.Error != "" {
			a.recErr = append(a.recErr, r.Error)
		}
		a.records = max(a.records, r.Status.Records)
		a.usable = max(a.usable, r.Status.Usable)
		for _, m := range r.Mutants {
			a.mutants++
			if m.Error != "" {
				a.errs++
				continue
			}
			a.viol += len(m.Violations)
			if len(m.Static.Missed) > 0 {
				a.staticMiss++
			}
			a.unat += len(m.Unattributed)
			if m.Hybrid.Skip != "" {
				a.skipped++
				a.skips[RbReasonClass(m.Hybrid.Skip)]++
			}
			if len(m.Hybrid.Removed) > 0 {
				a.narrowed++
			}
			a.removed += len(m.Hybrid.Removed)
			a.filtered += len(m.Hybrid.Filtered)
			a.compileOnly += m.Hybrid.CompileOnly
			a.units += m.Static.Units
		}
	}
	var b strings.Builder
	b.WriteString("| repo | eco | R | mutants | errors | violations | static misses | layer skipped | narrowed | removed | targets filtered (compile-only) | unattributed | records (usable) |\n")
	b.WriteString("|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, name := range order {
		a := byRepo[name]
		fmt.Fprintf(&b, "| %s | %s | %.10s | %d | %d | %d | %d | %d | %d | %d | %d (%d) | %d | %d (%d) |\n", name, a.eco, a.r, a.mutants, a.errs,
			a.viol, a.staticMiss, a.skipped, a.narrowed, a.removed, a.filtered, a.compileOnly, a.unat, a.records, a.usable)
	}
	for _, name := range order {
		a := byRepo[name]
		if len(a.recErr) > 0 {
			fmt.Fprintf(&b, "\n%s: %s\n", name, strings.Join(a.recErr, "; "))
		}
		if len(a.skips) > 0 {
			fmt.Fprintf(&b, "\n%s, why the layer was skipped:\n\n", name)
			for _, k := range sortedByCount(a.skips) {
				fmt.Fprintf(&b, "- %d: %s\n", a.skips[k], k)
			}
		}
	}
	var viol []string
	for _, r := range rs {
		for _, m := range r.Mutants {
			for _, v := range m.Violations {
				viol = append(viol, fmt.Sprintf("- %s %s %s:%d %s: %s", r.Repo, m.ID, m.File, m.Line, m.Op, v))
			}
			for _, u := range m.Unattributed {
				viol = append(viol, fmt.Sprintf("- (unattributed, check by hand) %s %s %s:%d %s: %s", r.Repo, m.ID, m.File, m.Line, m.Op, u))
			}
		}
	}
	if len(viol) > 0 {
		b.WriteString("\nViolations:\n\n" + strings.Join(viol, "\n") + "\n")
	}
	return b.String()
}

func sortedByCount(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys
}

// ---- guard rate ----

// DynGuardCommit is one first-parent commit.
type DynGuardCommit struct {
	C     string   `json:"c"`
	P     string   `json:"p"`
	Files []string `json:"files"`
	Scope string   `json:"scope"`
	Units int      `json:"units"` // selected units the layer may narrow
	// Stage: accepted (every guard passed; stops at "no records") | refused | inactive (no narrowable unit selected) | error.
	Stage  string `json:"stage"`
	Reason string `json:"reason,omitempty"`
	Bucket string `json:"bucket"`
}

// DynGuardResult is the guard rate over one repo's history.
type DynGuardResult struct {
	Eco      string           `json:"eco"`
	Repo     string           `json:"repo"`
	Head     string           `json:"head"`
	Examined int              `json:"examined"`
	Commits  []DynGuardCommit `json:"commits"`
}

// RunDynGuardRate examines the n first-parent commits ending at rev in clone: the selection parent→commit with layer eco on and
// no records (an index on the clone with an empty state directory; nothing is checked out).
func RunDynGuardRate(ctx context.Context, eco, name, clone, stateDir, rev string, n int, narrowable func(model.SelectedTest) bool,
	logf func(string, ...any)) (DynGuardResult, error) {
	res := DynGuardResult{Eco: eco, Repo: name, Head: rev}
	out, err := git(ctx, clone, "rev-list", "--first-parent", fmt.Sprintf("-n%d", n), rev)
	if err != nil {
		return res, err
	}
	os.RemoveAll(stateDir) // no records
	ix, err := bgraph.Open(ctx, clone, bgraph.Options{StateDir: stateDir})
	if err != nil {
		return res, err
	}
	defer ix.Close()
	for _, c := range strings.Fields(out) {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		res.Examined++
		gc := dynGuardOne(ctx, ix, eco, clone, c, narrowable)
		if gc.P == "" {
			continue // root commit
		}
		if logf != nil {
			logf("%s guard %.10s: %d files: %s %s", name, c, len(gc.Files), gc.Stage, gc.Reason)
		}
		res.Commits = append(res.Commits, gc)
	}
	return res, nil
}

func dynGuardOne(ctx context.Context, ix *bgraph.Index, eco, clone, c string, narrowable func(model.SelectedTest) bool) DynGuardCommit {
	gc := DynGuardCommit{C: c}
	p, err := git(ctx, clone, "rev-parse", c+"^1")
	if err != nil {
		return gc
	}
	gc.P = strings.TrimSpace(p)
	raw, err := git(ctx, clone, "diff", "--name-only", "--no-renames", gc.P, c)
	if err != nil {
		gc.Stage, gc.Reason = "error", err.Error()
		gc.Bucket = DynGuardBucket(gc)
		return gc
	}
	gc.Files = strings.Split(strings.TrimSpace(raw), "\n")
	sel, err := ix.Select(ctx, bgraph.Change{Base: gc.P, Head: c, Dynamic: bgraph.DynamicOn})
	if err != nil {
		gc.Stage, gc.Reason = "error", err.Error()
		gc.Bucket = DynGuardBucket(gc)
		return gc
	}
	classifyGuard(&gc, sel, eco, narrowable)
	return gc
}

// classifyGuard sets the stage of gc from the selection made with the layer on and no records.
func classifyGuard(gc *DynGuardCommit, sel model.Selection, eco string, narrowable func(model.SelectedTest) bool) {
	gc.Scope = string(sel.Scope)
	for _, t := range sel.Tests {
		if narrowable(t) {
			gc.Units++
		}
	}
	why := ecoSkipReason(sel, eco)
	switch {
	case why == "":
		gc.Stage, gc.Reason = "inactive", fmt.Sprintf("scope %s, %d units selected", sel.Scope, len(sel.Tests))
	case strings.HasPrefix(why, "no records"), strings.HasPrefix(why, "no state directory: no records"):
		gc.Stage = "accepted"
	default:
		gc.Stage, gc.Reason = "refused", why
	}
	gc.Bucket = DynGuardBucket(*gc)
}

// DynGuardBucket reduces a guard outcome to a bucket: the refusal reasons grouped by their prefix (a guard's reason is
// "<path>: <why>" for a changed file, or a selection-wide reason).
func DynGuardBucket(c DynGuardCommit) string {
	switch c.Stage {
	case "accepted":
		return "accepted"
	case "inactive":
		if c.Scope == string(model.TierFull) {
			return "inactive: full selection"
		}
		return "inactive: no narrowable unit selected"
	case "error":
		return "error"
	}
	w := c.Reason
	file, rest, ok := strings.Cut(w, ": ")
	if !ok || strings.Contains(file, " ") {
		rest = w
	}
	switch {
	case strings.HasPrefix(w, "the selection is full"):
		return "refused: full selection"
	case strings.HasPrefix(w, "widening"):
		return "refused: widening (manifest, lockfile, unresolved import or global change)"
	case strings.HasPrefix(rest, "status "):
		return "refused: not a modification (" + strings.TrimSuffix(rest[:min(len(rest), 8)], " ") + ")"
	case strings.HasPrefix(rest, "mode"):
		return "refused: file mode"
	case strings.HasPrefix(rest, "claimed"):
		return "refused: claimed build input"
	case strings.HasPrefix(rest, "build script"):
		return "refused: build script"
	case strings.HasPrefix(rest, "named by a bgraph.toml"):
		return "refused: bgraph.toml declaration or rule"
	case strings.HasPrefix(rest, "global input"):
		return "refused: global input"
	case strings.HasPrefix(rest, "not a Rust source file"), strings.HasPrefix(rest, "not a Dart"):
		return "refused: not a source or documentation file"
	case strings.HasPrefix(rest, "role "):
		return "refused: role (generated / non-source)"
	case strings.Contains(rest, "outside") && (strings.Contains(rest, "function") || strings.Contains(rest, "member") || strings.Contains(rest, "bod")):
		return "refused: declaration (change outside function bodies)"
	case strings.Contains(rest, "macro"):
		return "refused: macro"
	case strings.Contains(rest, "@dart="), strings.Contains(rest, "coverage:ignore"):
		return "refused: coverage-relevant comment (// @dart=, coverage:ignore)"
	case strings.Contains(rest, "parse"):
		return "refused: does not parse"
	}
	return "refused: " + RbReasonClass(w)
}

// DynGuardMarkdown renders guard-rate results.
func DynGuardMarkdown(rs []DynGuardResult) string {
	var b strings.Builder
	b.WriteString("| repo | eco | head | commits | accepted | refused | inactive | errors | accepted / (accepted + refused) |\n")
	b.WriteString("|---|---|---|---:|---:|---:|---:|---:|---:|\n")
	for _, r := range rs {
		st := map[string]int{}
		for _, c := range r.Commits {
			st[c.Stage]++
		}
		rate := "–"
		if d := st["accepted"] + st["refused"]; d > 0 {
			rate = fmt.Sprintf("%.0f%%", 100*float64(st["accepted"])/float64(d))
		}
		fmt.Fprintf(&b, "| %s | %s | %.10s | %d | %d | %d | %d | %d | %s |\n", r.Repo, r.Eco, r.Head, len(r.Commits), st["accepted"], st["refused"],
			st["inactive"], st["error"], rate)
	}
	for _, r := range rs {
		buckets := map[string]int{}
		for _, c := range r.Commits {
			if c.Stage == "refused" {
				buckets[c.Bucket]++
			}
		}
		if len(buckets) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s, refusals by reason:\n\n", r.Repo)
		for _, k := range sortedByCount(buckets) {
			fmt.Fprintf(&b, "- %d: %s\n", buckets[k], k)
		}
	}
	return b.String()
}
