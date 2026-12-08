package scancache

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

// countTree counts Read calls to prove a warm run does not read files.
type countTree struct {
	tree.Tree
	reads atomic.Int64
}

func (c *countTree) Read(p string) ([]byte, error) {
	c.reads.Add(1)
	return c.Tree.Read(p)
}

func synthFile(i int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "// file %d\nimport React from 'react';\nimport type { T } from './types%d';\n", i, i%7)
	for j := 0; j < 12; j++ {
		fmt.Fprintf(&sb, "import { f%d } from './mod/m%d_%d';\n", j, i, j)
	}
	fmt.Fprintf(&sb, "const x = require('./cjs%d');\nconst y = await import(`./dyn/${name}.json`);\nexport * from './re%d';\n", i%13, i)
	for j := 0; j < 40; j++ {
		fmt.Fprintf(&sb, "export function g%d_%d(a: number) { return a + %d }\n", i, j, j)
	}
	return sb.String()
}

func synthTree(n int) (*tree.MapTree, []string) {
	m := map[string]string{}
	var paths []string
	for i := 0; i < n; i++ {
		ext := []string{".ts", ".tsx", ".js", ".mjs"}[i%4]
		p := fmt.Sprintf("src/d%d/f%d%s", i%50, i, ext)
		m[p] = synthFile(i)
		paths = append(paths, p)
	}
	m["README.md"] = "# readme"
	return tree.NewMapTree(m), append(paths, "README.md")
}

// norm: nil and empty are treated as equal when comparing.
func norm(r model.ScanResult) model.ScanResult {
	if len(r.Imports) == 0 {
		r.Imports = nil
	}
	return r
}

func TestCodecRoundTrip(t *testing.T) {
	r := model.ScanResult{Uncertain: true, UncertainReason: "why", Imports: []model.ImportRef{
		{Spec: "./a", Kind: model.ImportStatic, Line: 3},
		{Spec: "./l/", Suffix: ".json", Kind: model.ImportDynamic, Line: 99999, Dynamic: true},
		{Spec: "x", Kind: "kind_odd", Line: 1},
	}}
	got, err := decode(encode(r))
	if err != nil || !reflect.DeepEqual(got, r) {
		t.Fatalf("got %+v err %v", got, err)
	}
	if _, err := decode([]byte{1, 0}); err == nil {
		t.Fatal("expected an error for truncated data")
	}
	if _, err := decode(nil); err == nil {
		t.Fatal("expected an error for empty data")
	}
}

func TestRoundTripPersistent(t *testing.T) {
	dir := t.TempDir()
	tr, paths := synthTree(40)
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]model.ScanResult{}
	for _, p := range paths {
		if lang(p) == "" {
			continue
		}
		r, err := c.Scan(tr, p)
		if err != nil {
			t.Fatal(err)
		}
		want[p] = r
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if w := c.Warnings(); len(w) != 0 {
		t.Fatalf("warnings: %v", w)
	}

	c2, _ := Open(dir)
	defer c2.Close()
	ct := &countTree{Tree: tr}
	for p, w := range want {
		r, err := c2.Scan(ct, p)
		if err != nil || !reflect.DeepEqual(norm(r), norm(w)) {
			t.Fatalf("%s: result mismatch (err %v)", p, err)
		}
	}
	if ct.reads.Load() != 0 || c2.Misses != 0 || c2.Hits != len(want) {
		t.Fatalf("warm run must not read files: reads=%d misses=%d hits=%d", ct.reads.Load(), c2.Misses, c2.Hits)
	}
}

