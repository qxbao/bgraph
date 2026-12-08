package bgraph

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/gitx"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

// memo keeps commit trees, durable binary analysis snapshots (.bgs), racy-safe working tree & ref
// freshness probes, and per-ecosystem content-digest working-tree analyses between calls on an open Index.
type memo struct {
	mu       sync.Mutex
	trees    map[string]*gitx.CommitTree // commit OID → tree
	oids     map[tree.Tree]string        // tree → commit OID
	analyses map[memoKey]*eco.Analysis
	files    map[memoKey]string // memoKey → disk snapshot path for active in-memory LRU retention
	dirty    bool               // at least one snapshot was written since the last prune
	dir      string             // durable analysis snapshot directory; empty → memory only

	// Racy-safe refs cache for DefaultBase and RevParse.
	defBaseProbe *gitx.FreshProbe
	defBase      string
	revProbe     *gitx.FreshProbe
	revs         map[string]string

	// Racy-safe working tree snapshot cache and per-ecosystem content-digest memoization.
	wtSnaps      map[string]*wtSnapshot // base OID → snapshot
	wtStructTree *gitx.WorkTree
	wtStructSig  [32]byte
	wtByPtr      map[memoKey]*eco.Analysis // O(1) hits for active cached WorkTree pointers
	wtByEco      map[string]*wtEcoEntry    // per-eco content-digest cache across WorkTree edits
	// noProbe (Options.OneShot): never capture working-tree freshness probes; each snapshot is taken afresh.
	noProbe bool
}

type memoKey struct {
	t     tree.Tree
	eco   string
	rules string // contents of bgraph.toml used for analysis (the [[generated]] rules change the result)
}

type wtSnapshot struct {
	base   string
	change gitx.Change
	wt     *gitx.WorkTree
	probe  *gitx.FreshProbe
}

type wtEcoEntry struct {
	ver       string
	rules     string
	structSig [32]byte
	readPaths []string // sorted unique paths whose content or key was read during Analyze/Scan
	readSig   [32]byte // SHA-256 of (path, mode, key) for every path in readPaths
	analysis  *eco.Analysis
}

const (
	memoMaxTrees   = 8
	memoMaxWTSnaps = 4
	memoMaxWTPtrs  = 64
	snapshotExt    = ".bgs"
	legacyExt      = ".gob"
)

func (m *memo) defaultBase(ctx context.Context, r *gitx.Repo) (string, error) {
	m.mu.Lock()
	probe := m.defBaseProbe
	cached := m.defBase
	m.mu.Unlock()
	if cached != "" && probe != nil && probe.Fresh(time.Now()) {
		return cached, nil
	}
	capturedAt := time.Now()
	for _, ref := range []string{"origin/HEAD", "origin/main", "main", "master"} {
		if _, err := r.RevParse(ctx, ref); err != nil {
			continue
		}
		if mb, err := r.MergeBase(ctx, "HEAD", ref); err == nil {
			newProbe := r.CaptureRefsProbe(capturedAt)
			m.mu.Lock()
			prevRevProbe := m.revProbe
			m.mu.Unlock()
			revFresh := prevRevProbe != nil && prevRevProbe.Fresh(time.Now())

			m.mu.Lock()
			if newProbe != nil {
				m.defBaseProbe = newProbe
				m.defBase = mb
				if m.revProbe == prevRevProbe && revFresh && len(m.revs) < 32 {
					if m.revs == nil {
						m.revs = map[string]string{}
					}
					m.revs[mb] = mb
				} else {
					m.revProbe = newProbe
					m.revs = map[string]string{mb: mb}
				}
			} else {
				m.defBaseProbe = nil
				m.defBase = ""
			}
			m.mu.Unlock()
			return mb, nil
		}
	}
	return "", errors.New("no default base found (origin/HEAD, origin/main, main, master); use --base")
}

