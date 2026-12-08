// Package scancache scans imports with a cache keyed by content (docs/architecture.md, "Index and caches": the cache unit does not depend on the commit).
//
// Cache keeps an in-memory map and, if opened with Open, a durable SQLite store (<dir>/scan.sqlite) so later runs need not
// re-read unchanged files. The store is only an accelerator: any store error (lock, corruption, full disk) degrades to memory-only with a warning and
// never breaks a selection.
package scancache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/qxbao/bgraph/internal/model"
	cppscan "github.com/qxbao/bgraph/internal/scan/cpp"
	dartscan "github.com/qxbao/bgraph/internal/scan/dart"
	exscan "github.com/qxbao/bgraph/internal/scan/elixir"
	goscan "github.com/qxbao/bgraph/internal/scan/golang"
	jsscan "github.com/qxbao/bgraph/internal/scan/js"
	jvmscan "github.com/qxbao/bgraph/internal/scan/jvm"
	phpscan "github.com/qxbao/bgraph/internal/scan/php"
	pyscan "github.com/qxbao/bgraph/internal/scan/python"
	rbscan "github.com/qxbao/bgraph/internal/scan/ruby"
	rsscan "github.com/qxbao/bgraph/internal/scan/rust"
	sfcscan "github.com/qxbao/bgraph/internal/scan/sfc"
	swiftscan "github.com/qxbao/bgraph/internal/scan/swift"
	zigscan "github.com/qxbao/bgraph/internal/scan/zig"
	"github.com/qxbao/bgraph/internal/tree"
)

// ScannerVersion: bump this string whenever scanner behavior changes (lexer, import recognition rules) to invalidate the durable cache.
const ScannerVersion = "js-2+sfc-1+rs-3+py-2+go-4+php-5+rb-9+swift-6+cpp-3+dart-4+zig-2+ex-2+jvm-3"

// Cache is a caching eco.Scanner, safe for concurrent use.
type Cache struct {
	mu       sync.Mutex
	m        map[string]model.ScanResult
	dirty    map[string]struct{} // keys in m not yet written to the store
	touched  map[string]struct{} // keys read from the store whose row was last used before today (Flush marks them used)
	db       *sql.DB             // nil: memory-only
	get      *sql.Stmt
	getBatch *sql.Stmt
	getLink  *sql.Stmt
	links    map[string]string   // blob OID of a symbolic link → its target (see LinkTarget)
	newLinks map[string]struct{} // links not yet written to the store
	warnings []string
	getCalls int // single-key store queries run by lookup (tests)
	Hits     int
	Misses   int
}

// New creates an empty, memory-only cache.
func New() *Cache {
	return &Cache{m: map[string]model.ScanResult{}, dirty: map[string]struct{}{}, touched: map[string]struct{}{}, links: map[string]string{}, newLinks: map[string]struct{}{}}
}

// LinkTarget returns the target stored in the symbolic-link blob oid, if known (gitx.LinkCache). Blobs are content-addressed,
// so an entry never goes stale and does not depend on the scanner version.
func (c *Cache) LinkTarget(oid string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.links[oid]; ok {
		return t, true
	}
	if c.getLink == nil {
		return "", false
	}
	var t string
	if err := c.getLink.QueryRow(oid).Scan(&t); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			c.disableDB(err)
		}
		return "", false
	}
	c.links[oid] = t
	return t, true
}

// PutLinkTarget remembers the target of the symbolic-link blob oid; Flush writes it to the store.
func (c *Cache) PutLinkTarget(oid, target string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.links[oid]; ok {
		return
	}
	c.links[oid] = target
	c.newLinks[oid] = struct{}{}
}

// ErrStateInRepo: the state directory lies inside the repository. Its files (scan.sqlite, analysis/, dynamic/) would be
// untracked changes of the working tree bgraph diffs, and `bgraph record` would refuse the dirty tree.
var ErrStateInRepo = errors.New("the state directory is inside the repository")

// CheckOutsideRepo returns an error wrapping ErrStateInRepo when dir is repoRoot or lies under it (symbolic links
// resolved where the paths exist; case-insensitive where the OS is).
func CheckOutsideRepo(dir, repoRoot string) error {
	d, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	r, err := filepath.Abs(repoRoot)
	if err != nil {
		return err
	}
	for _, dd := range realForms(d) {
		for _, rr := range realForms(r) {
			if rel, err := filepath.Rel(rr, dd); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("%w: %s is in %s; use a directory outside it", ErrStateInRepo, d, r)
			}
		}
	}
	return nil
}

