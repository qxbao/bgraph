package rustdyn

import (
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/glob"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

// mapper turns absolute paths (forward slashes) into repo-relative paths of tree t.
type mapper struct {
	root string // forward slashes, no trailing slash
	real string // root with symlinks resolved, when different
	t    tree.Tree
}

func newMapper(root string, t tree.Tree) *mapper {
	m := &mapper{root: strings.TrimSuffix(filepath.ToSlash(root), "/"), t: t}
	if ev, err := filepath.EvalSymlinks(root); err == nil {
		if r := strings.TrimSuffix(filepath.ToSlash(ev), "/"); r != m.root {
			m.real = r
		}
	}
	return m
}

func (m *mapper) rel(abs string) string {
	abs = repoRoots{root: m.root, real: m.real}.canon(abs) // a path through another spelling of the root
	for _, r := range []string{m.root, m.real} {
		if r == "" {
			continue
		}
		a := abs
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			r, a = strings.ToLower(r), strings.ToLower(a)
		}
		if strings.HasPrefix(a, r+"/") {
			return path.Clean(abs[len(r)+1:])
		}
	}
	return ""
}

func (m *mapper) tracked(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	if m.t.Has(p) {
		return p, true
	}
	if f := m.t.FoldLookup(p); len(f) == 1 {
		return f[0], true
	}
	return "", false
}

func underTargetDir(rel string) bool {
	return rel == "target" || strings.HasPrefix(rel, "target/") || strings.Contains(rel, "/target/")
}