func (m *memo) revParse(ctx context.Context, r *gitx.Repo, rev string) (string, error) {
	// Reflog expressions (@{...}) depend on .git/logs which is not watched by FreshProbe: always fail closed.
	if strings.Contains(rev, "@{") {
		return r.RevParse(ctx, rev)
	}
	m.mu.Lock()
	probe := m.revProbe
	oid, ok := m.revs[rev]
	m.mu.Unlock()
	if ok && probe != nil && probe.Fresh(time.Now()) {
		return oid, nil
	}
	capturedAt := time.Now()
	oid, err := r.RevParse(ctx, rev)
	if err != nil {
		return "", err
	}
	newProbe := r.CaptureRefsProbe(capturedAt)
	probeStillFresh := probe != nil && probe.Fresh(time.Now())
	m.mu.Lock()
	defer m.mu.Unlock()
	if newProbe == nil {
		m.revProbe = nil
		m.revs = nil
		return oid, nil
	}
	if m.revProbe == probe && probeStillFresh && len(m.revs) < 32 {
		if m.revs == nil {
			m.revs = map[string]string{}
		}
		m.revs[rev] = oid
		m.revs[oid] = oid
	} else {
		m.revProbe = newProbe
		m.revs = map[string]string{rev: oid, oid: oid}
	}
	return oid, nil
}

func (m *memo) snapshot(ctx context.Context, r *gitx.Repo, base string) (gitx.Change, *gitx.WorkTree, error) {
	return m.snapshotWithExcludes(ctx, r, base, nil)
}

