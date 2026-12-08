package evalkit

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/model"
)

// Lockfile replay (docs/evaluation.md, "Lockfile replay"): the oracle of lockfile narrowing (L1, docs/lockfiles.md). For each real
// commit C of the repository's history that changed a lockfile (P = its first parent), bgraph selects for P->C. A selection that
// already holds every test unit is safe whatever happened. Otherwise the dependencies are installed at P and at C and the installed
// trees compared: every package whose installed copy differs is poisoned (each of its source files raises on load) and the whole
// suite runs at C. A test file red under the poison and green without it loads changed dependency code, so it must be selected;
// a suite that cannot even start under the poison makes every test red.

// LockRepo is one repository of a lockfile replay manifest: a T2Repo (runner, suite arguments, virtual environment) plus the
// lockfiles whose commits are replayed. Toolchain["install"] is the install command, run in the checkout at every replayed
// commit (Node: with <dir>/tools/node_modules/.bin on PATH; Python: with VIRTUAL_ENV and UV_PROJECT_ENVIRONMENT set to the
// repository's virtual environment).
type LockRepo struct {
	T2Repo
	Lockfiles []string `json:"lockfiles"`      // git pathspecs of the lockfiles
	Commits   int      `json:"commits"`        // how many lockfile commits are replayed, newest first
	Scan      int      `json:"scan,omitempty"` // how many first-parent commits before R are searched (default 3000)
}

// LockManifest is the manifest of a lockfile replay.
type LockManifest struct {
	Version int        `json:"version"`
	Notes   string     `json:"notes,omitempty"`
	Repos   []LockRepo `json:"repos"`
}

// LoadLockManifest reads a lockfile replay manifest.
func LoadLockManifest(p string) (LockManifest, error) {
	var m LockManifest
	b, err := os.ReadFile(p)
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}

// LockConfig configures a lockfile replay run.
type LockConfig struct {
	Dir           string // root directory (checkouts, tools, state, virtual environments)
	Out           string
	Manifest      LockManifest
	Repos         []string
	RunTests      bool // run the oracle for selections that do not hold every unit (default: static selections only)
	Shard, Shards int  // commit i is replayed by shard i % Shards + 1
	Deadline      time.Time
	Log           func(format string, a ...any)
}

func (c *LockConfig) logf(f string, a ...any) {
	if c.Log != nil {
		c.Log(f, a...)
	}
}

// LockCase is one replayed lockfile commit.
type LockCase struct {
	Commit    string   `json:"commit"`
	Parent    string   `json:"parent"`
	Subject   string   `json:"subject,omitempty"`
	Lockfiles []string `json:"lockfiles,omitempty"` // lockfiles the commit changed
	Files     int      `json:"files"`               // files the commit changed
	Scope     string   `json:"scope,omitempty"`
	Selected  int      `json:"selected"`
	Units     int      `json:"units"`
	// Status: all (the selection holds every unit: safe) | static (not all, oracle not run) | none (nothing selected, oracle
	// not run) | unchanged (no installed package differs) | checked (oracle run) | error
	Status   string   `json:"status"`
	Changed  []string `json:"changed,omitempty"`  // installed packages that differ between P and C
	Poisoned int      `json:"poisoned,omitempty"` // source files poisoned
	Red      []string `json:"red,omitempty"`      // test files red under the poison, green without it
	Crashed  bool     `json:"crashed,omitempty"`  // the suite produced no report under the poison: every green test file is red
	Missed   []string `json:"missed,omitempty"`   // red test files outside the selection: violations
	Broken   []string `json:"broken,omitempty"`   // test files already red at C without the poison (excluded)
	Flaky    []string `json:"flaky,omitempty"`    // missed files that did not pass a second clean run (not counted)
	// Widenings are the selection's distinct tier:reason pairs; Graph the LockGraphCheck problems of the changed lockfiles.
	Widenings []string `json:"widenings,omitempty"`
	Graph     []string `json:"graph,omitempty"`
	Detail    string   `json:"detail,omitempty"`
	Ms        int64    `json:"ms"`
}

// LockRepoResult is the replay of one repository (one shard of it).
type LockRepoResult struct {
	Repo   LockRepo   `json:"repo"`
	Shard  int        `json:"shard,omitempty"`
	Shards int        `json:"shards,omitempty"`
	Found  int        `json:"found"` // lockfile commits found (all shards)
	Cases  []LockCase `json:"cases"`
	Error  string     `json:"error,omitempty"`
}