func TestVersionBumpInvalidates(t *testing.T) {
	dir := t.TempDir()
	tr, paths := synthTree(8)
	c, _ := Open(dir)
	_ = c.Prefetch(context.Background(), tr, paths, 4)
	c.Close()

	// Simulate an old-version scanner by editing the meta.
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, dbName)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE meta SET v='js-0' WHERE k='scanner_version'`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	c2, _ := Open(dir)
	ct := &countTree{Tree: tr}
	if _, err := c2.Scan(ct, paths[0]); err != nil {
		t.Fatal(err)
	}
	if ct.reads.Load() != 1 {
		t.Fatal("version mismatch must invalidate the cache")
	}
	var n int
	if err := c2.db.QueryRow(`SELECT count(*) FROM scan`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("scan table must be rebuilt empty: n=%d err=%v", n, err)
	}
	var v string
	_ = c2.db.QueryRow(`SELECT v FROM meta WHERE k='scanner_version'`).Scan(&v)
	if v != ScannerVersion {
		t.Fatalf("meta not updated: %q", v)
	}
	c2.Close()
}

func TestConcurrentScan(t *testing.T) {
	dir := t.TempDir()
	tr, paths := synthTree(64)
	c, _ := Open(dir)
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range paths {
				p := paths[(i+g)%len(paths)]
				if lang(p) == "" {
					continue
				}
				if _, err := c.Scan(tr, p); err != nil {
					t.Error(err)
				}
			}
			if g%8 == 0 {
				_ = c.Flush()
			}
		}(g)
	}
	wg.Wait()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if w := c.Warnings(); len(w) != 0 {
		t.Fatalf("warnings: %v", w)
	}
	c2, _ := Open(dir)
	defer c2.Close()
	ct := &countTree{Tree: tr}
	for _, p := range paths {
		if lang(p) != "" {
			if _, err := c2.Scan(ct, p); err != nil {
				t.Fatal(err)
			}
		}
	}
	if ct.reads.Load() != 0 {
		t.Fatalf("read %d files despite the cache", ct.reads.Load())
	}
}

func TestTwoInstancesSameFile(t *testing.T) {
	dir := t.TempDir()
	trA, pa := synthTree(30)
	m := map[string]string{}
	var pb []string
	for i := 100; i < 130; i++ {
		p := fmt.Sprintf("b/f%d.ts", i)
		m[p] = synthFile(i)
		pb = append(pb, p)
	}
	trB := tree.NewMapTree(m)

	a, _ := Open(dir)
	b, _ := Open(dir) // "second process"
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = a.Prefetch(context.Background(), trA, pa, 4); _ = a.Flush() }()
	go func() { defer wg.Done(); _ = b.Prefetch(context.Background(), trB, pb, 4); _ = b.Flush() }()
	wg.Wait()
	a.Close()
	b.Close()
	if w := append(a.Warnings(), b.Warnings()...); len(w) != 0 {
		t.Fatalf("warnings: %v", w)
	}
	c, _ := Open(dir)
	defer c.Close()
	ct := &countTree{Tree: trA}
	for _, p := range pa {
		if lang(p) != "" {
			_, _ = c.Scan(ct, p)
		}
	}
	cb := &countTree{Tree: trB}
	for _, p := range pb {
		_, _ = c.Scan(cb, p)
	}
	if ct.reads.Load()+cb.reads.Load() != 0 {
		t.Fatalf("results of both processes must be in the DB: %d + %d reads", ct.reads.Load(), cb.reads.Load())
	}
}

func TestCorruptRecovery(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, dbName), []byte(strings.Repeat("not sqlite ", 500)), 0o644); err != nil {
		t.Fatal(err)
	}
	tr, paths := synthTree(5)
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.db == nil {
		t.Fatalf("the store must be recreated; warnings: %v", c.Warnings())
	}
	if len(c.Warnings()) == 0 {
		t.Fatal("expected a warning about the corrupt file")
	}
	if m, _ := filepath.Glob(filepath.Join(dir, dbName+".corrupt-*")); len(m) != 1 {
		t.Fatalf("the corrupt file must be renamed: %v", m)
	}
	if _, err := c.Scan(tr, paths[0]); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c2, _ := Open(dir)
	defer c2.Close()
	ct := &countTree{Tree: tr}
	_, _ = c2.Scan(ct, paths[0])
	if ct.reads.Load() != 0 {
		t.Fatal("the recreated store must be durable")
	}
}

func TestOpenUnusableDirFallsBack(t *testing.T) {
	f := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(f, []byte("x"), 0o644)
	c, err := Open(filepath.Join(f, "child")) // dir lies under a regular file
	if err != nil {
		t.Fatal(err)
	}
	tr, paths := synthTree(2)
	if _, err := c.Scan(tr, paths[0]); err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings()) == 0 {
		t.Fatal("expected a warning")
	}
	c.Close()
}

func TestPrefetchMatchesSequential(t *testing.T) {
	tr, paths := synthTree(200)
	seq := New()
	par, _ := Open(t.TempDir())
	if err := par.Prefetch(context.Background(), tr, paths, 8); err != nil {
		t.Fatal(err)
	}
	if par.Misses != 200 {
		t.Fatalf("misses=%d, want 200 (README skipped)", par.Misses)
	}
	ct := &countTree{Tree: tr}
	for _, p := range paths {
		if lang(p) == "" {
			if _, err := par.Scan(ct, p); err == nil {
				t.Fatal("a file with no scanner must error")
			}
			continue
		}
		w, err := seq.Scan(tr, p)
		if err != nil {
			t.Fatal(err)
		}
		g, err := par.Scan(ct, p)
		if err != nil || !reflect.DeepEqual(g, w) {
			t.Fatalf("%s mismatch", p)
		}
	}
	if ct.reads.Load() != 0 {
		t.Fatal("after Prefetch, Scan must not read files")
	}
	par.Close()
	// Nonexistent path: non-fatal.
	if err := New().Prefetch(context.Background(), tr, []string{"khong/co.ts"}, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := New().Prefetch(ctx, tr, paths, 4); err == nil {
		t.Fatal("cancelled ctx must return an error")
	}
}

func TestDefaultDir(t *testing.T) {
	t.Setenv("BGRAPH_CACHE_DIR", "")
	r1 := t.TempDir()
	r2 := t.TempDir()
	a, err := DefaultDir(r1)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := DefaultDir(r2)
	if a == b || len(filepath.Base(a)) != 16 {
		t.Fatalf("a=%s b=%s", a, b)
	}

	custom := filepath.Join(t.TempDir(), "custom-bgraph-cache")
	t.Setenv("BGRAPH_CACHE_DIR", custom)
	ca, err := DefaultDir(r1)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := DefaultDir(r2)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(ca) != custom || filepath.Dir(cb) != custom || ca == cb || len(filepath.Base(ca)) != 16 {
		t.Fatalf("BGRAPH_CACHE_DIR override mismatch: ca=%s cb=%s wantDir=%s", ca, cb, custom)
	}
	if st, err := os.Stat(ca); err != nil || !st.IsDir() {
		t.Fatalf("expected created dir %s: %v", ca, err)
	}
}

// ---- Measurements ----

func benchResults(n int) (map[string]model.ScanResult, []string) {
	m := map[string]model.ScanResult{}
	keys := make([]string, n)
	for i := 0; i < n; i++ {
		var r model.ScanResult
		for j := 0; j < 15; j++ {
			r.Imports = append(r.Imports, model.ImportRef{Spec: fmt.Sprintf("./mod/m%d_%d", i, j), Kind: model.ImportStatic, Line: j + 2})
		}
		k := fmt.Sprintf("%s:js:.ts:%040x", ScannerVersion, i)
		m[k] = r
		keys[i] = k
	}
	return m, keys
}

func BenchmarkCodec(b *testing.B) {
	m, _ := benchResults(1)
	var r model.ScanResult
	for _, v := range m {
		r = v
	}
	jb, _ := json.Marshal(r)
	bb := encode(r)
	b.Logf("size: binary %d B, JSON %d B", len(bb), len(jb))
	b.Run("bin-enc", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = encode(r)
		}
	})
	b.Run("json-enc", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = json.Marshal(r)
		}
	})
	b.Run("bin-dec", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = decode(bb)
		}
	})
	b.Run("json-dec", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			var o model.ScanResult
			_ = json.Unmarshal(jb, &o)
		}
	})
}

// populate writes n synthetic rows into the store in dir.
func populate(b *testing.B, dir string, n int) []string {
	c, _ := Open(dir)
	rs, keys := benchResults(n)
	c.mu.Lock()
	for k, r := range rs {
		c.m[k] = r
		c.dirty[k] = struct{}{}
	}
	c.mu.Unlock()
	if err := c.Close(); err != nil || len(c.Warnings()) != 0 {
		b.Fatal(err, c.Warnings())
	}
	return keys
}

// BenchmarkLoadStrategy compares load-everything-into-map with per-key lookup (fresh open + look up every key, like a warm run).
func BenchmarkLoadStrategy(b *testing.B) {
	for _, n := range []int{10_000, 100_000} {
		dir := b.TempDir()
		keys := populate(b, dir, n)
		b.Run(fmt.Sprintf("bulk-%d", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				c, _ := Open(dir)
				if got, err := c.loadAll(); err != nil || got != n {
					b.Fatal(got, err)
				}
				for _, k := range keys {
					if _, ok := c.lookup(k, true); !ok {
						b.Fatal("miss")
					}
				}
				c.Close()
			}
		})
		b.Run(fmt.Sprintf("perkey-%d", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				c, _ := Open(dir)
				for _, k := range keys {
					if _, ok := c.lookup(k, true); !ok {
						b.Fatal("miss")
					}
				}
				c.Close()
			}
		})
		// Realistic case: a 2000-file repo in a 100k-row store (a store accumulated across many branches).
		if n == 100_000 {
			sub := keys[:2000]
			b.Run("bulk-100000-use2000", func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					c, _ := Open(dir)
					_, _ = c.loadAll()
					for _, k := range sub {
						c.lookup(k, true)
					}
					c.Close()
				}
			})
			b.Run("perkey-100000-use2000", func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					c, _ := Open(dir)
					for _, k := range sub {
						c.lookup(k, true)
					}
					c.Close()
				}
			})
		}
	}
}

func BenchmarkPrefetchCold(b *testing.B) {
	tr, paths := synthTree(10_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dir := b.TempDir()
		b.StartTimer()
		c, _ := Open(dir)
		if err := c.Prefetch(context.Background(), tr, paths, 16); err != nil {
			b.Fatal(err)
		}
		_ = c.Close()
	}
}

func BenchmarkPrefetchWarm(b *testing.B) {
	tr, paths := synthTree(10_000)
	dir := b.TempDir()
	c, _ := Open(dir)
	_ = c.Prefetch(context.Background(), tr, paths, 16)
	_ = c.Close()
	ct := &countTree{Tree: tr}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c, _ := Open(dir) // fresh Cache instance: every key exists only in the DB
		if err := c.Prefetch(context.Background(), ct, paths, 16); err != nil {
			b.Fatal(err)
		}
		_ = c.Close()
	}
	if ct.reads.Load() != 0 {
		b.Fatalf("warm run read %d files", ct.reads.Load())
	}
}

func TestLinkTargetsPersist(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.LinkTarget("abc"); ok {
		t.Fatal("unknown link found")
	}
	c.PutLinkTarget("abc", "../shared")
	if tg, ok := c.LinkTarget("abc"); !ok || tg != "../shared" {
		t.Fatalf("memory: %q %v", tg, ok)
	}
	c.Close()
	c2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if tg, ok := c2.LinkTarget("abc"); !ok || tg != "../shared" {
		t.Fatalf("store: %q %v", tg, ok)
	}
}

func TestWarnAndNeedsPrefetch(t *testing.T) {
	c := New()
	c.Warn("scancache: fallback %s", "mem")
	ws := c.Warnings()
	if len(ws) != 1 || ws[0] != "scancache: fallback mem" {
		t.Fatalf("warnings = %v", ws)
	}

	cached := map[string]bool{"go": true, "node": true, "php": true}
	cases := []struct {
		path string
		want bool
	}{
		{"README.md", false},
		{"pkg/a.go", false},
		{"src/a.ts", false},
		{"src/App.vue", false},
		{"src/a.py", true},
		{"src/lib.rs", true},
		{"spec/a.rb", true},
		{"Sources/a.swift", true},
		{"lib/a.dart", true},
		{"src/a.zig", true},
		{"lib/a.ex", true},
		{"test/a_test.exs", true},
		{"src/main/scala/App.scala", true},
		{"build.sc", true},
		{"src/test/groovy/AppSpec.groovy", true},
		{"src/test/java/AppTest.java", true},
		{"app/src/androidTest/kotlin/UiTest.kt", true},
		{"mod/test/MillTest.java", true},
		{"src/main/java/App.java", false},
		{"app/src/main/kotlin/Main.kt", false},
		{"src/a.cpp", true},
		{"src/a.php", false},
		{"src/shared.inc", true}, // php is cached, cpp is not
	}
	for _, tc := range cases {
		if got := NeedsPrefetch(tc.path, cached); got != tc.want {
			t.Errorf("NeedsPrefetch(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
	cached["cpp"] = true
	if NeedsPrefetch("src/shared.inc", cached) {
		t.Error("NeedsPrefetch(.inc) = true when both php and cpp are cached")
	}
	cached["zig"] = true
	cached["elixir"] = true
	cached["jvm"] = true
	for _, p := range []string{"src/a.zig", "lib/a.ex", "test/a_test.exs", "src/App.scala", "build.sc", "src/AppSpec.groovy", "src/test/java/AppTest.java", "app/src/androidTest/kotlin/UiTest.kt"} {
		if NeedsPrefetch(p, cached) {
			t.Errorf("NeedsPrefetch(%q) = true when its ecosystem is cached", p)
		}
	}
}

// TestPruneIdleRows: rows not used for maxIdleDays are deleted on the first Flush of a day; rows read again are marked
// used and survive, so a store persisted across CI runs stops growing with every blob ever scanned.
func TestPruneIdleRows(t *testing.T) {
	day := int64(20000)
	old := today
	today = func() int64 { return day }
	t.Cleanup(func() { today = old })

	dir := t.TempDir()
	tr, paths := synthTree(6)
	var src []string
	for _, p := range paths {
		if lang(p) != "" {
			src = append(src, p)
		}
	}
	keep, drop := src[:3], src[3:]

	c, _ := Open(dir)
	for _, p := range src {
		if _, err := c.Scan(tr, p); err != nil {
			t.Fatal(err)
		}
	}
	c.Close()

	count := func() int {
		db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, dbName)))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM scan`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != len(src) {
		t.Fatalf("rows after first run: %d, want %d", n, len(src))
	}

	// Ten days later the kept files are read again (hits): they are marked used.
	day += 10
	c2, _ := Open(dir)
	for _, p := range keep {
		if _, err := c2.Scan(tr, p); err != nil {
			t.Fatal(err)
		}
	}
	if c2.Hits != len(keep) {
		t.Fatalf("hits=%d, want %d", c2.Hits, len(keep))
	}
	c2.Close()
	if n := count(); n != len(src) {
		t.Fatalf("nothing is idle yet: rows=%d, want %d", n, len(src))
	}

	// maxIdleDays after the first run, the files not read since are pruned; the kept ones are not.
	day += maxIdleDays - 10 + 1
	c3, _ := Open(dir)
	if _, err := c3.Scan(tr, keep[0]); err != nil {
		t.Fatal(err)
	}
	c3.Close()
	if n := count(); n != len(keep) {
		t.Fatalf("rows after prune: %d, want %d", n, len(keep))
	}

	c4, _ := Open(dir)
	defer c4.Close()
	ct := &countTree{Tree: tr}
	for _, p := range keep {
		if _, err := c4.Scan(ct, p); err != nil {
			t.Fatal(err)
		}
	}
	if ct.reads.Load() != 0 {
		t.Fatalf("kept rows must still hit: reads=%d", ct.reads.Load())
	}
	if _, err := c4.Scan(ct, drop[0]); err != nil || ct.reads.Load() != 1 {
		t.Fatalf("a pruned row is a miss and is re-scanned: reads=%d err=%v", ct.reads.Load(), err)
	}
}