func (m *memo) snapshotWithExcludes(ctx context.Context, r *gitx.Repo, base string, excludeGlobs []string) (gitx.Change, *gitx.WorkTree, error) {
	key := base
	if len(excludeGlobs) > 0 {
		key = base + "\x00" + strings.Join(excludeGlobs, "\x00")
	}
	m.mu.Lock()
	snap := m.wtSnaps[key]
	m.mu.Unlock()
	if snap != nil && snap.probe != nil && snap.probe.Fresh(time.Now()) {
		return snap.change, snap.wt, nil
	}
	capturedAt := time.Now()
	ch, wt, err := r.SnapshotWithExcludes(ctx, base, excludeGlobs)
	if err != nil {
		return gitx.Change{}, nil, err
	}
	var probe *gitx.FreshProbe
	if !m.noProbe {
		probe = r.CaptureWorkTreeProbe(wt, ch, capturedAt)
	}
	if probe == nil {
		m.mu.Lock()
		delete(m.wtSnaps, key)
		m.wtByPtr = nil
		m.mu.Unlock()
		return ch, wt, nil
	}

	// Check existing sibling probes outside m.mu so filesystem stats never block concurrent callers.
	m.mu.Lock()
	type snapProbe struct {
		key   string
		probe *gitx.FreshProbe
	}
	var existing []snapProbe
	for k, s := range m.wtSnaps {
		if k != key && s != nil {
			existing = append(existing, snapProbe{key: k, probe: s.probe})
		}
	}
	m.mu.Unlock()

	now := time.Now()
	var staleKeys []string
	for _, ep := range existing {
		if ep.probe == nil || !ep.probe.Fresh(now) {
			staleKeys = append(staleKeys, ep.key)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range staleKeys {
		delete(m.wtSnaps, k)
		m.wtByPtr = nil
	}
	if len(m.wtSnaps) >= memoMaxWTSnaps {
		m.wtSnaps = nil
		m.wtByPtr = nil
	}
	if m.wtSnaps == nil {
		m.wtSnaps = map[string]*wtSnapshot{}
	}
	m.wtSnaps[key] = &wtSnapshot{base: base, change: ch, wt: wt, probe: probe}
	return ch, wt, nil
}

// commitTree returns the memoized tree of commit oid. keep lists commit OIDs the caller is still using (the head of a
// selection while its base is fetched): when the memo is full they survive the eviction, so a tree handed out earlier keeps
// its OID (and with it its disk snapshots) and its analyses.
func (m *memo) commitTree(ctx context.Context, r *gitx.Repo, oid string, keep ...string) (*gitx.CommitTree, error) {
	m.mu.Lock()
	if t, ok := m.trees[oid]; ok {
		m.mu.Unlock()
		return t, nil
	}
	m.mu.Unlock()
	t, err := r.CommitTree(ctx, oid)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t0, ok := m.trees[oid]; ok { // fetched concurrently
		return t0, nil
	}
	if m.trees == nil {
		m.trees = map[string]*gitx.CommitTree{}
	}
	if len(m.trees) >= memoMaxTrees {
		m.evictExcept(keep)
	}
	m.trees[oid] = t
	if m.oids == nil {
		m.oids = map[tree.Tree]string{}
	}
	m.oids[t] = oid
	return t, nil
}

// evictExcept drops every tree (with its analyses) except the commits in keep (simple, deterministic). Call with m.mu held.
func (m *memo) evictExcept(keep []string) {
	kept := map[tree.Tree]bool{}
	trees := map[string]*gitx.CommitTree{}
	for _, k := range keep {
		if t, ok := m.trees[k]; ok {
			trees[k] = t
			kept[t] = true
		}
	}
	var oids map[tree.Tree]string
	var analyses map[memoKey]*eco.Analysis
	var files map[memoKey]string
	if len(kept) > 0 {
		oids = map[tree.Tree]string{}
		for t, o := range m.oids {
			if kept[t] {
				oids[t] = o
			}
		}
		analyses = map[memoKey]*eco.Analysis{}
		for k, a := range m.analyses {
			if kept[k.t] {
				analyses[k] = a
			}
		}
		files = map[memoKey]string{}
		for k, f := range m.files {
			if kept[k.t] {
				files[k] = f
			}
		}
	}
	m.trees, m.oids, m.analyses, m.files = trees, oids, analyses, files
}

// memoEco wraps an ecosystem: commit-tree analyses are cached in memory and on disk (.bgs),
// while working-tree analyses are memoized in memory by pointer and by per-ecosystem content digest.
type memoEco struct {
	eco.Ecosystem
	m     *memo
	rules string
}

func (e memoEco) Analyze(ctx context.Context, t tree.Tree, sc eco.Scanner) (*eco.Analysis, error) {
	if wt, ok := t.(*gitx.WorkTree); ok {
		return e.analyzeWorkTree(ctx, wt, sc)
	}
	if _, ok := t.(*gitx.CommitTree); !ok {
		return e.Ecosystem.Analyze(ctx, t, sc)
	}
	k := memoKey{t, e.Name(), e.rules}
	e.m.mu.Lock()
	if a, ok := e.m.analyses[k]; ok {
		e.m.mu.Unlock()
		return a, nil
	}
	oid := e.m.oids[t]
	e.m.mu.Unlock()
	file := e.m.snapshotPath(e.Name(), e.Version(), oid, e.rules)
	a := loadCached(file)
	wrote := false
	if a == nil {
		var err error
		a, err = e.Ecosystem.Analyze(ctx, t, sc)
		if err != nil {
			return nil, err
		}
		if isEmptyAnalysis(a) {
			wrote = saveEmptyMarker(file)
		} else {
			wrote = saveAnalysis(file, a)
		}
	}
	e.m.remember(k, a, file, wrote)
	return a, nil
}

// remember stores the analysis of k in memory; file is its snapshot (kept fresh by prune while the tree is memoized).
func (m *memo) remember(k memoKey, a *eco.Analysis, file string, wrote bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.analyses == nil {
		m.analyses = map[memoKey]*eco.Analysis{}
	}
	m.analyses[k] = a
	if file != "" && !isEmptyAnalysis(a) {
		if m.files == nil {
			m.files = map[memoKey]string{}
		}
		m.files[k] = file
	}
	if wrote {
		m.dirty = true
	}
}

func (e memoEco) analyzeWorkTree(ctx context.Context, wt *gitx.WorkTree, sc eco.Scanner) (*eco.Analysis, error) {
	ecoName := e.Name()
	ver := e.Version()
	if a, ok := e.m.workTreeCachedAnalysis(wt, ecoName, ver, e.rules); ok {
		return a, nil
	}
	tt := newTrackedTree(wt)
	a, err := e.Ecosystem.Analyze(ctx, tt, sc)
	if err != nil {
		return nil, err
	}
	if !tt.hadReadErr() {
		readPaths := tt.sortedReads()
		if readSig, ok := digestWorkTreePaths(wt, readPaths); ok {
			structSig := e.m.workTreeStructSig(wt)
			ent := &wtEcoEntry{
				ver:       ver,
				rules:     e.rules,
				structSig: structSig,
				readPaths: readPaths,
				readSig:   readSig,
				analysis:  a,
			}
			k := memoKey{wt, ecoName, e.rules}
			e.m.mu.Lock()
			if e.m.wtByEco == nil {
				e.m.wtByEco = map[string]*wtEcoEntry{}
			}
			e.m.wtByEco[ecoName] = ent
			if len(e.m.wtByPtr) >= memoMaxWTPtrs {
				e.m.wtByPtr = nil
			}
			if e.m.wtByPtr == nil {
				e.m.wtByPtr = map[memoKey]*eco.Analysis{}
			}
			e.m.wtByPtr[k] = a
			e.m.mu.Unlock()
		}
	}
	return a, nil
}

func (e memoEco) ClassifyChange(p string, base, head tree.Tree, a *eco.Analysis) ([]model.Widening, bool) {
	return e.Ecosystem.ClassifyChange(p, base, head, a)
}

func (e memoEco) NarrowChange(in eco.NarrowInput) eco.NarrowResult {
	n, ok := e.Ecosystem.(eco.Narrower)
	if !ok {
		return eco.NarrowResult{}
	}
	return n.NarrowChange(in)
}

func (m *memo) workTreeStructSig(wt *gitx.WorkTree) [32]byte {
	m.mu.Lock()
	if m.wtStructTree == wt {
		sig := m.wtStructSig
		m.mu.Unlock()
		return sig
	}
	m.mu.Unlock()
	sig := computeWorkTreeStructSig(wt)
	m.mu.Lock()
	m.wtStructTree = wt
	m.wtStructSig = sig
	m.mu.Unlock()
	return sig
}

func (m *memo) workTreeCachedAnalysis(wt *gitx.WorkTree, ecoName, ver, rulesKey string) (*eco.Analysis, bool) {
	k := memoKey{wt, ecoName, rulesKey}
	m.mu.Lock()
	if a, ok := m.wtByPtr[k]; ok {
		m.mu.Unlock()
		return a, true
	}
	ent := m.wtByEco[ecoName]
	m.mu.Unlock()
	if ent == nil || ent.ver != ver || ent.rules != rulesKey {
		return nil, false
	}
	if m.workTreeStructSig(wt) != ent.structSig {
		return nil, false
	}
	readSig, ok := digestWorkTreePaths(wt, ent.readPaths)
	if !ok || readSig != ent.readSig {
		return nil, false
	}
	m.mu.Lock()
	if len(m.wtByPtr) >= memoMaxWTPtrs {
		m.wtByPtr = nil
	}
	if m.wtByPtr == nil {
		m.wtByPtr = map[memoKey]*eco.Analysis{}
	}
	m.wtByPtr[k] = ent.analysis
	m.mu.Unlock()
	return ent.analysis, true
}

// cachedWorkTreeEcos returns the set of ecosystem names whose analysis of wt is already cached in memory
// (either for the exact reused WorkTree pointer or via an unchanged per-ecosystem content digest).
func (m *memo) cachedWorkTreeEcos(wt *gitx.WorkTree, ecos []eco.Ecosystem, rulesKey string) map[string]bool {
	cached := make(map[string]bool, len(ecos))
	for _, e := range ecos {
		if _, ok := m.workTreeCachedAnalysis(wt, e.Name(), e.Version(), rulesKey); ok {
			cached[e.Name()] = true
		}
	}
	return cached
}

// trackedTree records every path whose content or content key is inspected during a WorkTree analysis.
type trackedTree struct {
	wt      *gitx.WorkTree
	mu      sync.Mutex
	reads   map[string]struct{}
	readErr bool
}

var (
	_ tree.Tree   = (*trackedTree)(nil)
	_ tree.Linker = (*trackedTree)(nil)
)

func newTrackedTree(wt *gitx.WorkTree) *trackedTree {
	return &trackedTree{wt: wt, reads: make(map[string]struct{}, 32)}
}

func (t *trackedTree) record(p string) {
	t.mu.Lock()
	t.reads[p] = struct{}{}
	t.mu.Unlock()
}

func (t *trackedTree) Files() []string              { return t.wt.Files() }
func (t *trackedTree) Has(p string) bool            { return t.wt.Has(p) }
func (t *trackedTree) IsDir(p string) bool          { return t.wt.IsDir(p) }
func (t *trackedTree) FoldLookup(p string) []string { return t.wt.FoldLookup(p) }
func (t *trackedTree) Links() []tree.Link           { return t.wt.Links() }
func (t *trackedTree) Aliases() map[string]string   { return t.wt.Aliases() }

func (t *trackedTree) Read(p string) ([]byte, error) {
	t.record(p)
	b, err := t.wt.Read(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.mu.Lock()
		t.readErr = true
		t.mu.Unlock()
	}
	return b, err
}

func (t *trackedTree) Key(p string) string {
	t.record(p)
	return t.wt.Key(p)
}

func (t *trackedTree) hadReadErr() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.readErr
}

func (t *trackedTree) sortedReads() []string {
	t.mu.Lock()
	out := make([]string, 0, len(t.reads))
	for p := range t.reads {
		out = append(out, p)
	}
	t.mu.Unlock()
	slices.Sort(out)
	return out
}

func writeHashStr(h hash.Hash, lenBuf *[8]byte, s string) {
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(s)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(s))
}