// LockResult is a lockfile replay.
type LockResult struct {
	RunTests bool             `json:"run_tests"`
	Repos    []LockRepoResult `json:"repos"`
}

// Violations counts the red test files outside the selection.
func (r LockResult) Violations() int {
	n := 0
	for _, rr := range r.Repos {
		for _, c := range rr.Cases {
			n += len(c.Missed)
		}
	}
	return n
}

// RunLock replays every selected repository.
func RunLock(ctx context.Context, cfg LockConfig) LockResult {
	res := LockResult{RunTests: cfg.RunTests}
	for _, r := range cfg.Manifest.Repos {
		if len(cfg.Repos) > 0 && !slices.Contains(cfg.Repos, r.Name) && !slices.Contains(cfg.Repos, r.Dir) {
			continue
		}
		res.Repos = append(res.Repos, r.replay(ctx, &cfg))
	}
	return res
}

type lockCommit struct{ sha, parent, subject string }

// lockCommits lists the first-parent commits before (and including) R whose diff against their first parent touches a lockfile.
func (r LockRepo) lockCommits(ctx context.Context, root string) ([]lockCommit, error) {
	scan := r.Scan
	if scan <= 0 {
		scan = 3000
	}
	args := append([]string{"log", "--first-parent", "--format=%H%x09%P%x09%s", fmt.Sprintf("-n%d", scan), r.R, "--"}, r.Lockfiles...)
	out, err := git(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	var cs []lockCommit
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) < 3 || f[1] == "" {
			continue // the root commit has no parent to compare with
		}
		cs = append(cs, lockCommit{sha: f[0], parent: strings.Fields(f[1])[0], subject: f[2]})
		if len(cs) == r.Commits {
			break
		}
	}
	return cs, nil
}

func (r LockRepo) replay(ctx context.Context, cfg *LockConfig) LockRepoResult {
	rr := LockRepoResult{Repo: r}
	if cfg.Shards > 1 {
		rr.Shard, rr.Shards = cfg.Shard, cfg.Shards
	}
	root := filepath.Join(cfg.Dir, r.Dir)
	cs, err := r.lockCommits(ctx, root)
	if err != nil {
		rr.Error = err.Error()
		return rr
	}
	rr.Found = len(cs)
	cfg.logf("%s: %d lockfile commits", r.Name, len(cs))
	ix, err := bgraph.Open(ctx, root, bgraph.Options{StateDir: filepath.Join(cfg.Dir, "state", r.Dir)})
	if err != nil {
		rr.Error = err.Error()
		return rr
	}
	defer ix.Close()
	defer func() {
		if head, err := git(context.Background(), root, "rev-parse", "HEAD"); err == nil && strings.TrimSpace(head) != r.R {
			r.checkout(context.Background(), root, r.R)
		}
	}()
	ad := lockAdapterFor(r, cfg)
	for i, c := range cs {
		if cfg.Shards > 1 && i%cfg.Shards != cfg.Shard-1 {
			continue
		}
		if ctx.Err() != nil || (!cfg.Deadline.IsZero() && time.Now().After(cfg.Deadline)) {
			break
		}
		lc := r.replayCommit(ctx, cfg, ix, root, ad, c)
		cfg.logf("%s: %.10s %s: %s, selected %d/%d %s", r.Name, c.sha, c.subject, lc.Status, lc.Selected, lc.Units, lc.Detail)
		rr.Cases = append(rr.Cases, lc)
	}
	return rr
}

func (r LockRepo) checkout(ctx context.Context, root, rev string) error {
	if _, err := git(ctx, root, "checkout", "-q", "--force", "--detach", rev); err != nil {
		return err
	}
	// Installed dependencies survive the switch (they are reinstalled against the commit's lockfile).
	_, err := git(ctx, root, "clean", "-ffdq", "-e", "node_modules", "-e", ".venv", "-e", ".yarn/cache", "-e", ".pnpm-store")
	return err
}