func TestCheckOutsideRepo(t *testing.T) {
	repo := t.TempDir()
	other := t.TempDir()
	for _, tc := range []struct {
		dir    string
		inside bool
	}{
		{repo, true},
		{filepath.Join(repo, ".bgraph-state"), true},
		{filepath.Join(repo, "a", "b"), true},
		{filepath.Join(repo, "..", filepath.Base(repo)+"-state"), false},
		{other, false},
	} {
		err := CheckOutsideRepo(tc.dir, repo)
		if got := errors.Is(err, ErrStateInRepo); got != tc.inside {
			t.Errorf("%s: inside=%v, want %v (err %v)", tc.dir, got, tc.inside, err)
		}
	}
	link := filepath.Join(other, "link")
	if err := os.Symlink(repo, link); err == nil {
		if err := CheckOutsideRepo(filepath.Join(link, "state"), repo); !errors.Is(err, ErrStateInRepo) {
			t.Errorf("a symbolic link into the repo must count as inside: %v", err)
		}
	}

	t.Setenv("BGRAPH_CACHE_DIR", filepath.Join(repo, "cache"))
	if _, err := DefaultDir(repo); !errors.Is(err, ErrStateInRepo) {
		t.Fatalf("BGRAPH_CACHE_DIR inside the repo must be refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "cache")); err == nil {
		t.Fatal("nothing must be created in the repo")
	}
}

func benchmarkFlushN(b *testing.B, n int) {
	rs, _ := benchResults(n)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dir := b.TempDir()
		c, err := Open(dir)
		if err != nil {
			b.Fatal(err)
		}
		c.mu.Lock()
		for k, r := range rs {
			c.m[k] = r
			c.dirty[k] = struct{}{}
		}
		c.mu.Unlock()
		b.StartTimer()
		if err := c.Flush(); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if ws := c.Warnings(); len(ws) != 0 {
			b.Fatalf("Flush warnings: %v", ws)
		}
		_ = c.Close()
	}
}