func computeWorkTreeStructSig(wt *gitx.WorkTree) [32]byte {
	h := sha256.New()
	var lenBuf [8]byte
	entries := wt.Entries()
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(entries)))
	_, _ = h.Write(lenBuf[:])
	for _, p := range entries {
		writeHashStr(h, &lenBuf, p)
		writeHashStr(h, &lenBuf, wt.Mode(p))
	}
	links := tree.LinksOf(wt)
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(links)))
	_, _ = h.Write(lenBuf[:])
	for _, l := range links {
		writeHashStr(h, &lenBuf, l.Path)
		writeHashStr(h, &lenBuf, l.Target)
		writeHashStr(h, &lenBuf, l.Real)
		if l.Dir {
			_, _ = h.Write([]byte{1})
		} else {
			_, _ = h.Write([]byte{0})
		}
		writeHashStr(h, &lenBuf, l.Problem)
	}
	subs := wt.Submodules()
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(subs)))
	_, _ = h.Write(lenBuf[:])
	for _, s := range subs {
		writeHashStr(h, &lenBuf, s)
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func digestWorkTreePaths(wt *gitx.WorkTree, paths []string) ([32]byte, bool) {
	h := sha256.New()
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(paths)))
	_, _ = h.Write(lenBuf[:])
	for _, p := range paths {
		mode := wt.Mode(p)
		key := wt.Key(p)
		if wt.Has(p) && key == "" {
			return [32]byte{}, false
		}
		writeHashStr(h, &lenBuf, p)
		writeHashStr(h, &lenBuf, mode)
		writeHashStr(h, &lenBuf, key)
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, true
}