// DataFiles returns the files a Cargo target's tests may read or depend on besides what its binary compiles: every tracked file
// under pkgDir (excluding target/), ancestor Cargo.toml/Cargo.lock/.cargo/config(.toml) up to the repo root, and the targets of
// edges that PlainEdge rejects (include!, include_str!, build scripts, directory patterns). A record depends on them so a change
// between recording and base makes it stale.
func DataFiles(t tree.Tree, pkgDir string, edges []model.Edge) []string {
	set := map[string]bool{}
	files := t.Files()
	for _, f := range files {
		if underTargetDir(f) {
			continue
		}
		if pkgDir == "." || strings.HasPrefix(f, pkgDir+"/") {
			set[f] = true
		}
	}
	// Ancestor workspace manifests, lockfiles and Cargo configs from pkgDir up to ".".
	d := pkgDir
	for {
		for _, name := range []string{"Cargo.toml", "Cargo.lock", ".cargo/config", ".cargo/config.toml"} {
			cand := name
			if d != "." {
				cand = d + "/" + name
			}
			if t.Has(cand) {
				set[cand] = true
			}
		}
		if d == "." || d == "" {
			break
		}
		d = path.Dir(d)
	}
	for _, e := range edges {
		if PlainEdge(e) {
			continue
		}
		if e.Kind != model.EdgePattern {
			if t.Has(e.To) {
				set[e.To] = true
			}
			continue
		}
		pat, err := glob.Compile(e.To)
		if err != nil {
			continue
		}
		for _, f := range files {
			if pat.Match(f) {
				set[f] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	slices.Sort(out)
	return out
}

// rsFilesIn returns the tracked .rs files directly in directory dir of t.
func rsFilesIn(t tree.Tree, dir string) []string {
	var out []string
	prefix := dir + "/"
	if dir == "." {
		prefix = ""
	}
	for _, f := range t.Files() {
		if rest, ok := strings.CutPrefix(f, prefix); ok && !strings.Contains(rest, "/") && strings.HasSuffix(f, ".rs") {
			out = append(out, f)
		}
	}
	return out
}

// TargetRsFiles returns every tracked .rs file recursively under pkgDir (excluding target/).
func TargetRsFiles(t tree.Tree, pkgDir string) []string {
	var out []string
	prefix := pkgDir + "/"
	if pkgDir == "." {
		prefix = ""
	}
	for _, f := range t.Files() {
		if !strings.HasSuffix(f, ".rs") || underTargetDir(f) {
			continue
		}
		if pkgDir == "." || strings.HasPrefix(f, prefix) {
			out = append(out, f)
		}
	}
	return out
}

// RecordOf turns the outcome of one Rust test function into its dynamic.Record.
func RecordOf(o Outcome, t tree.Tree, root, env, commit string, now time.Time, data []string) dynamic.Record {
	r := dynamic.Record{Eco: Eco, Unit: o.Unit, Collector: CollectorID, Commit: commit, Deps: map[string]string{}, Env: env,
		Complete: true, Recorded: now.UTC(), LineCov: map[string]string{}}
	var why []string
	switch {
	case o.TimedOut:
		why = append(why, "timeout")
	case o.Err != "":
		why = append(why, o.Err)
	case o.Ignored:
		why = append(why, "test ignored")
	case o.NoTests || !o.Ran:
		why = append(why, "the test function did not run")
	case o.Profraws == 0:
		why = append(why, "no profraw file (the test process crashed or did not write coverage)")
	}
	r.Pass = o.Exit == 0 && !o.TimedOut && o.Err == "" && o.Ran && !o.NoTests && !o.Ignored
	why = append(why, o.Incomplete...)
	for _, n := range o.Unmapped {
		why = append(why, "a covered file maps to no tracked repository file: "+n)
	}

	m := newMapper(root, t)
	compiled := map[string]bool{}
	if tg := o.Target; tg != nil {
		why = append(why, tg.Outside...)
		why = append(why, tg.Incomplete...)
		for _, a := range tg.Files {
			rel := m.rel(a)
			f, ok := m.tracked(rel)
			if !ok {
				if untrackedLock(rel) {
					continue
				}
				if rel == "" {
					rel = a
				}
				why = append(why, "compiles untracked repository file "+rel)
				continue
			}
			if k := t.Key(f); k != "" {
				r.Deps[f] = k
				compiled[f] = true
			} else {
				why = append(why, "cannot hash "+f)
			}
		}
		extra := slices.Clone(data)
		for _, a := range tg.Dirs {
			d := m.rel(a)
			if d == "" {
				if !within(a, slash(root)) {
					continue
				}
				d = "."
			}
			r.Dirs = append(r.Dirs, d)
			extra = append(extra, rsFilesIn(t, d)...)
		}
		for _, f := range extra {
			if compiled[f] {
				continue
			}
			if k := t.Key(f); k != "" {
				r.Deps[f] = k
				r.Reads = append(r.Reads, f)
			} else {
				why = append(why, "cannot hash "+f)
			}
		}
		slices.Sort(r.Dirs)
		r.Dirs = slices.Compact(r.Dirs)
		slices.Sort(r.Reads)
		r.Reads = slices.Compact(r.Reads)

		canaryRoot := false
		if tg.TargetRoot != "" {
			if f, ok := m.tracked(m.rel(tg.TargetRoot)); ok {
				_, canaryRoot = r.Deps[f]
			}
		}
		if !canaryRoot {
			why = append(why, "canary: target root file is not among the tracked dependencies")
		}
	} else {
		why = append(why, "no target")
	}

	// Map covered files into LineCov and inspect executed lines for process-spawning APIs.
	anyExecuted := false
	covPaths := make([]string, 0, len(o.Lines))
	for a := range o.Lines {
		covPaths = append(covPaths, a)
	}
	sort.Strings(covPaths)
	for _, a := range covPaths {
		ls := o.Lines[a]
		f, ok := m.tracked(m.rel(a))
		if !ok {
			why = append(why, "a covered file maps to no tracked repository file: "+a)
			continue
		}
		if !compiled[f] || path.Ext(f) != ".rs" {
			why = append(why, "a covered file is not among the compiled files: "+f)
			continue
		}
		r.LineCov[f] = ls.Format()
		if ls.HasExecuted() {
			anyExecuted = true
			if src, err := t.Read(f); err != nil {
				why = append(why, "cannot inspect executed file "+f+" for process spawns")
			} else if spawns, ok := SpawnCalls(src); !ok {
				why = append(why, "cannot inspect executed file "+f+" for process spawns")
			} else if len(spawns) > 0 {
				var lines []int
				for l := range spawns {
					if ls[l] {
						lines = append(lines, l)
					}
				}
				sort.Ints(lines)
				for _, l := range lines {
					why = append(why, fmt.Sprintf("executed process-spawning call (%s) at %s:%d", spawns[l], f, l))
				}
			}
		}
	}
	if o.Profraws > 0 && len(o.Incomplete) == 0 && !o.TimedOut && o.Err == "" && o.Ran && !o.Ignored && !anyExecuted {
		why = append(why, "canary: no executed line recorded in any compiled repository file")
	}
	if len(r.LineCov) == 0 {
		r.LineCov = nil
	}
	if len(why) > 0 {
		r.Complete = false
		r.Incomplete = strings.Join(dedupe(why), "; ")
	}
	return r
}

// ListRecordOf turns the build and `--list` output of one Cargo target into its test-list record: Classes are the listed test
// functions; Deps are every compiled repository file, every tracked .rs file under the package directory, and the target's data
// files.
func ListRecordOf(tg *Target, t tree.Tree, root, env, commit string, now time.Time, data []string) dynamic.Record {
	r := dynamic.Record{Eco: Eco, Unit: tg.Unit.ID, Collector: CollectorID, Commit: commit, Deps: map[string]string{}, Env: env,
		Complete: true, Pass: tg.Err == "", Recorded: now.UTC(), Classes: slices.Clone(tg.Names)}
	var why []string
	if tg.Err != "" {
		why = append(why, tg.Err)
	} else if len(tg.Names) == 0 {
		why = append(why, "no test function listed")
	}
	why = append(why, tg.Outside...)
	why = append(why, tg.Incomplete...)

	m := newMapper(root, t)
	for _, a := range tg.Files {
		rel := m.rel(a)
		f, ok := m.tracked(rel)
		if !ok {
			if untrackedLock(rel) {
				continue
			}
			if rel == "" {
				rel = a
			}
			why = append(why, "compiles untracked repository file "+rel)
			continue
		}
		if k := t.Key(f); k != "" {
			r.Deps[f] = k
		} else {
			why = append(why, "cannot hash "+f)
		}
	}
	for _, f := range TargetRsFiles(t, tg.Unit.Dir) {
		if k := t.Key(f); k != "" {
			r.Deps[f] = k
		} else {
			why = append(why, "cannot hash "+f)
		}
	}
	if len(r.Deps) == 0 {
		why = append(why, "no tracked Rust file in the package directory")
	}
	for _, f := range data {
		if k := t.Key(f); k != "" {
			r.Deps[f] = k
		} else {
			why = append(why, "cannot hash "+f)
		}
	}
	if len(why) > 0 {
		r.Complete = false
		r.Incomplete = strings.Join(dedupe(why), "; ")
	}
	return r
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// untrackedLock reports whether rel, a repository file the build depends on but git does not track, is a Cargo.lock: its
// content is part of the environment fingerprint (LockFiles), so a change makes the records unusable rather than stale.
func untrackedLock(rel string) bool { return rel != "" && path.Base(rel) == "Cargo.lock" }