func (r LockRepo) replayCommit(ctx context.Context, cfg *LockConfig, ix *bgraph.Index, root string, ad lockAdapter, c lockCommit) (lc LockCase) {
	lc = LockCase{Commit: c.sha, Parent: c.parent, Subject: c.subject}
	t0 := time.Now()
	defer func() { lc.Ms = time.Since(t0).Milliseconds() }()
	if out, err := git(ctx, root, "diff", "--name-only", "--no-renames", c.parent, c.sha); err == nil {
		files := strings.Fields(out)
		lc.Files = len(files)
		for _, f := range files {
			if lockPathspecMatch(r.Lockfiles, f) {
				lc.Lockfiles = append(lc.Lockfiles, f)
			}
		}
	}
	sel, err := ix.Select(ctx, bgraph.Change{Base: c.parent, Head: c.sha})
	if err != nil {
		lc.Status, lc.Detail = "error", "select: "+err.Error()
		return lc
	}
	lc.Scope = string(sel.Scope)
	lc.Selected = len(sel.Tests)
	lc.Units = sel.IndexStats["units"]
	seen := map[string]bool{}
	for _, w := range sel.Widening {
		k := string(w.Tier) + ":" + w.Reason
		if !seen[k] {
			seen[k] = true
			lc.Widenings = append(lc.Widenings, k)
		}
	}
	sort.Strings(lc.Widenings)
	if LockGraphCheck != nil {
		for _, f := range lc.Lockfiles {
			if b, err := git(ctx, root, "cat-file", "blob", c.sha+":"+f); err == nil {
				if msg := LockGraphCheck(f, []byte(b)); msg != "" {
					lc.Graph = append(lc.Graph, f+": "+msg)
				}
			}
		}
	}
	if sel.Scope == model.TierFull || (lc.Units > 0 && lc.Selected >= lc.Units) {
		lc.Status = "all"
		return lc
	}
	if !cfg.RunTests || ad == nil {
		lc.Status = "static"
		if lc.Selected == 0 {
			lc.Status = "none" // a lockfile commit selecting nothing: review by hand without an oracle
		}
		if ad == nil {
			lc.Detail = "no oracle for this ecosystem (static check only)"
		}
		return lc
	}
	fail := func(stage string, err error) LockCase {
		lc.Status, lc.Detail = "error", stage+": "+err.Error()
		return lc
	}
	if err := r.checkout(ctx, root, c.parent); err != nil {
		return fail("checkout P", err)
	}
	if err := ad.install(ctx); err != nil {
		return fail("install at P", err)
	}
	before, err := ad.inventory()
	if err != nil {
		return fail("inventory at P", err)
	}
	if err := r.checkout(ctx, root, c.sha); err != nil {
		return fail("checkout C", err)
	}
	if err := ad.install(ctx); err != nil {
		return fail("install at C", err)
	}
	after, err := ad.inventory()
	if err != nil {
		return fail("inventory at C", err)
	}
	lc.Changed = after.changedSince(before)
	if len(lc.Changed) == 0 {
		lc.Status = "unchanged"
		return lc
	}
	clean, d, err := ad.suite(ctx, 0, nil)
	if err != nil {
		return fail("suite at C", err)
	}
	if clean.crashed || len(clean.files) == 0 {
		lc.Status, lc.Detail = "error", "the suite does not run at C without the poison: "+clean.detail
		return lc
	}
	restore, n, err := ad.poison(after, lc.Changed)
	lc.Poisoned = n
	if err != nil {
		restore()
		return fail("poison", err)
	}
	pois, _, err := ad.suite(ctx, 4*d+2*time.Minute, clean.files)
	restore()
	if err != nil {
		return fail("suite under the poison", err)
	}
	lc.Crashed = pois.crashed
	for f, st := range clean.files {
		switch {
		case st == "failed":
			lc.Broken = append(lc.Broken, f)
		case st != "passed":
		case pois.crashed || pois.files[f] == "failed" || pois.files[f] == "":
			lc.Red = append(lc.Red, f)
		}
	}
	sort.Strings(lc.Broken)
	sort.Strings(lc.Red)
	for _, f := range lc.Red {
		if !r.coversRed(sel, f) {
			lc.Missed = append(lc.Missed, f)
		}
	}
	if len(lc.Missed) > 0 {
		// A missed file must pass again without the poison, or it is flaky rather than a violation.
		again, _, err := ad.suite(ctx, 4*d+2*time.Minute, clean.files)
		if err != nil {
			return fail("second suite at C", err)
		}
		var keep []string
		for _, f := range lc.Missed {
			if !again.crashed && again.files[f] == "passed" {
				keep = append(keep, f)
			} else {
				lc.Flaky = append(lc.Flaky, f)
			}
		}
		lc.Missed = keep
	}
	lc.Status = "checked"
	if pois.crashed {
		lc.Detail = "the suite did not start under the poison: " + pois.detail
	}
	return lc
}

