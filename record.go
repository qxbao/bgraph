package bgraph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/dynamic/dartdyn"
	"github.com/qxbao/bgraph/internal/dynamic/dotnetdyn"
	"github.com/qxbao/bgraph/internal/dynamic/elixirdyn"
	"github.com/qxbao/bgraph/internal/dynamic/godyn"
	"github.com/qxbao/bgraph/internal/dynamic/nodedyn"
	"github.com/qxbao/bgraph/internal/dynamic/phpdyn"
	"github.com/qxbao/bgraph/internal/dynamic/pydyn"
	"github.com/qxbao/bgraph/internal/dynamic/rbdyn"
	"github.com/qxbao/bgraph/internal/dynamic/rustdyn"
	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/jvm"
	"github.com/qxbao/bgraph/internal/eco/node"
	"github.com/qxbao/bgraph/internal/eco/python"
	"github.com/qxbao/bgraph/internal/glob"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// DynamicRecord is one record of the dynamic layer (docs/dynamic-layer.md §3).
type DynamicRecord = dynamic.Record

// RecordOptions configures Index.Record.
type RecordOptions struct {
	// Eco: the ecosystem to record ("python", "node", "jvm", "dotnet", "ruby", "php", "go", "rust", "dart" or "elixir"). Empty: the ecosystems of bgraph.toml [dynamic_layer] ecosystems when
	// set, otherwise every ecosystem with a dynamic layer that has test units.
	Eco        string
	Units      string        // glob on unit IDs (test files); empty: every unit
	Jobs       int           // parallel units; <= 0: half the CPUs (Python), a quarter (Node)
	Timeout    time.Duration // per unit; <= 0: 10 minutes
	AllowDirty bool          // record a working tree that differs from HEAD (dependencies keyed by the content on disk)
	// Out: write the records to this JSONL file (to import elsewhere with ImportRecords) instead of the state directory.
	Out string
	// Env: extra environment variables for the test processes (e.g. PYTHONPATH=<checkout>/src so that a worktree's sources
	// shadow an editable install of another checkout). They are not part of the environment fingerprint; records carry a hash
	// of them (RunEnv) so that Resume keeps only records made with the same Env.
	Env []string
	// BuildArgs: extra Maven/Gradle arguments of the JVM recording build (e.g. -Dmaven.repo.local=...), or extra arguments of
	// `dotnet build` / `dotnet test` of the .NET recording (e.g. -c Release).
	BuildArgs []string
	// KeepLogs keeps the JVM collector logs (for debugging; they are removed by default).
	KeepLogs bool
	// Resume (Python, Node, Ruby, PHP, Go, Rust, Dart, Elixir): do not run again the units or test functions whose stored
	// record (in the state directory, or Out) is still current at the recorded tree: same environment and collector, passed,
	// dependencies unchanged; for Python, Node, Ruby and PHP also the same Env and a recorded tree with exactly the file
	// paths of the working tree (a file added since could be picked up by a new run; Go and Rust check the source files of
	// the recorded package directories and put Env in their environment fingerprint). Their records stay as they are. With a
	// recording cancelled midway (whose finished records are stored), the next Resume run only runs what is left.
	Resume bool
	// ShardIndex and ShardTotal partition candidate test units deterministically across parallel CI recorders (1-based: 1 <= ShardIndex <= ShardTotal;
	// both 0 means no sharding). Every matching unit belongs to exactly one shard.
	ShardIndex int
	ShardTotal int
	// Progress is called after each unit.
	Progress func(done, total int, rec DynamicRecord, elapsed time.Duration, tail string)

	// The runner arguments of the units being recorded (runnerargs.go), set per group of units by Record: they are applied to the
	// runner but stay out of the base fingerprint, which the selection computes without them; runnerKey is mixed into it instead.
	runnerKey   string
	runnerEnv   []string // KEY=VALUE for the unit processes
	runnerBuild []string // build arguments (go list / go test -c, Maven/Gradle, dotnet build/test)
	runnerArgs  []string // arguments of the runner command of each unit (pytest, Node runners, RSpec/Minitest/Rails, PHPUnit/Pest)
	runnerTest  []string // Go test-binary arguments (-test.short...)
}

// RecordSummary is the outcome of Index.Record.
type RecordSummary struct {
	Ecos       []string       `json:"ecos"`
	Units      int            `json:"units"`
	Reused     int            `json:"reused,omitempty"` // units not run because their record is current (Resume)
	Recorded   int            `json:"recorded"`
	Complete   int            `json:"complete"`   // complete and passed: usable at the recorded commit
	Incomplete int            `json:"incomplete"` // not complete (passed or not)
	Failed     int            `json:"failed"`     // the run did not pass
	Reasons    map[string]int `json:"reasons"`    // incomplete reasons (one count per record and reason)
	Skipped    []string       `json:"skipped,omitempty"`
	Commit     string         `json:"commit"`
	Env        string         `json:"env"` // fingerprint of the last recorded ecosystem
	Store      string         `json:"store"`
	Elapsed    time.Duration  `json:"elapsed"`
	Warnings   []string       `json:"warnings,omitempty"`
	// Toolchain: allowlisted native addons loaded by the recorded Node units, with their number of records
	// (docs/dynamic-layer.md §8.3).
	Toolchain map[string]int `json:"toolchain,omitempty"`
}