// snapshotPath: the analysis snapshot file for (ecosystem, version, scanner version, link semantics of trees, commit, bgraph.toml).
func (m *memo) snapshotPath(ecoName, ver, oid, rules string) string {
	if m.dir == "" || oid == "" {
		return ""
	}
	h := sha256.Sum256([]byte(ecoName + "|" + ver + "|" + scancache.ScannerVersion + "|" + tree.LinkSemantics + "|" + oid + "|" + rules))
	return filepath.Join(m.dir, "analysis", ecoName+"-"+hex.EncodeToString(h[:16])+snapshotExt)
}

// loadAnalysis loads a binary BGS1 snapshot via os.ReadFile (never mmap, avoiding Windows file-lock hazards);
// any error or checksum mismatch returns nil (fail-closed re-analyze). A snapshot is only a speedup, never the sole source of truth:
// the key covers every input of the analysis (immutable commit, rules, analyzer and scanner versions).
func loadAnalysis(file string) *eco.Analysis {
	if file == "" {
		return nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	a, err := decodeAnalysis(b)
	if err != nil {
		return nil
	}
	if a.Roles == nil {
		a.Roles = map[string]model.Role{}
	}
	now := time.Now()
	_ = os.Chtimes(file, now, now)
	return a
}

// emptyMarkerExt: an empty analysis is stored as a zero-byte <snapshot>.empty marker instead of a .gob, so a later process
// knows the ecosystem is cached for that commit (the prefetch can be skipped) without empty ecosystems filling the .gob cap.
const emptyMarkerExt = ".empty"

func emptyMarkerPath(file string) string {
	return strings.TrimSuffix(file, snapshotExt) + emptyMarkerExt
}

// loadCached loads a snapshot, or an empty analysis when the empty marker exists; nil → not cached (re-analyze).
func loadCached(file string) *eco.Analysis {
	if a := loadAnalysis(file); a != nil {
		return a
	}
	if file == "" {
		return nil
	}
	marker := emptyMarkerPath(file)
	if info, err := os.Stat(marker); err != nil || info.IsDir() {
		return nil
	}
	now := time.Now()
	_ = os.Chtimes(marker, now, now)
	return &eco.Analysis{Roles: map[string]model.Role{}}
}

// saveEmptyMarker records that the analysis behind file is empty; returns true when the marker was created.
func saveEmptyMarker(file string) bool {
	if file == "" {
		return false
	}
	marker := emptyMarkerPath(file)
	if os.MkdirAll(filepath.Dir(marker), 0o755) != nil {
		return false
	}
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return false
	}
	return f.Close() == nil
}