// lockPathspecMatch reports whether file matches one of the lockfile pathspecs (a plain path, or a `:(glob)` / shell glob).
func lockPathspecMatch(specs []string, file string) bool {
	for _, s := range specs {
		s = strings.TrimPrefix(s, ":(glob)")
		if s == file || path2Match(s, file) {
			return true
		}
	}
	return false
}

func path2Match(pattern, name string) bool {
	if strings.HasPrefix(pattern, "**/") {
		base := strings.TrimPrefix(pattern, "**/")
		if ok, _ := filepath.Match(base, filepath.Base(name)); ok {
			return true
		}
	}
	ok, _ := filepath.Match(pattern, name)
	return ok
}

// ---- adapters ----

// lockInventory maps an installed package name to the identities of its installed copies (version and a digest of its metadata).
type lockInventory struct {
	ids  map[string][]string
	dirs map[string][]string // name -> installed directories (Node) or source files (Python)
}

func (a lockInventory) add(name, id, dir string) {
	a.ids[name] = append(a.ids[name], id)
	a.dirs[name] = append(a.dirs[name], dir)
}

// changedSince lists the packages whose installed copies differ from before (added, removed or changed copies).
func (a lockInventory) changedSince(before lockInventory) []string {
	var out []string
	key := func(ids []string) string {
		s := slices.Clone(ids)
		sort.Strings(s)
		return strings.Join(s, "\x00")
	}
	for name, ids := range a.ids {
		if key(ids) != key(before.ids[name]) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

type lockRun struct {
	files   map[string]string // test file -> passed | failed | skipped
	crashed bool              // no report: the suite did not start
	detail  string
}

type lockAdapter interface {
	install(ctx context.Context) error
	inventory() (lockInventory, error)
	// poison makes every source file of the named packages raise when loaded; restore puts the files back.
	poison(inv lockInventory, names []string) (restore func(), files int, err error)
	// suite runs the whole suite (timeout 0: a generous default). known is the clean run's files (nil for the clean run).
	suite(ctx context.Context, timeout time.Duration, known map[string]string) (lockRun, time.Duration, error)
}

func lockAdapterFor(r LockRepo, cfg *LockConfig) lockAdapter {
	t2 := &T2Config{Dir: cfg.Dir, Out: cfg.Out, Log: cfg.Log}
	root := filepath.Join(cfg.Dir, r.Dir)
	switch r.Eco {
	case "python":
		return &pyLock{r: r, cfg: t2, root: root}
	case "":
		return &nodeLock{r: r, cfg: t2, root: root}
	}
	return nil // static check only (selections, widenings, LockGraphCheck)
}

// LockGraphCheck, when set, checks a lockfile blob a replayed commit changed (path relative to the repository) and returns a
// problem ("" when none): e.g. packages no project reaches, so that a change to them would select nothing. Parse errors are
// reported too (bgraph falls back to L0 on them, which the selection shows).
var LockGraphCheck func(path string, data []byte) string

func runInstall(ctx context.Context, root string, env []string, cmd string) error {
	if cmd == "" {
		return errors.New("the manifest gives no toolchain.install command")
	}
	sh := "bash"
	if runtime.GOOS == "windows" {
		sh = "bash.exe"
	}
	_, tail, to, err := runProc(ctx, root, env, 45*time.Minute, sh, "-euo", "pipefail", "-c", cmd)
	if to {
		return fmt.Errorf("install timed out: %s", tail)
	}
	if err != nil {
		return fmt.Errorf("%v: %s", err, tail)
	}
	return nil
}

// poisonFiles prepends line(file) to every file and returns a function restoring them.
func poisonFiles(files []string, line func(src []byte) []byte) (func(), int, error) {
	orig := map[string][]byte{}
	restore := func() {
		for f, b := range orig {
			os.WriteFile(f, b, 0o644)
		}
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return restore, len(orig), err
		}
		orig[f] = b
		if err := os.WriteFile(f, line(b), 0o644); err != nil {
			return restore, len(orig), err
		}
	}
	return restore, len(orig), nil
}

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// --- Node ---

type nodeLock struct {
	r    LockRepo
	cfg  *T2Config
	root string
}

func (n *nodeLock) install(ctx context.Context) error {
	tools := filepath.Join(n.cfg.Dir, "tools", "node_modules", ".bin")
	return runInstall(ctx, n.root, []string{"PATH=" + tools + string(os.PathListSeparator) + os.Getenv("PATH"), "CI=1"}, n.r.Toolchain["install"])
}

// inventory walks every node_modules directory of the checkout (workspace members' too, and pnpm's .pnpm store). Symbolic links
// (workspace packages, pnpm's links into its store) are not followed: what they point to is either repository code or reached
// through the store.
func (n *nodeLock) inventory() (lockInventory, error) {
	inv := lockInventory{ids: map[string][]string{}, dirs: map[string][]string{}}
	var walkNM func(nm string)
	addPkg := func(dir string) {
		b, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err != nil {
			return
		}
		var pj struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}
		if json.Unmarshal(b, &pj) != nil || pj.Name == "" {
			return
		}
		inv.add(pj.Name, pj.Version+"#"+digest(b), dir)
		walkNM(filepath.Join(dir, "node_modules"))
	}
	walkNM = func(nm string) {
		ents, err := os.ReadDir(nm)
		if err != nil {
			return
		}
		for _, e := range ents {
			if !e.IsDir() { // symbolic links are not directories here
				continue
			}
			p := filepath.Join(nm, e.Name())
			switch {
			case e.Name() == ".pnpm":
				stores, _ := os.ReadDir(p)
				for _, s := range stores {
					if s.IsDir() {
						walkNM(filepath.Join(p, s.Name(), "node_modules"))
					}
				}
			case strings.HasPrefix(e.Name(), "."):
			case strings.HasPrefix(e.Name(), "@"):
				scoped, _ := os.ReadDir(p)
				for _, s := range scoped {
					if s.IsDir() {
						addPkg(filepath.Join(p, s.Name()))
					}
				}
			default:
				addPkg(p)
			}
		}
	}
	err := filepath.WalkDir(n.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		switch d.Name() {
		case ".git":
			return filepath.SkipDir
		case "node_modules":
			walkNM(p)
			return filepath.SkipDir
		}
		return nil
	})
	return inv, err
}