func BenchmarkFlush1k(b *testing.B)  { benchmarkFlushN(b, 1_000) }
func BenchmarkFlush10k(b *testing.B) { benchmarkFlushN(b, 10_000) }

func TestFlushBatchBoundaries(t *testing.T) {
	for _, n := range []int{0, 1, batchWriteSize - 1, batchWriteSize, batchWriteSize + 1, batchWriteSize*2 + 1} {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			dir := t.TempDir()
			c, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			rs, keys := benchResults(n)
			c.mu.Lock()
			for k, r := range rs {
				c.m[k] = r
				c.dirty[k] = struct{}{}
			}
			c.mu.Unlock()
			for i := 0; i < n; i++ {
				c.PutLinkTarget(fmt.Sprintf("oid-%06d", i), fmt.Sprintf("../target/%d", i))
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if ws := c.Warnings(); len(ws) != 0 {
				t.Fatalf("warnings: %v", ws)
			}

			c2, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer c2.Close()
			for _, k := range keys {
				got, ok := c2.lookup(k, true)
				if !ok || !reflect.DeepEqual(norm(got), norm(rs[k])) {
					t.Fatalf("key %s mismatch: ok=%v", k, ok)
				}
			}
			for i := 0; i < n; i++ {
				oid := fmt.Sprintf("oid-%06d", i)
				want := fmt.Sprintf("../target/%d", i)
				if got, ok := c2.LinkTarget(oid); !ok || got != want {
					t.Fatalf("link %s = (%q, %v), want (%q, true)", oid, got, ok, want)
				}
			}
		})
	}
}