// isEmptyAnalysis reports whether an analysis carries no data; empty ecosystems return immediately on re-analysis,
// so they get a zero-byte marker instead of a .bgs file, which keeps unrelated ecosystems from filling the snapshot cap.
func isEmptyAnalysis(a *eco.Analysis) bool {
	return a == nil ||
		len(a.Projects) == 0 &&
			len(a.Roles) == 0 &&
			len(a.Edges) == 0 &&
			len(a.Unresolved) == 0 &&
			len(a.Tests) == 0 &&
			len(a.Warnings) == 0
}

// maxSnapshots caps durable .bgs files across all ecosystems (~20 full 11-ecosystem commits, or 220 single-ecosystem commits);
// maxSnapshotBytes caps their total size, so large monorepos keep fewer commits rather than an unbounded cache.
// maxEmptyMarkers caps the zero-byte empty-analysis markers. Pruning removes the least recently used first.
const (
	maxSnapshots     = 220
	maxSnapshotBytes = 512 << 20
	maxEmptyMarkers  = 2048
)

// staleTempAge: a tmp-*.bgs/.gob older than this is left over from an interrupted write (a live write lasts milliseconds).
const staleTempAge = time.Hour

// saveAnalysis writes a non-empty analysis in the binary BGS1 format to a temp file then renames
// (retrying on Windows when antivirus holds the handle); errors are ignored. Returns true when a snapshot file was written.
// Pruning is deferred to memo.prune once per Select/analyzeRev.
func saveAnalysis(file string, a *eco.Analysis) bool {
	if file == "" || isEmptyAnalysis(a) {
		return false
	}
	dir := filepath.Dir(file)
	if os.MkdirAll(dir, 0o755) != nil {
		return false
	}
	payload := encodeAnalysis(a)
	tmp, err := os.CreateTemp(dir, "tmp-*"+snapshotExt)
	if err != nil {
		return false
	}
	_, werr := tmp.Write(payload)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return false
	}
	for i := 0; i < 5; i++ {
		if err = os.Rename(tmp.Name(), file); err == nil {
			break
		}
		time.Sleep(time.Duration(20*(i+1)) * time.Millisecond)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return false
	}
	return true
}