// realForms returns p and, when it differs, p with symbolic links resolved in its longest existing prefix.
func realForms(p string) []string {
	out := []string{p}
	rest := ""
	for cur := p; ; {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			if r := filepath.Join(real, rest); r != p {
				out = append(out, r)
			}
			return out
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return out
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// DefaultDir returns the repo's cache directory: $BGRAPH_CACHE_DIR/<first 16 hex of sha256(canonical repo key)> when
// BGRAPH_CACHE_DIR is set, else os.UserCacheDir()/bgraph/<first 16 hex of sha256(canonical repo key)>.
// Linked git worktrees resolve to their shared git-common-dir so all worktrees reuse the same content-addressed
// scan.sqlite and commit snapshots without spawning a git subprocess.
// A BGRAPH_CACHE_DIR inside the repo is an error (ErrStateInRepo). The user cache directory is not checked: a repository
// may hold the home directory (dotfiles), and the cache there is expected to be ignored.
func DefaultDir(repoRoot string) (string, error) {
	abs, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", err
	}
	var base string
	if env := strings.TrimSpace(os.Getenv("BGRAPH_CACHE_DIR")); env != "" {
		base, err = filepath.Abs(env)
		if err != nil {
			return "", err
		}
		if err := CheckOutsideRepo(base, abs); err != nil {
			return "", fmt.Errorf("BGRAPH_CACHE_DIR: %w", err)
		}
	} else {
		u, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(u, "bgraph")
	}
	key := cacheRootKey(abs)
	h := sha256.Sum256([]byte(key))
	dir := filepath.Join(base, hex.EncodeToString(h[:])[:16])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// cacheRootKey maps repoRoot to a canonical identity key so a main checkout and all of its
// linked git worktrees hash to the same cache directory.
func cacheRootKey(absRoot string) string {
	if common := gitCommonDir(absRoot); common != "" {
		if real, err := filepath.EvalSymlinks(common); err == nil {
			common = real
		}
		common = filepath.Clean(common)
		if filepath.Base(common) == ".git" {
			return filepath.Dir(common)
		}
		return common
	}
	if real, err := filepath.EvalSymlinks(absRoot); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(absRoot)
}

// gitCommonDir resolves the shared Git common directory purely in Go by inspecting .git and
// (for linked worktrees) the commondir file. Returns "" if absRoot is not a Git checkout or
// its metadata is missing or malformed.
func gitCommonDir(absRoot string) string {
	dotGit := filepath.Join(absRoot, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return dotGit
	}
	if !info.Mode().IsRegular() || info.Size() > 64*1024 {
		return ""
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	line := firstLineTrimmed(string(raw))
	rest, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return ""
	}
	gitDir := filepath.FromSlash(strings.TrimSpace(rest))
	if gitDir == "" {
		return ""
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(absRoot, gitDir)
	}
	gitDir = filepath.Clean(gitDir)
	if st, err := os.Stat(gitDir); err != nil || !st.IsDir() {
		return ""
	}
	commonFile := filepath.Join(gitDir, "commondir")
	if cinfo, err := os.Stat(commonFile); err == nil && cinfo.Mode().IsRegular() && cinfo.Size() <= 64*1024 {
		if craw, err := os.ReadFile(commonFile); err == nil {
			if cl := firstLineTrimmed(string(craw)); cl != "" {
				common := filepath.FromSlash(cl)
				if !filepath.IsAbs(common) {
					common = filepath.Join(gitDir, common)
				}
				common = filepath.Clean(common)
				if st, err := os.Stat(common); err == nil && st.IsDir() {
					return common
				}
			}
		}
	}
	return gitDir
}

func firstLineTrimmed(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// Warnings returns a copy of the warnings about the durable store (degraded to memory, corrupt DB renamed, ...).
func (c *Cache) Warnings() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.warnings...)
}

// Warn records a non-fatal warning about the durable store (safe for concurrent use).
func (c *Cache) Warn(format string, a ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.warn(format, a...)
}

// warn records a warning; call while holding c.mu (or before c is shared).
func (c *Cache) warn(format string, a ...any) {
	c.warnings = append(c.warnings, fmt.Sprintf(format, a...))
}

// lang picks the scanner by file extension.
func lang(p string) string {
	// .inc is both a PHP and a C/C++ include extension; Scan picks by content.
	if strings.EqualFold(path.Ext(p), ".inc") {
		return "inc"
	}
	if cppscan.Native(p) {
		return "cpp"
	}
	if phpscan.Source(p) {
		return "php"
	}
	switch path.Ext(p) {
	case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts":
		return "js"
	case ".vue", ".svelte", ".astro", ".mdx":
		return "sfc"
	case ".rs":
		return "rs"
	case ".py":
		return "py"
	case ".go":
		return "go"
	case ".swift":
		return "swift"
	case ".dart":
		return "dart"
	case ".scala", ".sc":
		return "scala"
	case ".groovy":
		return "groovy"
	case ".java", ".kt":
		if jvmscan.IsTestSourcePath(p) {
			return "jvm_lit"
		}
	case ".ex", ".exs":
		return "elixir"
	case ".zig":
		return "zig"
	case ".rb", ".rake", ".ru", ".gemspec":
		return "rb"
	}
	switch path.Base(p) {
	case "Gemfile", "Rakefile", "rakefile":
		return "rb"
	}
	return ""
}

// NeedsPrefetch reports whether file p has a scanner whose owning ecosystem is not yet in cachedEcos.
// Callers use it to skip prefetching commit-tree files whose ecosystem analysis is already cached.
func NeedsPrefetch(p string, cachedEcos map[string]bool) bool {
	switch lang(p) {
	case "":
		return false
	case "js", "sfc":
		return !cachedEcos["node"]
	case "rs":
		return !cachedEcos["rust"]
	case "py":
		return !cachedEcos["python"]
	case "go":
		return !cachedEcos["go"]
	case "rb":
		return !cachedEcos["ruby"]
	case "php":
		return !cachedEcos["php"]
	case "cpp":
		return !cachedEcos["cpp"]
	case "swift":
		return !cachedEcos["swift"]
	case "dart":
		return !cachedEcos["dart"]
	case "zig":
		return !cachedEcos["zig"]
	case "elixir":
		return !cachedEcos["elixir"]
	case "scala", "groovy", "jvm_lit":
		return !cachedEcos["jvm"]
	case "inc":
		return !cachedEcos["php"] || !cachedEcos["cpp"]
	default:
		return true
	}
}

// phpInclude reports whether an .inc file holds PHP code: PHP is only parsed
// inside an open tag, so a file without one has no PHP references.
func phpInclude(b []byte) bool {
	return bytes.Contains(bytes.ToLower(b), []byte("<?php")) || bytes.Contains(b, []byte("<?="))
}

// cacheKey: the key combines scanner version, language, file extension (the extension changes how lexing works: JSX in .tsx/.ts),
// path-dependent scanner mode (Go _test.go files extract fixture/path literals), and the content key.
func cacheKey(l, p, key string) string {
	ext := strings.ToLower(path.Ext(p))
	if l == "go" && goscan.IsTest(p) {
		return ScannerVersion + ":" + l + ":" + ext + ":test:" + key
	}
	return ScannerVersion + ":" + l + ":" + ext + ":" + key
}

// lookup searches memory, then (if store) the durable store. Does not touch Hits/Misses.
func (c *Cache) lookup(ck string, store bool) (model.ScanResult, bool) {
	c.mu.Lock()
	if r, ok := c.m[ck]; ok {
		c.mu.Unlock()
		return r, true
	}
	stmt := c.get
	if !store {
		stmt = nil
	}
	if stmt != nil {
		c.getCalls++
	}
	c.mu.Unlock()
	if stmt == nil {
		return model.ScanResult{}, false
	}
	var blob []byte
	var used int64
	err := stmt.QueryRow(ck).Scan(&blob, &used)
	if err == nil {
		r, derr := decode(blob)
		c.mu.Lock()
		defer c.mu.Unlock()
		if derr != nil { // corrupt row: treat as a miss, Flush will overwrite it
			c.warn("scancache: skipping corrupt cache row: %v", derr)
			return model.ScanResult{}, false
		}
		c.m[ck] = r
		if used < today() {
			c.touched[ck] = struct{}{}
		}
		return r, true
	}
	if !errors.Is(err, sql.ErrNoRows) {
		c.mu.Lock()
		c.disableDB(err)
		c.mu.Unlock()
	}
	return model.ScanResult{}, false
}

// Scan scans file p of tree t.
func (c *Cache) Scan(t tree.Tree, p string) (model.ScanResult, error) { return c.scan(t, p, true) }

// scan is Scan; store=false skips the durable store lookup, for keys a batch lookup already found missing there.
func (c *Cache) scan(t tree.Tree, p string, store bool) (model.ScanResult, error) {
	l := lang(p)
	if l == "" {
		return model.ScanResult{}, fmt.Errorf("no scanner for %s", p)
	}
	key := t.Key(p)
	ck := ""
	if key != "" {
		ck = cacheKey(l, p, key)
		if r, ok := c.lookup(ck, store); ok {
			c.mu.Lock()
			c.Hits++
			c.mu.Unlock()
			return r, nil
		}
	}
	b, err := t.Read(p)
	if err != nil {
		return model.ScanResult{}, err
	}
	var r model.ScanResult
	switch l {
	case "inc":
		if phpInclude(b) {
			r = phpscan.Scan(b)
		} else {
			r = cppscan.Source(b)
		}
	case "cpp":
		r = cppscan.Source(b)
	case "sfc":
		r = sfcscan.Scan(p, b)
	case "rs":
		r = rsscan.Scan(p, b)
	case "py":
		r = pyscan.Scan(p, b)
	case "go":
		r = goscan.Scan(p, b)
	case "rb":
		r = rbscan.Scan(p, b)
	case "php":
		r = phpscan.Scan(b)
	case "swift":
		r = swiftscan.Scan(b)
	case "dart":
		r = dartscan.Scan(b)
	case "scala":
		r = jvmscan.ScanScala(b)
	case "groovy":
		r = jvmscan.ScanGroovy(b)
	case "jvm_lit":
		r = jvmscan.ScanPathLiterals(b)
	case "elixir":
		r = exscan.Scan(b)
	case "zig":
		r = zigscan.Scan(b)
	default:
		r = jsscan.Scan(p, b)
	}
	c.mu.Lock()
	c.Misses++
	if ck != "" {
		c.m[ck] = r
		c.dirty[ck] = struct{}{}
	}
	c.mu.Unlock()
	return r, nil
}

// Prefetch scans in parallel (workers goroutines, default 16) every file in paths whose key is not yet in the cache (memory or
// store), so later Scan calls all hit. Store lookups are batched in chunks before spawning scan workers. Files with no scanner are
// skipped; file read errors are non-fatal (Scan will return them later). Returns an error only when ctx is cancelled.
func (c *Cache) Prefetch(ctx context.Context, t tree.Tree, paths []string, workers int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if workers <= 0 {
		workers = 16
	}
	type item struct {
		p  string
		ck string
	}
	items := make([]item, 0, len(paths))
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		l := lang(p)
		if l == "" {
			continue
		}
		ck := ""
		if key := t.Key(p); key != "" {
			ck = cacheKey(l, p, key)
		}
		items = append(items, item{p: p, ck: ck})
	}
	if len(items) == 0 {
		return ctx.Err()
	}

	c.mu.Lock()
	hasDB := c.db != nil
	var needDB []string
	var seenNeed map[string]struct{}
	if hasDB {
		seenNeed = make(map[string]struct{}, len(items))
		for _, it := range items {
			if it.ck == "" {
				continue
			}
			if _, ok := c.m[it.ck]; ok {
				continue
			}
			if _, dup := seenNeed[it.ck]; !dup {
				seenNeed[it.ck] = struct{}{}
				needDB = append(needDB, it.ck)
			}
		}
	}
	c.mu.Unlock()

	if hasDB && len(needDB) > 0 {
		c.lookupBatch(ctx, needDB)
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	c.mu.Lock()
	hits := 0
	var misses []string
	seenMiss := map[string]struct{}{}
	for _, it := range items {
		if it.ck != "" {
			if _, ok := c.m[it.ck]; ok {
				hits++
				continue
			}
			if _, dup := seenMiss[it.ck]; dup {
				hits++ // same content as a miss scanned below: served from the cache once that scan is done
				continue
			}
			seenMiss[it.ck] = struct{}{}
		}
		misses = append(misses, it.p)
	}
	c.Hits += hits
	c.mu.Unlock()

	if len(misses) == 0 {
		return ctx.Err()
	}
	if workers > len(misses) {
		workers = len(misses)
	}
	ch := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range ch {
				if ctx.Err() != nil {
					continue
				}
				// Every miss was looked up in the store by lookupBatch above (or there is no store): skip the per-key query.
				_, _ = c.scan(t, p, false) // read errors are left for a later Scan to report
			}
		}()
	}
	for _, p := range misses {
		select {
		case ch <- p:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(ch)
	wg.Wait()
	return ctx.Err()
}