func (n *nodeLock) poison(inv lockInventory, names []string) (func(), int, error) {
	var files []string
	for _, name := range names {
		for _, dir := range inv.dirs[name] {
			filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() {
					if p != dir && d.Name() == "node_modules" {
						return filepath.SkipDir
					}
					return nil
				}
				switch filepath.Ext(p) {
				case ".js", ".cjs", ".mjs":
					if d.Type().IsRegular() {
						files = append(files, p)
					}
				}
				return nil
			})
		}
	}
	clearNodeCaches(n.root)
	restore, k, err := poisonFiles(files, func(src []byte) []byte {
		line := []byte("throw new Error(\"bgraph-eval: poisoned dependency\");\n")
		if strings.HasPrefix(string(src), "#!") { // keep the shebang first
			i := strings.IndexByte(string(src), '\n')
			if i < 0 {
				return append(append(slices.Clone(src), '\n'), line...)
			}
			return append(append(slices.Clone(src[:i+1]), line...), src[i+1:]...)
		}
		return append(line, src...)
	})
	return func() { restore(); clearNodeCaches(n.root) }, k, err
}

// clearNodeCaches drops the runners' caches of transformed or pre-bundled dependencies (Vite's optimizer, Vitest's results).
func clearNodeCaches(root string) {
	for _, d := range []string{".vite", ".vitest", ".cache"} {
		os.RemoveAll(filepath.Join(root, "node_modules", d))
	}
}

func (n *nodeLock) suite(ctx context.Context, timeout time.Duration, known map[string]string) (lockRun, time.Duration, error) {
	if timeout == 0 {
		timeout = 60 * time.Minute
	}
	res, _, d, to, msg, err := n.r.runSuite(ctx, n.root, filepath.Join(n.cfg.Dir, "tmp", n.r.Dir), timeout, nil)
	if err != nil {
		return lockRun{}, d, err
	}
	if to {
		return lockRun{crashed: known != nil, detail: msg}, d, nil
	}
	if res == nil {
		return lockRun{crashed: true, detail: msg}, d, nil
	}
	return lockRun{files: res}, d, nil
}