// cachedEcos returns the set of ecosystem names whose analysis of ct is already cached in memory or on disk. A disk
// snapshot counts only once it has been loaded (it is kept in memory for the Analyze that follows): a truncated or
// outdated file, or one pruned meanwhile by another process, must not make the caller skip the prefetch.
func (m *memo) cachedEcos(ct *gitx.CommitTree, ecos []eco.Ecosystem, rulesKey string) map[string]bool {
	cached := make(map[string]bool, len(ecos))
	m.mu.Lock()
	oid := m.oids[ct]
	for _, e := range ecos {
		if _, ok := m.analyses[memoKey{ct, e.Name(), rulesKey}]; ok {
			cached[e.Name()] = true
		}
	}
	dir := m.dir
	m.mu.Unlock()
	if dir == "" || oid == "" || len(cached) == len(ecos) {
		return cached
	}
	for _, e := range ecos {
		if cached[e.Name()] {
			continue
		}
		file := m.snapshotPath(e.Name(), e.Version(), oid, rulesKey)
		if a := loadCached(file); a != nil {
			m.remember(memoKey{ct, e.Name(), rulesKey}, a, file, false)
			cached[e.Name()] = true
		}
	}
	return cached
}

// prune runs pruneSnapshots once after one or more new snapshots were written.
func (m *memo) prune() {
	m.mu.Lock()
	if !m.dirty || m.dir == "" {
		m.mu.Unlock()
		return
	}
	m.dirty = false
	dir := filepath.Join(m.dir, "analysis")
	active := make([]string, 0, len(m.files))
	for _, f := range m.files {
		active = append(active, f)
	}
	m.mu.Unlock()
	now := time.Now()
	for _, f := range active {
		_ = os.Chtimes(f, now, now)
	}
	pruneSnapshots(dir)
}

// pruneHook, when non-nil (tests only), is called whenever pruneSnapshots executes.
var pruneHook func(dir string)

// pruneSnapshots keeps the newest .bgs snapshots within maxSnapshots files and maxSnapshotBytes, the newest maxEmptyMarkers
// markers, removes legacy .gob snapshots, and removes stale temp files left by interrupted writes.
func pruneSnapshots(dir string) {
	if pruneHook != nil {
		pruneHook(dir)
	}
	pruneSnapshotsBounded(dir, maxSnapshots, maxSnapshotBytes, maxEmptyMarkers)
}

func pruneSnapshotsLimit(dir string, limit int) {
	pruneSnapshotsBounded(dir, limit, maxSnapshotBytes, maxEmptyMarkers)
}

// pruneSnapshotsBounded keeps the most recently used .gob snapshots while there are at most limit of them and their total
// size stays within maxBytes (the newest one is always kept), keeps the newest markerLimit empty markers, and removes
// tmp-*.gob files older than staleTempAge (younger ones may be another process's write in progress; they never count).
func pruneSnapshotsBounded(dir string, limit int, maxBytes int64, markerLimit int) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fi struct {
		name string
		t    time.Time
		size int64
	}
	var snaps, markers []fi
	now := time.Now()
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		name := e.Name()
		ext := filepath.Ext(name)
		switch {
		case strings.HasPrefix(name, "tmp-"):
			if (ext == snapshotExt || ext == legacyExt) && now.Sub(info.ModTime()) > staleTempAge {
				_ = os.Remove(filepath.Join(dir, name))
			}
		case ext == legacyExt:
			_ = os.Remove(filepath.Join(dir, name))
		case ext == snapshotExt:
			snaps = append(snaps, fi{name, info.ModTime(), info.Size()})
		case ext == emptyMarkerExt:
			markers = append(markers, fi{name, info.ModTime(), 0})
		}
	}
	newestFirst := func(fs []fi) {
		sort.Slice(fs, func(i, j int) bool { return fs[i].t.After(fs[j].t) })
	}
	newestFirst(snaps)
	var total int64
	for i, f := range snaps {
		total += f.size
		if i > 0 && (i >= limit || total > maxBytes) {
			os.Remove(filepath.Join(dir, f.name))
		}
	}
	if len(markers) > markerLimit {
		newestFirst(markers)
		for _, f := range markers[markerLimit:] {
			os.Remove(filepath.Join(dir, f.name))
		}
	}
}