// recordUnits lists the Python test units of the working tree.
func (ix *Index) recordUnits(an *analyzed) ([]pydyn.Unit, []string) {
	var units []model.TestUnit
	for _, a := range an.Analyses {
		for _, u := range a.Tests {
			if u.Eco == python.Name {
				units = append(units, u)
			}
		}
	}
	var out []pydyn.Unit
	var skipped []string
	for _, u := range selector.DedupUnits(units) {
		if u.Whole {
			skipped = append(skipped, u.ID+": whole-project unit (test files unknown)")
			continue
		}
		if u.Runner == python.RunnerUnittest {
			skipped = append(skipped, u.ID+": stdlib unittest runner (not recorded by pytest collector)")
			continue
		}
		if !an.Tree.Has(u.ID) {
			skipped = append(skipped, u.ID+": directory unit (pytest collection hook; its items are not files of the record)")
			continue
		}
		out = append(out, pydyn.Unit{ID: u.ID, Project: u.Project, Runner: u.Runner, Config: u.Config, Files: u.Files})
	}
	return out, skipped
}

// nodeRecordUnits lists the Node test units of the working tree, with the incomplete reasons known before running them
// (docs/dynamic-layer.md §8.3 rule 4: a vite/vitest config with an import bgraph cannot resolve; a jest config naming a hasteImpl).
func (ix *Index) nodeRecordUnits(an *analyzed) ([]nodedyn.Unit, []string) {
	var units []model.TestUnit
	var badVite, hasteImpl []string // directories of such configs
	for _, a := range an.Analyses {
		for _, u := range a.Tests {
			if u.Eco == node.Name {
				units = append(units, u)
			}
		}
		for _, un := range a.Unresolved {
			if node.ViteConfig(un.File) {
				badVite = append(badVite, path.Dir(un.File))
			}
		}
	}
	for _, p := range an.Tree.Files() {
		if node.InNodeModules(p) || !(node.JestConfigFile(p) || path.Base(p) == "package.json") {
			continue
		}
		if b, err := an.Tree.Read(p); err == nil && strings.Contains(string(b), "hasteImplModulePath") {
			hasteImpl = append(hasteImpl, path.Dir(p))
		}
	}
	related := func(proj string, dirs []string) bool {
		for _, d := range dirs {
			if eco.Within(proj, d) || eco.Within(d, proj) {
				return true
			}
		}
		return false
	}
	var out []nodedyn.Unit
	var skipped []string
	for _, u := range selector.DedupUnits(units) {
		switch {
		case u.Whole:
			skipped = append(skipped, u.ID+": whole-project unit (test files unknown)")
			continue
		case u.Runner == "playwright":
			skipped = append(skipped, u.ID+": browser runner (playwright)")
			continue
		case u.Runner == "bun":
			skipped = append(skipped, u.ID+": bun runtime runner (bun)")
			continue
		}
		nu := nodedyn.Unit{ID: u.ID, Project: u.Project, Runner: u.Runner, Files: u.Files}
		if u.Runner == "vitest" && related(u.Project, badVite) {
			nu.Incomplete = append(nu.Incomplete, "the vite/vitest configuration has imports bgraph cannot resolve (bundled natively)")
		}
		if u.Runner == "jest" && related(u.Project, hasteImpl) {
			nu.Incomplete = append(nu.Incomplete, "jest hasteImplModulePath (content-derived haste names)")
		}
		out = append(out, nu)
	}
	return out, skipped
}

// errEcoUnavailable marks a recording error of an ecosystem whose toolchain cannot record (missing tool or component): an
// ecosystem picked only because the repository has its test units is then skipped with a warning instead of failing Record.
var errEcoUnavailable = errors.New("cannot record here")

// recordEcos returns the ecosystems Record records, and whether they were requested (--eco or [dynamic_layer] ecosystems)
// rather than picked from the test units of the working tree.
func recordEcos(opt RecordOptions, rf *rules.File, an *analyzed) ([]string, bool, error) {
	if opt.Eco != "" {
		if !dynamic.Supported(opt.Eco) {
			return nil, true, fmt.Errorf("ecosystem %q has no dynamic layer", opt.Eco)
		}
		return []string{opt.Eco}, true, nil
	}
	if rf != nil && len(rf.Dynamic.Ecosystems) > 0 {
		return rf.Dynamic.Ecosystems, true, nil
	}
	var ecos []string
	for _, e := range rules.DynamicEcosystems {
		for _, a := range an.Analyses {
			if slices.ContainsFunc(a.Tests, func(u model.TestUnit) bool { return u.Eco == e }) {
				ecos = append(ecos, e)
				break
			}
		}
	}
	return ecos, false, nil
}