// --- Python ---

type pyLock struct {
	r    LockRepo
	cfg  *T2Config
	root string
}

func (p *pyLock) venv() string { return filepath.Join(p.cfg.Dir, p.r.Venv) }

func (p *pyLock) install(ctx context.Context) error {
	bin := filepath.Join(p.venv(), "bin")
	if runtime.GOOS == "windows" {
		bin = filepath.Join(p.venv(), "Scripts")
	}
	env := []string{"VIRTUAL_ENV=" + p.venv(), "UV_PROJECT_ENVIRONMENT=" + p.venv(), "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	return runInstall(ctx, p.root, env, p.r.Toolchain["install"])
}

// sitePackages finds the virtual environment's site-packages directory.
func (p *pyLock) sitePackages() (string, error) {
	if runtime.GOOS == "windows" {
		return filepath.Join(p.venv(), "Lib", "site-packages"), nil
	}
	m, _ := filepath.Glob(filepath.Join(p.venv(), "lib", "python*", "site-packages"))
	if len(m) != 1 {
		return "", fmt.Errorf("site-packages of %s: found %d", p.venv(), len(m))
	}
	return m[0], nil
}

// inventory reads every installed distribution (*.dist-info) of the virtual environment except editable installs (repository
// code). A distribution's identity is its version and a digest of its RECORD; its poisonable files are the .py files RECORD lists
// inside site-packages.
func (p *pyLock) inventory() (lockInventory, error) {
	inv := lockInventory{ids: map[string][]string{}, dirs: map[string][]string{}}
	sp, err := p.sitePackages()
	if err != nil {
		return inv, err
	}
	infos, _ := filepath.Glob(filepath.Join(sp, "*.dist-info"))
	for _, info := range infos {
		if du, err := os.ReadFile(filepath.Join(info, "direct_url.json")); err == nil && strings.Contains(string(du), `"editable": true`) {
			continue
		}
		meta, err := os.ReadFile(filepath.Join(info, "METADATA"))
		if err != nil {
			continue
		}
		name, version := "", ""
		sc := bufio.NewScanner(strings.NewReader(string(meta)))
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Name: "); ok {
				name = normalizePyName(v)
			} else if v, ok := strings.CutPrefix(line, "Version: "); ok {
				version = v
			}
		}
		if name == "" {
			continue
		}
		record, _ := os.ReadFile(filepath.Join(info, "RECORD"))
		inv.ids[name] = append(inv.ids[name], version+"#"+digest(record))
		for _, line := range strings.Split(string(record), "\n") {
			f, _, _ := strings.Cut(line, ",")
			if strings.HasSuffix(f, ".py") && !strings.HasPrefix(f, "../") && !strings.Contains(f, ".dist-info/") {
				inv.dirs[name] = append(inv.dirs[name], filepath.Join(sp, filepath.FromSlash(f)))
			}
		}
	}
	return inv, nil
}

func normalizePyName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.NewReplacer("_", "-", ".", "-").Replace(s)
}

func (p *pyLock) poison(inv lockInventory, names []string) (func(), int, error) {
	var files []string
	for _, name := range names {
		files = append(files, inv.dirs[name]...)
	}
	return poisonFiles(files, func(src []byte) []byte {
		// RuntimeError, not ImportError: `try: import x / except ImportError` must not hide the poison.
		return append([]byte("raise RuntimeError(\"bgraph-eval: poisoned dependency\")\n"), src...)
	})
}

func (p *pyLock) suite(ctx context.Context, timeout time.Duration, known map[string]string) (lockRun, time.Duration, error) {
	if timeout == 0 {
		timeout = 60 * time.Minute
	}
	var k map[string]bool
	if known != nil {
		k = map[string]bool{}
		for f := range known {
			k[f] = true
		}
	}
	run, d, to, err := p.r.pySuite(ctx, p.cfg, p.root, timeout, nil, k)
	if err != nil {
		return lockRun{}, d, err
	}
	if to {
		return lockRun{crashed: known != nil, detail: "timed out"}, d, nil
	}
	return lockRun{files: run.Files, crashed: run.Session, detail: run.Detail}, d, nil
}