func TestDefaultDirWorktreeShared(t *testing.T) {
	cacheBase := filepath.Join(t.TempDir(), "bgraph-cache")
	t.Setenv("BGRAPH_CACHE_DIR", cacheBase)

	// 1. Synthetic linked worktree with relative gitdir + CRLF commondir + forward slashes (Windows-safe).
	root := t.TempDir()
	mainRepo := filepath.Join(root, "main")
	wtDir := filepath.Join(root, "wt-rel")
	wtGitDir := filepath.Join(mainRepo, ".git", "worktrees", "wt-rel")
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: ../main/.git/worktrees/wt-rel\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainCache, err := DefaultDir(mainRepo)
	if err != nil {
		t.Fatal(err)
	}
	wtCache, err := DefaultDir(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	if mainCache != wtCache {
		t.Fatalf("linked worktree must share DefaultDir with main repo: main=%s wt=%s", mainCache, wtCache)
	}

	// 2. Submodule (.git file pointing to gitdir without commondir) must stay distinct from superproject.
	subMod := filepath.Join(mainRepo, "sub")
	subGitDir := filepath.Join(mainRepo, ".git", "modules", "sub")
	if err := os.MkdirAll(subGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subMod, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subMod, ".git"), []byte("gitdir: ../.git/modules/sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subCache, err := DefaultDir(subMod)
	if err != nil {
		t.Fatal(err)
	}
	if subCache == mainCache {
		t.Fatalf("submodule must not collide with superproject cache: %s", subCache)
	}

	// 3. Malformed .git file falls back cleanly without error.
	badRepo := filepath.Join(root, "malformed")
	if err := os.MkdirAll(badRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badRepo, ".git"), []byte("not-a-gitdir\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badCache, err := DefaultDir(badRepo)
	if err != nil || badCache == mainCache {
		t.Fatalf("malformed .git fallback failed: dir=%s err=%v", badCache, err)
	}

	// 4. Bare repo + two worktrees all share the same DefaultDir.
	bareRepo := filepath.Join(root, "bare.git")
	for _, name := range []string{"w1", "w2"} {
		wGit := filepath.Join(bareRepo, "worktrees", name)
		wDir := filepath.Join(root, name)
		if err := os.MkdirAll(wGit, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(wDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wDir, ".git"), []byte("gitdir: "+filepath.ToSlash(wGit)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wGit, "commondir"), []byte("../..\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bareCache, err := DefaultDir(bareRepo)
	if err != nil {
		t.Fatal(err)
	}
	w1Cache, err := DefaultDir(filepath.Join(root, "w1"))
	if err != nil {
		t.Fatal(err)
	}
	w2Cache, err := DefaultDir(filepath.Join(root, "w2"))
	if err != nil {
		t.Fatal(err)
	}
	if bareCache != w1Cache || w1Cache != w2Cache {
		t.Fatalf("bare repo and worktrees must share DefaultDir: bare=%s w1=%s w2=%s", bareCache, w1Cache, w2Cache)
	}

	// 5. Real `git worktree add` E2E: warm scan written from main checkout hits with 0 reads from linked worktree.
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	gitMain := filepath.Join(root, "git-main")
	gitWT := filepath.Join(root, "git-wt")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(gitMain, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(gitMain, "init")
	if err := os.WriteFile(filepath.Join(gitMain, "app.ts"), []byte("import { x } from './dep';\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(gitMain, "add", "app.ts")
	runGit(gitMain, "commit", "-m", "init")
	runGit(gitMain, "worktree", "add", "-b", "wt-branch", gitWT)

	cDirMain, err := DefaultDir(gitMain)
	if err != nil {
		t.Fatal(err)
	}
	cDirWT, err := DefaultDir(gitWT)
	if err != nil {
		t.Fatal(err)
	}
	if cDirMain != cDirWT {
		t.Fatalf("real git worktree DefaultDir mismatch: main=%s wt=%s", cDirMain, cDirWT)
	}

	tr, paths := synthTree(16)
	cMain, err := Open(cDirMain)
	if err != nil {
		t.Fatal(err)
	}
	if err := cMain.Prefetch(context.Background(), tr, paths, 4); err != nil {
		t.Fatal(err)
	}
	if err := cMain.Close(); err != nil {
		t.Fatal(err)
	}

	cWT, err := Open(cDirWT)
	if err != nil {
		t.Fatal(err)
	}
	defer cWT.Close()
	ct := &countTree{Tree: tr}
	if err := cWT.Prefetch(context.Background(), ct, paths, 4); err != nil {
		t.Fatal(err)
	}
	if ct.reads.Load() != 0 {
		t.Fatalf("linked worktree expected 0 reads from shared cache, got %d", ct.reads.Load())
	}
}

func TestConcurrentColdOpenFlushAndRebuild(t *testing.T) {
	dir := t.TempDir()
	const workers = 6
	const perWorker = 40

	trees := make([]tree.Tree, workers)
	pathSets := make([][]string, workers)
	for w := 0; w < workers; w++ {
		m := make(map[string]string, perWorker)
		ps := make([]string, 0, perWorker)
		for i := 0; i < perWorker; i++ {
			id := w*1000 + i
			p := fmt.Sprintf("w%d/f%d.ts", w, id)
			m[p] = synthFile(id)
			ps = append(ps, p)
		}
		trees[w] = tree.NewMapTree(m)
		pathSets[w] = ps
	}

	// Phase A: concurrent cold Open + Prefetch + Flush on empty directory.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			c, err := Open(dir)
			if err != nil {
				t.Errorf("cold Open[%d]: %v", w, err)
				return
			}
			if err := c.Prefetch(context.Background(), trees[w], pathSets[w], 4); err != nil {
				t.Errorf("cold Prefetch[%d]: %v", w, err)
			}
			c.PutLinkTarget(fmt.Sprintf("link-%d", w), fmt.Sprintf("../dst-%d", w))
			if err := c.Close(); err != nil {
				t.Errorf("cold Close[%d]: %v", w, err)
			}
			if ws := c.Warnings(); len(ws) != 0 {
				t.Errorf("cold warnings[%d]: %v", w, ws)
			}
		}(w)
	}
	close(start)
	wg.Wait()

	// Verify every worker's scans and links are durably stored.
	verify, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for w := 0; w < workers; w++ {
		ct := &countTree{Tree: trees[w]}
		if err := verify.Prefetch(context.Background(), ct, pathSets[w], 4); err != nil {
			t.Fatal(err)
		}
		if ct.reads.Load() != 0 {
			t.Fatalf("phase A worker %d missed %d cached files", w, ct.reads.Load())
		}
		if got, ok := verify.LinkTarget(fmt.Sprintf("link-%d", w)); !ok || got != fmt.Sprintf("../dst-%d", w) {
			t.Fatalf("phase A link-%d = (%q, %v)", w, got, ok)
		}
	}
	_ = verify.Close()

	// Phase B: force version mismatch and run concurrent Open + Prefetch + Flush rebuilds.
	rawDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, dbName)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE meta SET v='stale-0' WHERE k='scanner_version'`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	startB := make(chan struct{})
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-startB
			c, err := Open(dir)
			if err != nil {
				t.Errorf("rebuild Open[%d]: %v", w, err)
				return
			}
			if err := c.Prefetch(context.Background(), trees[w], pathSets[w], 4); err != nil {
				t.Errorf("rebuild Prefetch[%d]: %v", w, err)
			}
			if err := c.Close(); err != nil {
				t.Errorf("rebuild Close[%d]: %v", w, err)
			}
			if ws := c.Warnings(); len(ws) != 0 {
				t.Errorf("rebuild warnings[%d]: %v", w, ws)
			}
		}(w)
	}
	close(startB)
	wg.Wait()

	// Verify rebuilt store has updated version, preserved links, and all newly flushed keys.
	after, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	var ver string
	if err := after.db.QueryRow(`SELECT v FROM meta WHERE k='scanner_version'`).Scan(&ver); err != nil || ver != ScannerVersion {
		t.Fatalf("scanner_version after rebuild = %q, err=%v", ver, err)
	}
	for w := 0; w < workers; w++ {
		if got, ok := after.LinkTarget(fmt.Sprintf("link-%d", w)); !ok || got != fmt.Sprintf("../dst-%d", w) {
			t.Fatalf("phase B lost preserved link-%d: (%q, %v)", w, got, ok)
		}
		ct := &countTree{Tree: trees[w]}
		if err := after.Prefetch(context.Background(), ct, pathSets[w], 4); err != nil {
			t.Fatal(err)
		}
		if ct.reads.Load() != 0 {
			t.Fatalf("phase B worker %d missed %d cached files", w, ct.reads.Load())
		}
	}
}

func TestPrefetchBatchSQLite(t *testing.T) {
	// > 2 full batchLookupSize (500) chunks + remainder, duplicate content keys, and an unscannable file.
	const nFiles = 1125
	files := make(map[string]string, nFiles+5)
	paths := make([]string, 0, nFiles+5)
	for i := range nFiles {
		p := fmt.Sprintf("src/m%d/f%d.ts", i%25, i)
		files[p] = fmt.Sprintf("import { x } from './dep%d'; export const v = %d;\n", i%50, i)
		paths = append(paths, p)
	}
	// Duplicate content across multiple paths + unscannable markdown.
	files["src/dup1.ts"] = files["src/m0/f0.ts"]
	files["src/dup2.ts"] = files["src/m0/f0.ts"]
	files["README.md"] = "# docs"
	paths = append(paths, "src/dup1.ts", "src/dup2.ts", "README.md", "missing/nope.ts")

	tr := tree.NewMapTree(files)
	dir := t.TempDir()

	// 1. Cold Prefetch + Flush populates SQLite.
	c1, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := c1.Prefetch(context.Background(), tr, paths, 8); err != nil {
		t.Fatal(err)
	}
	if err := c1.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Corrupt one row in SQLite to verify lookupBatch skips corrupt rows with a warning and recovers by re-scanning.
	corruptPath := "src/m0/f0.ts"
	corruptCK := cacheKey(lang(corruptPath), corruptPath, tr.Key(corruptPath))
	rawDB, err := sql.Open("sqlite", dsn(filepath.Join(dir, dbName)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE scan SET result = ? WHERE key = ?`, []byte{0xff, 0x01, 0x02}, corruptCK); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	// 3. Reopen fresh cache + add one new cold file to mix warm batched hits + corrupt recovery + cold miss.
	files["src/fresh_cold.ts"] = "import { z } from './z';\n"
	paths2 := append(append([]string(nil), paths...), "src/fresh_cold.ts")
	tr2 := tree.NewMapTree(files)
	ct := &countTree{Tree: tr2}

	c2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if err := c2.Prefetch(context.Background(), ct, paths2, 8); err != nil {
		t.Fatal(err)
	}
	// Only the corrupt key (deduped across f0/dup1/dup2), fresh_cold.ts, and missing/nope.ts (fails Read) should read the tree.
	if got := ct.reads.Load(); got != 3 {
		t.Fatalf("warm+1cold+1corrupt reads = %d, want 3", got)
	}
	if len(c2.Warnings()) == 0 {
		t.Fatal("expected corrupt-row warning during batched lookup")
	}
	// Verify every scannable existing file matches a sequential scan and triggers 0 further reads.
	seq := New()
	readsBefore := ct.reads.Load()
	for _, p := range paths2 {
		if lang(p) == "" || !tr2.Has(p) {
			continue
		}
		want, err := seq.Scan(tr2, p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c2.Scan(ct, p)
		if err != nil || !reflect.DeepEqual(norm(got), norm(want)) {
			t.Fatalf("%s mismatch: got=%+v want=%+v err=%v", p, got, want, err)
		}
	}
	if ct.reads.Load() != readsBefore {
		t.Fatalf("Scan after Prefetch performed %d extra reads", ct.reads.Load()-readsBefore)
	}

	// 4. Concurrent Prefetch calls on the same Cache under -race.
	c3, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c3.Prefetch(context.Background(), tr, paths, 4); err != nil {
				t.Errorf("concurrent Prefetch: %v", err)
			}
		}()
	}
	wg.Wait()
}

// TestPrefetchDuplicateContentCountsHits: files with the same content (same cache key) are scanned once; the other copies
// count as hits, as they did when each copy went through Scan.
func TestPrefetchDuplicateContentCountsHits(t *testing.T) {
	tr := tree.NewMapTree(map[string]string{
		"src/a.ts": "import x from './x'\n",
		"src/b.ts": "import x from './x'\n",
		"src/c.ts": "import x from './x'\n",
	})
	c := New()
	if err := c.Prefetch(context.Background(), tr, []string{"src/a.ts", "src/b.ts", "src/c.ts"}, 4); err != nil {
		t.Fatal(err)
	}
	if c.Misses != 1 || c.Hits != 2 {
		t.Fatalf("misses=%d hits=%d, want 1 and 2", c.Misses, c.Hits)
	}
}

// TestPrefetchColdSkipsPerKeyStoreLookups: on a cold store, the batch lookup already found every key missing, so the
// Prefetch workers scan the files without a single-key store query each.
func TestPrefetchColdSkipsPerKeyStoreLookups(t *testing.T) {
	tr, paths := synthTree(50)
	c, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Prefetch(context.Background(), tr, paths, 8); err != nil {
		t.Fatal(err)
	}
	if c.Misses != 50 {
		t.Fatalf("misses=%d, want 50", c.Misses)
	}
	if c.getCalls != 0 {
		t.Fatalf("Prefetch ran %d single-key store queries after its batch lookup, want 0", c.getCalls)
	}
	// Scan of a file not prefetched still asks the store.
	if _, err := c.Scan(tree.NewMapTree(map[string]string{"z/new.ts": "export const z = 1\n"}), "z/new.ts"); err != nil {
		t.Fatal(err)
	}
	if c.getCalls != 1 {
		t.Fatalf("Scan of an unknown key: getCalls=%d, want 1", c.getCalls)
	}
}