// Record runs every test unit of the working tree in its own process (tree) with the collector of its ecosystem and stores the
// records (docs/dynamic-layer.md §4, §8). It refuses a working tree that differs from HEAD unless AllowDirty. When ctx is
// cancelled, the records of the units that finished before cancellation are stored before the error is returned.
func (ix *Index) Record(ctx context.Context, opt RecordOptions) (RecordSummary, error) {
	t0 := time.Now()
	sum := RecordSummary{Reasons: map[string]int{}}
	head, err := ix.repo.RevParse(ctx, "HEAD")
	if err != nil {
		return sum, err
	}
	change, wt, err := ix.repo.Snapshot(ctx, head)
	if err != nil {
		return sum, err
	}
	change.Files = slices.DeleteFunc(change.Files, localRules)
	if len(change.Files) > 0 && !opt.AllowDirty {
		ex := make([]string, 0, 3)
		for i, f := range change.Files {
			if i == 3 {
				break
			}
			ex = append(ex, f.Path)
		}
		return sum, fmt.Errorf("the working tree differs from HEAD (%d files, e.g. %s): commit or stash, or use --allow-dirty",
			len(change.Files), strings.Join(ex, ", "))
	}
	if opt.Out == "" && ix.stateDir == "" {
		return sum, errors.New("no state directory to store records in (use --out)")
	}
	rf, _, err := ix.loadRules(wt)
	if err != nil {
		return sum, err
	}
	an, err := ix.analyzeRev(ctx, "")
	if err != nil {
		return sum, err
	}
	if opt.ShardIndex != 0 || opt.ShardTotal != 0 {
		if opt.ShardTotal < 1 || opt.ShardIndex < 1 || opt.ShardIndex > opt.ShardTotal {
			return sum, fmt.Errorf("invalid shard %d/%d (want 1 <= index <= total)", opt.ShardIndex, opt.ShardTotal)
		}
	}
	keep := func(string) bool { return true }
	if opt.Units != "" {
		pat, err := glob.Compile(opt.Units)
		if err != nil {
			return sum, fmt.Errorf("--units: %w", err)
		}
		keep = pat.Match
	}
	ecos, requested, err := recordEcos(opt, rf, an)
	if err != nil {
		return sum, err
	}
	sum.Commit = head
	now := time.Now()
	stores := map[string][]dynamic.Record{}
	runEnv, paths := opt.callerEnvKey(), pathsKey(wt)
	var all []dynamic.Record
	totalMatched := 0
	// stopped: ctx was cancelled or an ecosystem failed; the records made so far are stored and the error is returned (a
	// cancelled ecosystem may hand back the records of the units that finished; a failed one hands back none).
	var stopped error
	var unavailable error // the first ecosystem skipped for its toolchain (not requested)
	for _, e := range ecos {
		ecoKeep := keep
		if opt.ShardTotal > 0 {
			var ids []string
			for _, a := range an.Analyses {
				for _, u := range a.Tests {
					if u.Eco == e && !u.Whole && keep(u.ID) {
						ids = append(ids, u.ID)
					}
				}
			}
			totalMatched += len(ids)
			selected := ShardUnits(ids, opt.ShardIndex, opt.ShardTotal)
			if len(selected) == 0 {
				continue
			}
			ecoKeep = func(id string) bool { return keep(id) && selected[id] }
		}
		var recs []dynamic.Record
		var skipped []string
		reused := sum.Reused
		recs, skipped, err = ix.recordWithRunners(ctx, e, opt, rf, an, wt, head, now, ecoKeep, &sum)
		sum.Skipped = append(sum.Skipped, skipped...)
		if err != nil && ctx.Err() == nil {
			if !requested && errors.Is(err, errEcoUnavailable) {
				// Picked only because the repository has its test units: a missing toolchain skips it, as if not asked for.
				sum.Warnings = append(sum.Warnings, fmt.Sprintf("%s skipped (not requested; record it with --eco %s or [dynamic_layer] ecosystems): %v", e, e, err))
				if unavailable == nil {
					unavailable = err
				}
				continue
			}
			// A failed ecosystem stores nothing of its own; the records of the ecosystems before it are stored below.
			recs = nil
		}
		for i := range recs {
			recs[i].RunEnv, recs[i].Paths = runEnv, paths
		}
		// An ecosystem whose every unit Resume kept has no new record but is still recorded (its store holds them).
		if len(recs) > 0 || sum.Reused > reused {
			sum.Ecos = append(sum.Ecos, e)
			stores[e] = recs
			all = append(all, recs...)
		}
		if err != nil {
			stopped = err
			break
		}
	}
	if stopped != nil && len(all) == 0 {
		return sum, stopped
	}
	if stopped == nil && sum.Units == 0 && sum.Reused == 0 {
		if opt.ShardTotal > 0 && totalMatched > 0 {
			if opt.Out != "" {
				sum.Store = opt.Out
				var old []dynamic.Record
				if opt.Resume {
					old, _ = dynamic.Load(opt.Out)
				}
				if serr := dynamic.Save(opt.Out, dynamic.Merge(old, nil)); serr != nil {
					return sum, serr
				}
			}
			sum.Elapsed = time.Since(t0)
			return sum, nil
		}
		if unavailable != nil {
			return sum, unavailable // nothing else was recorded: the skip is the answer
		}
		return sum, errors.New("no test unit to record")
	}
	for _, r := range all {
		sum.Recorded++
		if !r.Pass {
			sum.Failed++
		}
		if !r.Complete {
			sum.Incomplete++
			for _, why := range strings.Split(r.Incomplete, "; ") {
				sum.Reasons[reasonKey(why)]++
			}
		} else if r.Pass {
			sum.Complete++
		}
		for _, t := range r.Toolchain {
			if sum.Toolchain == nil {
				sum.Toolchain = map[string]int{}
			}
			sum.Toolchain[t]++
		}
	}
	err = nil // the loop's error is in stopped
	if opt.Out != "" {
		sum.Store = opt.Out
		var old []dynamic.Record
		if opt.Resume {
			old, _ = dynamic.Load(opt.Out) // the records Resume did not run again
		}
		err = dynamic.Save(opt.Out, dynamic.Merge(old, all))
	} else {
		var paths []string
		for _, e := range sum.Ecos {
			p := dynamic.StorePath(ix.stateDir, e)
			paths = append(paths, p)
			if len(stores[e]) == 0 {
				continue // every unit kept by Resume: the store is already current
			}
			w, aerr := dynamic.Add(p, stores[e])
			sum.Warnings = append(sum.Warnings, w...)
			if aerr != nil && err == nil {
				err = aerr
			}
		}
		sum.Store = strings.Join(paths, ", ")
	}
	sum.Elapsed = time.Since(t0)
	if stopped != nil {
		return sum, errors.Join(stopped, err)
	}
	return sum, err
}

// resumeRecords loads existing stored records for ecosystem eco when opt.Resume is set.
func (ix *Index) resumeRecords(opt RecordOptions, eco string) []dynamic.Record {
	if !opt.Resume {
		return nil
	}
	store := opt.Out
	if store == "" {
		store = dynamic.StorePath(ix.stateDir, eco)
	}
	old, _ := dynamic.Load(store)
	return old
}

// resumable returns the units of current (dynamic.Current's records of one environment) whose record a resumed recording may
// keep without running the unit again (Python, Node, Ruby, PHP):
//   - made under the same caller environment (RecordOptions.Env, RunEnv), which the environment fingerprint leaves out;
//   - made in a tree with exactly the paths of wt (Paths). dynamic.Current only checks the files a record lists; a file added
//     since (a conftest.py on a test's path, a Jest __mocks__ file, a file in a directory a Ruby unit lists, a PHP file found
//     by a glob) could be picked up by a new run and become a dependency the old record lacks. With the same paths no such
//     file exists, and a changed or removed dependency fails dynamic.Current.
func resumable(opt RecordOptions, wt tree.Tree, current map[string]dynamic.Record) map[string]dynamic.Record {
	if len(current) == 0 {
		return current
	}
	runEnv, paths := opt.callerEnvKey(), pathsKey(wt)
	out := map[string]dynamic.Record{}
	for unit, r := range current {
		if r.RunEnv == runEnv && r.Paths == paths {
			out[unit] = r
		}
	}
	return out
}

// pathsKey is a digest of the paths of t (files, sorted), stored in records as Paths.
func pathsKey(t tree.Tree) string {
	h := sha256.New()
	for _, p := range t.Files() {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// callerEnvKey identifies the caller's extra environment (Env) of the unit processes: "" for none, else a hash of the
// variables in order (a later duplicate overrides an earlier one).
func (o RecordOptions) callerEnvKey() string {
	if len(o.Env) == 0 {
		return ""
	}
	h := sha256.Sum256([]byte(strings.Join(o.Env, "\x00")))
	return hex.EncodeToString(h[:])
}

// recordPython records the Python units (docs/dynamic-layer.md §4).
func (ix *Index) recordPython(ctx context.Context, opt RecordOptions, rf *rules.File, an *analyzed, wt tree.Tree, head string,
	now time.Time, keep func(string) bool, sum *RecordSummary) ([]dynamic.Record, []string, error) {
	units, skipped := ix.recordUnits(an)
	units = slices.DeleteFunc(units, func(u pydyn.Unit) bool { return !keep(u.ID) })
	if len(units) == 0 {
		return nil, skipped, nil
	}
	py, _, trust := ix.dynamicConfig(rf)
	exe, err := pydyn.ResolvePython(ix.repo.Root, py)
	if err != nil {
		return nil, skipped, fmt.Errorf("python interpreter: %w", err)
	}
	in, err := ix.probes.Get(ctx, exe, ix.repo.Root, ix.tmpDir())
	if err != nil {
		return nil, skipped, fmt.Errorf("python interpreter: %w", err)
	}
	collector := pydyn.Collector(trust)
	env := mixEnv(pydyn.Fingerprint(collector, in.Lines, wt), opt.runnerKey)
	sum.Env = env
	if opt.Resume {
		current := resumable(opt, wt, dynamic.Current(ix.resumeRecords(opt, python.Name), python.Name, env, collector, wt))
		var todo []pydyn.Unit
		for _, u := range units {
			if _, ok := current[u.ID]; ok {
				sum.Reused++
				continue
			}
			todo = append(todo, u)
		}
		units = todo
		if len(units) == 0 {
			return nil, dedupe(skipped), nil
		}
	}
	jobs := opt.Jobs
	if jobs <= 0 {
		jobs = pydyn.DefaultJobs()
	}
	byID := map[string]pydyn.Unit{}
	for _, u := range units {
		byID[u.ID] = u
	}
	ropt := pydyn.RunOptions{Python: exe, Root: ix.repo.Root, TmpDir: ix.tmpDir(), Timeout: opt.Timeout, Jobs: jobs, TrustNative: trust, Env: opt.runEnv(),
		Args: opt.runnerArgs}
	if opt.Progress != nil {
		ropt.Progress = func(done, total int, o pydyn.Outcome) {
			opt.Progress(done, total, pydyn.RecordOf(o, byID[o.Unit], wt, ix.repo.Root, env, collector, head, now), o.Elapsed, o.Tail)
		}
	}
	outs, err := pydyn.Collect(ctx, ropt, units)
	partial := err != nil && ctx.Err() != nil && len(outs) > 0
	if err != nil && !partial {
		return nil, dedupe(skipped), err
	}
	sum.Units += len(outs)
	recs := make([]dynamic.Record, 0, len(outs))
	for _, o := range outs {
		recs = append(recs, pydyn.RecordOf(o, byID[o.Unit], wt, ix.repo.Root, env, collector, head, now))
	}
	return recs, dedupe(skipped), err
}

// dedupe drops repeated entries, keeping the first (each group's recorder call lists the units it can never record again).
func dedupe(ss []string) []string {
	seen := map[string]bool{}
	return slices.DeleteFunc(ss, func(s string) bool {
		if seen[s] {
			return true
		}
		seen[s] = true
		return false
	})
}

// runEnv is the environment of the unit processes: the caller's (Env) then the runner environment of the group being recorded.
func (o RecordOptions) runEnv() []string {
	if len(o.runnerEnv) == 0 {
		return o.Env
	}
	return append(slices.Clone(o.Env), o.runnerEnv...)
}

// buildArgs are the caller's build arguments (BuildArgs) then the runner build arguments of the group being recorded.
func (o RecordOptions) buildArgs() []string {
	if len(o.runnerBuild) == 0 {
		return o.BuildArgs
	}
	return append(slices.Clone(o.BuildArgs), o.runnerBuild...)
}

// recordNode records the Node units (docs/dynamic-layer.md §8).
func (ix *Index) recordNode(ctx context.Context, opt RecordOptions, rf *rules.File, an *analyzed, wt tree.Tree, head string,
	now time.Time, keep func(string) bool, sum *RecordSummary) ([]dynamic.Record, []string, error) {
	units, skipped := ix.nodeRecordUnits(an)
	units = slices.DeleteFunc(units, func(u nodedyn.Unit) bool { return !keep(u.ID) })
	if len(units) == 0 {
		return nil, skipped, nil
	}
	_, nodeCfg, trust := ix.dynamicConfig(rf)
	exe, err := nodedyn.ResolveNode(ix.repo.Root, nodeCfg)
	if err != nil {
		return nil, skipped, fmt.Errorf("node: %w", err)
	}
	probe, err := ix.nodeProbes.Get(ctx, exe, ix.repo.Root)
	if err != nil {
		return nil, skipped, fmt.Errorf("node: %w", err)
	}
	installed, _, err := nodedyn.Installed(ix.repo.Root, wt)
	if err != nil {
		return nil, skipped, err
	}
	collector := nodedyn.Collector(trust)
	env := mixEnv(nodedyn.Fingerprint(collector, probe, installed, wt), opt.runnerKey)
	sum.Env = env
	if opt.Resume {
		current := resumable(opt, wt, dynamic.Current(ix.resumeRecords(opt, node.Name), node.Name, env, collector, wt))
		var todo []nodedyn.Unit
		for _, u := range units {
			if _, ok := current[u.ID]; ok {
				sum.Reused++
				continue
			}
			todo = append(todo, u)
		}
		units = todo
		if len(units) == 0 {
			return nil, skipped, nil
		}
	}
	jobs := opt.Jobs
	if jobs <= 0 {
		jobs = nodedyn.DefaultJobs()
	}
	byID := map[string]nodedyn.Unit{}
	for _, u := range units {
		byID[u.ID] = u
	}
	ropt := nodedyn.RunOptions{Node: exe, Root: ix.repo.Root, TmpDir: ix.tmpDir(), Timeout: opt.Timeout, Jobs: jobs, Trust: trust, Env: opt.runEnv(),
		Args: opt.runnerArgs}
	if opt.Progress != nil {
		ropt.Progress = func(done, total int, o nodedyn.Outcome) {
			opt.Progress(done, total, nodedyn.RecordOf(o, byID[o.Unit], wt, ix.repo.Root, env, collector, head, now), o.Elapsed, o.Tail)
		}
	}
	outs, err := nodedyn.Collect(ctx, ropt, units)
	partial := err != nil && ctx.Err() != nil && len(outs) > 0
	if err != nil && !partial {
		return nil, skipped, err
	}
	sum.Units += len(outs)
	recs := make([]dynamic.Record, 0, len(outs))
	for _, o := range outs {
		recs = append(recs, nodedyn.RecordOf(o, byID[o.Unit], wt, ix.repo.Root, env, collector, head, now))
	}
	return recs, skipped, err
}

// reasonKey drops the file name from per-file reasons so that the histogram groups them.
func reasonKey(why string) string {
	for _, pre := range []string{"reads untracked file ", "cannot hash ", "the unit's own file ", "native addon in the repository: ",
		"unmapped repository class ", "repository class loaded before the agent: ", "maps repository file ", "starts a process: ",
		"native library in the repository: ", "native library outside the JDK and the OS: ", "reads class file that no longer exists: ",
		"reads an archive built in the repository: ", "reads build output that is not a copy of a tracked file: ", "build: ",
		"forks ran classes the runner did not report: ", "loads untracked file ", "reads untracked file ",
		"native extension in the repository: ", "starts a non-Ruby process: ", "starts a Ruby process that wrote no coverage: ",
		"starts a Ruby process whose pid is unknown: ", "exec of a Ruby process that wrote no coverage: ", "the collector raised ",
		"the tests called Coverage.", "unreadable collector output ", "includes untracked file ", "sees untracked file ",
		"starts a process (", "another coverage user: ", "forks the process (", "replaces the process (pcntl_exec) at ",
		"loads a PHP extension (dl) at ", "calls native code through FFI at ", "the runner started ",
		"lists a test file that is not tracked: ", "lists a test file outside the configured test directories: ", "test file ",
		"listing the test files: ", "malformed line table for ", "cannot install the collector's output buffer", "reads a file without the stream wrapper (", "writes a file outside the repository and its temporary directory: ",
		"reads a file written into the vendor directory after composer install: ", "reads shared state another test file wrote: ",
		"starts a process the collector does not observe (", "a covered file maps to no tracked repository file: ",
		"compiles untracked repository file ", "a covered file is not among the compiled files: ", "go tool covdata textfmt: ",
		"builds module ", "builds with a go.work outside the repository: ", "go list: ", "go test -c: ", "-test.list: ",
		"malformed coverage profile line ", "executed process-spawning call ", "llvm-profdata merge: ", "llvm-cov export: ",
		"cargo test --no-run: ", "--list: ", "builds path dependency outside the repository: ", "cannot inspect executed file ",
		"missing dep-info (.d) for compiled artifact ",
		"uses dart:io or process I/O (unobserved by Dart VM coverage): ", "uses dart:ffi (native code is unobserved by Dart VM coverage): ",
		"spawns isolate or loads dynamic URI (unobserved by Dart VM coverage): ", "uses dart:mirrors (reflection is unobserved by Dart VM coverage): ",
		"reads Flutter assets or goldens (unobserved by Dart VM coverage): ", "executed untracked repository file ",
		"missing coverage canary for ", "missing test suite canary for ", "empty LCOV coverage report for ",
		"non-VM test platform ", "uncertain scan of ", "escaped import URI (unobserved by Dart VM coverage): ",
		"reads sources or goldens through package:", "coverage:ignore markers hide lines from coverage: ", "prepare package ",
		"cannot read dependency ", "missing coverage report ", "malformed LCOV ", "parse VM coverage JSON", "malformed VM coverage ",
		"unverified external package ",
		"uses unobserved I/O (", "uses unobserved native/port I/O (", "uses dynamic code loading (", "uses dynamic code/priv loading (",
		"opened external port or OS command: ", "unmapped BEAM module ", "loaded untracked repository file ",
		"malformed coverage entry for ", "mix compile failed: "} {
		if strings.HasPrefix(why, pre) {
			return strings.TrimSpace(pre)
		}
	}
	return why
}

// ParseShard parses a 1-based shard specification "I/N" (empty string -> 0, 0, nil).
func ParseShard(spec string) (index, total int, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0, 0, nil
	}
	a, b, ok := strings.Cut(spec, "/")
	if !ok {
		return 0, 0, fmt.Errorf("invalid --shard %q (want I/N, e.g. 1/4)", spec)
	}
	index, err1 := strconv.Atoi(strings.TrimSpace(a))
	total, err2 := strconv.Atoi(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || total < 1 || index < 1 || index > total {
		return 0, 0, fmt.Errorf("invalid --shard %q (want 1 <= I <= N)", spec)
	}
	return index, total, nil
}

// ShardUnits partitions unique sorted unit IDs deterministically across shardTotal shards (1-based shardIndex),
// guaranteeing an exact disjoint union across shardIndex = 1..shardTotal.
func ShardUnits(ids []string, shardIndex, shardTotal int) map[string]bool {
	if shardTotal <= 0 || shardIndex < 1 || shardIndex > shardTotal || len(ids) == 0 {
		return nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	out := map[string]bool{}
	for i, id := range sorted {
		if i%shardTotal == shardIndex-1 {
			out[id] = true
		}
	}
	return out
}

// MergeRecordFiles merges one or more dynamic JSONL record files (typically from sharded CI recordings) into out,
// keeping the newest record per (eco, unit, env) via dynamic.Merge. Fails closed if any input file is missing.
func MergeRecordFiles(files []string, out string) (int, []string, error) {
	if len(files) == 0 {
		return 0, nil, errors.New("dynamic merge: at least one input file is required")
	}
	if strings.TrimSpace(out) == "" {
		return 0, nil, errors.New("dynamic merge: output file (-o) is required")
	}
	var merged []dynamic.Record
	var warns []string
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			return 0, warns, err
		}
		recs, w := dynamic.Load(f)
		warns = append(warns, w...)
		merged = dynamic.Merge(merged, recs)
	}
	if err := dynamic.Save(out, merged); err != nil {
		return 0, warns, err
	}
	return len(merged), warns, nil
}

// ImportRecords merges the records of a JSONL file (made by Record with Out, typically on CI) into the state directory.
func (ix *Index) ImportRecords(file string) (int, []string, error) {
	if ix.stateDir == "" {
		return 0, nil, errors.New("no state directory")
	}
	if _, err := os.Stat(file); err != nil {
		return 0, nil, err
	}
	recs, warn := dynamic.Load(file)
	byEco := map[string][]dynamic.Record{}
	for _, r := range recs {
		if !dynamic.Supported(r.Eco) {
			warn = append(warn, fmt.Sprintf("%s: ecosystem %q has no dynamic layer (record ignored)", r.Unit, r.Eco))
			continue
		}
		byEco[r.Eco] = append(byEco[r.Eco], r)
	}
	n := 0
	for eco, rs := range byEco {
		w, err := dynamic.Add(dynamic.StorePath(ix.stateDir, eco), rs)
		warn = append(warn, w...)
		if err != nil {
			return n, warn, err
		}
		n += len(rs)
	}
	return n, warn, nil
}

// DynamicStatus describes the record store of one ecosystem against HEAD.
type DynamicStatus struct {
	Eco string `json:"eco"`
	// Enabled: eco is in bgraph.toml [dynamic_layer] ecosystems (the configuration in effect, local file included): selections
	// narrow it by default, so missing or stale records cost narrowing.
	Enabled    bool   `json:"enabled"`
	Store      string `json:"store"`
	Records    int    `json:"records"`
	Units      int    `json:"units"`       // distinct units with a record
	TestUnits  int    `json:"test_units"`  // units of the ecosystem in the working tree
	CurrentEnv int    `json:"current_env"` // records made in the current environment
	Usable     int    `json:"usable"`      // usable at HEAD (complete, passed, current env and collector, deps equal at HEAD)
	// UsableUnknown: the records were not checked against HEAD (RepoStatus could not analyze HEAD or probe the environment in
	// time, see EnvError), so Usable and CurrentEnv are not counted: 0 does not mean the records are unusable.
	UsableUnknown bool           `json:"usable_unknown,omitempty"`
	Unusable      map[string]int `json:"unusable"` // why the current-environment records are not usable at HEAD
	Reasons       map[string]int `json:"reasons"`  // incomplete reasons over all records
	Env           string         `json:"env,omitempty"`
	EnvError      string         `json:"env_error,omitempty"`
	Warnings      []string       `json:"warnings,omitempty"`
}

// DynamicStatus reports the Python record store (see DynamicStatusOf).
func (ix *Index) DynamicStatus(ctx context.Context) (DynamicStatus, error) {
	return ix.DynamicStatusOf(ctx, python.Name)
}

// DynamicStatusOf reports the record store of ecosystem eco: records, how many are usable at HEAD, incomplete reasons.
func (ix *Index) DynamicStatusOf(ctx context.Context, eco string) (DynamicStatus, error) {
	return ix.dynamicStatusOf(ctx, eco, statusHint{})
}

// statusHint carries probe results the caller already has, so dynamicStatusOf does not run the toolchain again.
type statusHint struct {
	dotnetSDK []string // dotnetdyn.SDK output (no environment overrides)
}

func (ix *Index) dynamicStatusOf(ctx context.Context, eco string, hint statusHint) (DynamicStatus, error) {
	st := DynamicStatus{Eco: eco, Unusable: map[string]int{}, Reasons: map[string]int{}}
	if !dynamic.Supported(eco) {
		return st, fmt.Errorf("ecosystem %q has no dynamic layer", eco)
	}
	if ix.stateDir == "" {
		return st, errors.New("no state directory")
	}
	st.Store = dynamic.StorePath(ix.stateDir, eco)
	recs, warn := dynamic.Load(st.Store)
	st.Warnings = warn
	st.Records = len(recs)
	head, err := ix.repo.RevParse(ctx, "HEAD")
	if err != nil {
		return st, err
	}
	ht, err := ix.memo.commitTree(ctx, ix.repo, head)
	if err != nil {
		return st, err
	}
	an, err := ix.analyzeRev(ctx, head)
	if err != nil {
		return st, err
	}
	st.Enabled = an.Rules != nil && slices.Contains(an.Rules.Dynamic.Ecosystems, eco)
	for _, a := range an.Analyses {
		for _, u := range a.Tests {
			if u.Eco == eco && !u.Whole {
				st.TestUnits++
			}
		}
	}
	if len(recs) == 0 && st.TestUnits == 0 && !st.Enabled {
		// Nothing recorded, nothing to record, not enabled: the environment would not be reported, so do not probe for it
		// (`dynamic status` without --eco asks every ecosystem; a slow or hung toolchain must not cost it anything).
		return st, nil
	}
	// envOf returns the current environment of a record's unit: one per ecosystem, except PHP (one per project's vendor directory).
	var envOf func(unit string) string
	var collector string
	if eco == phpdyn.Eco {
		collector = phpdyn.CollectorID
		envs := map[string]string{}
		if _, probe, perr := ix.phpProbe(ctx, an.Rules); perr != nil {
			st.EnvError = perr.Error()
		} else {
			units, _ := phpRecordUnits(an)
			fp := ix.phpUnitEnvs(probe)
			for _, u := range units {
				if e, why := fp(u.BinDir); e != "" {
					envs[u.ID] = e
				} else if st.EnvError == "" {
					st.EnvError = u.ID + ": " + why
				}
			}
		}
		envOf = func(unit string) string { u, _, _ := strings.Cut(unit, "#"); return envs[u] }
	} else if eco == dartdyn.Eco {
		collector = dartdyn.CollectorID
		envs, envErr := ix.dartStatusEnvs(ctx, an, ht)
		st.EnvError = envErr
		envOf = func(unit string) string { return envs[unit] }
	} else if eco == elixirdyn.Eco {
		collector = elixirdyn.CollectorID
		envs, envErr := ix.elixirStatusEnvs(ctx, an, ht)
		st.EnvError = envErr
		envOf = func(unit string) string { return envs[unit] }
	} else {
		var env, c string
		var err error
		if eco == dotnetdyn.Eco && hint.dotnetSDK != nil {
			env, c = dotnetdyn.Fingerprint(hint.dotnetSDK, nil, ht), dotnetdyn.CollectorID // as dotnetEnv, without rerunning dotnet
		} else {
			env, c, err = ix.ecoEnv(ctx, eco, an.Rules, ht)
		}
		if err != nil {
			st.EnvError = err.Error()
		}
		st.Env, collector = env, c
		envOf = func(string) string { return env }
	}
	// Runner arguments (runnerargs.go) are part of each unit's environment.
	keys := ix.analysisKeys(an, eco)
	if len(keys) > 0 {
		plain := envOf
		envOf = func(unit string) string { return mixEnv(plain(unit), keys[unitOf(unit)]) }
	}
	units := map[string]bool{}
	for _, r := range recs {
		units[r.Unit] = true
		if !r.Complete {
			for _, why := range strings.Split(r.Incomplete, "; ") {
				st.Reasons[reasonKey(why)]++
			}
		}
		env := envOf(r.Unit)
		if env == "" || r.Env != env {
			continue
		}
		p := dynamic.Params{Eco: eco, Collector: collector, Env: env, BaseOID: func(p string) string {
			if !ht.Has(p) {
				return ""
			}
			return ht.Key(p)
		}}
		st.CurrentEnv++
		files := []string{r.Unit}
		switch {
		case eco == jvm.Name || eco == dotnetdyn.Eco:
			files = nil // class and class-list records: the class's file is among its dependencies, not named by the unit
		case eco == godyn.Eco || eco == rustdyn.Eco:
			files = nil // function-list and function records: the canary is checked when recording
		case eco == phpdyn.Eco:
			files = nil // file-list record
			if _, f, ok := strings.Cut(r.Unit, "#"); ok {
				files = []string{f}
			}
		}
		why := dynamic.Usable(r, files, p)
		if why == "" {
			st.Usable++
			continue
		}
		if strings.HasPrefix(why, "incomplete record: ") {
			why = "incomplete record"
		} else if strings.HasPrefix(why, "stale: ") {
			why = "stale (a dependency changed since)"
		}
		st.Unusable[why]++
	}
	st.Units = len(units)
	return st, nil
}

// SortedReasons returns the keys of a reason histogram, most frequent first (for printing).
func SortedReasons(m map[string]int) []string {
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

// recordEco runs the recorder of ecosystem e.
func (ix *Index) recordEco(ctx context.Context, e string, opt RecordOptions, rf *rules.File, an *analyzed, wt tree.Tree, head string,
	now time.Time, keep func(string) bool, sum *RecordSummary) ([]dynamic.Record, []string, error) {
	switch e {
	case python.Name:
		return ix.recordPython(ctx, opt, rf, an, wt, head, now, keep, sum)
	case node.Name:
		return ix.recordNode(ctx, opt, rf, an, wt, head, now, keep, sum)
	case jvm.Name:
		return ix.recordJVM(ctx, opt, rf, an, wt, head, now, keep, sum)
	case dotnetdyn.Eco:
		return ix.recordDotnet(ctx, opt, an, wt, head, now, keep, sum)
	case rbdyn.Eco:
		return ix.recordRuby(ctx, opt, rf, an, wt, head, now, keep, sum)
	case phpdyn.Eco:
		return ix.recordPHP(ctx, opt, rf, an, wt, head, now, keep, sum)
	case godyn.Eco:
		return ix.recordGo(ctx, opt, rf, an, wt, head, now, keep, sum)
	case rustdyn.Eco:
		return ix.recordRust(ctx, opt, rf, an, wt, head, now, keep, sum)
	case dartdyn.Eco:
		return ix.recordDart(ctx, opt, rf, an, wt, head, now, keep, sum)
	case elixirdyn.Eco:
		return ix.recordElixir(ctx, opt, rf, an, wt, head, now, keep, sum)
	}
	return nil, nil, nil
}

// argsRecorders are the ecosystems whose recorder applies runner arguments: to the build tool (runnerBuild: JVM, .NET) or to each
// unit's runner command (runnerArgs: Python, Node, Ruby, PHP). Go splits them itself (splitGoArgs). An ecosystem missing here
// records the runner environment only and skips units whose runner arguments are not neutral; every recorder applies them today.
var argsRecorders = map[string]bool{godyn.Eco: true, rustdyn.Eco: true, jvm.Name: true, dotnetdyn.Eco: true, python.Name: true, node.Name: true,
	rbdyn.Eco: true, phpdyn.Eco: true, dartdyn.Eco: true, elixirdyn.Eco: true}

// commandArgsRecorders are the ecosystems of argsRecorders that apply them to each unit's runner command rather than to a build.
var commandArgsRecorders = map[string]bool{python.Name: true, node.Name: true, rbdyn.Eco: true, phpdyn.Eco: true, dartdyn.Eco: true, elixirdyn.Eco: true}

// recordWithRunners records ecosystem e one group of units at a time, a group sharing the same runner arguments and environment
// (runnerargs.go): each group runs with them and its records carry them in their environment.
func (ix *Index) recordWithRunners(ctx context.Context, e string, opt RecordOptions, rf *rules.File, an *analyzed, wt tree.Tree,
	head string, now time.Time, keep func(string) bool, sum *RecordSummary) ([]dynamic.Record, []string, error) {
	setups := map[string]runnerSetup{} // unit ID -> setup (only units with a key)
	var keys []string
	for _, a := range an.Analyses {
		for _, u := range a.Tests {
			if u.Eco != e {
				continue
			}
			s := ix.runnerSetupOf(rf, u.Runner, u.Project)
			if s.key == "" {
				continue
			}
			s.args = relevantArgs(u.Runner, s.args)
			setups[u.ID] = s
			if !slices.Contains(keys, s.key) {
				keys = append(keys, s.key)
			}
		}
	}
	if len(keys) == 0 {
		return ix.recordEco(ctx, e, opt, rf, an, wt, head, now, keep, sum)
	}
	slices.Sort(keys)
	keyOf := func(id string) string { return setups[unitOf(id)].key }
	// Units without a key first, as before.
	recs, skipped, err := ix.recordEco(ctx, e, opt, rf, an, wt, head, now, func(id string) bool { return keyOf(id) == "" && keep(id) }, sum)
	if err != nil {
		return recs, skipped, err
	}
	for _, k := range keys {
		var s runnerSetup
		var members []string
		for id, us := range setups {
			if us.key == k {
				s = us
				members = append(members, id)
			}
		}
		slices.Sort(members)
		g := opt
		g.runnerKey, g.runnerEnv = k, s.env
		why := ""
		switch {
		case e == godyn.Eco:
			g.runnerBuild, g.runnerTest, why = splitGoArgs(s.args)
		case e == rustdyn.Eco:
			g.runnerBuild, g.runnerTest, why = splitCargoArgs(s.args)
		case commandArgsRecorders[e]:
			g.runnerArgs = s.args
		case argsRecorders[e]:
			g.runnerBuild = s.args
		case len(s.args) > 0:
			why = "runner arguments " + strings.Join(s.args, " ") + " are not applied by the " + e + " recorder"
		}
		if why != "" {
			for _, id := range members {
				if keep(id) {
					skipped = append(skipped, id+": "+why)
				}
			}
			continue
		}
		rs, sk, err := ix.recordEco(ctx, e, g, rf, an, wt, head, now, func(id string) bool { return keyOf(id) == k && keep(id) }, sum)
		if e == jvm.Name || e == dotnetdyn.Eco { // Python, Node, Ruby, PHP, Go, Rust and Dart mix the key themselves so Resume compares environments
			for i := range rs {
				rs[i].Env = mixEnv(rs[i].Env, k)
			}
		}
		recs, skipped = append(recs, rs...), append(skipped, sk...)
		if err != nil {
			return recs, skipped, err
		}
	}
	return recs, skipped, nil
}
