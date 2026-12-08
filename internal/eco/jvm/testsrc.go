package jvm

import (
	"context"
	"path"
	"strings"
	"sync"

	"github.com/qxbao/bgraph/internal/eco"
	jvmscan "github.com/qxbao/bgraph/internal/scan/jvm"
	"github.com/qxbao/bgraph/internal/tree"
)

// Tests read files of other modules through literal relative paths (new File("../core/src/test/resources/x.json")): the
// surefire basedir and Gradle's default test workingDir are the module directory. The string literals of test sources that
// resolve to an existing file or directory the module does not own are dependencies of the module. Paths assembled at run time
// (concatenation, System.getProperty, Paths.get with variables) are not seen.

// testSourceExts are the Java/Kotlin source files prefetched directly for path literals (.scala and .groovy go through scancache).
var testSourceExts = map[string]bool{".java": true, ".kt": true}

// testSource: rel (relative to the directory of a Maven, Gradle or sbt unit) is a source file of a test source set:
// src/test*/**, src/*Test/** (Kotlin Multiplatform jvmTest, commonTest, Android androidTest), src/it/**, src/testFixtures/**.
// Mill units go through unitTestSource: their test sources are in the module's test object directories.
func testSource(rel string) bool {
	if !isLiteralSourceExt(path.Ext(rel)) {
		return false
	}
	r, ok := strings.CutPrefix(rel, "src/")
	if !ok {
		return false
	}
	set, _, ok := strings.Cut(r, "/")
	if !ok {
		return false
	}
	ls := strings.ToLower(set)
	return ls == "it" || strings.Contains(ls, "test")
}

// batchPrefetcher is implemented by *scancache.Cache so JVM test literal prefetching
// batches SQLite lookups into a single query when Analyze is called directly.
type batchPrefetcher interface {
	Prefetch(ctx context.Context, t tree.Tree, paths []string, workers int) error
}

// pathLiterals returns the string literals of source file p that may be paths (they hold '/' or '\').
// When sc is provided and supports p (scancache caches Java/Kotlin test sources durably in SQLite),
// results are read through sc; otherwise falls back to the in-memory e.lits cache.
func (e *Eco) pathLiterals(t tree.Tree, sc eco.Scanner, p string) []string {
	if sc != nil {
		if res, err := sc.Scan(t, p); err == nil {
			if res.JVM != nil {
				return res.JVM.Strings
			}
			return nil
		}
	}
	key := t.Key(p)
	if key != "" {
		key += path.Ext(p)
		e.mu.Lock()
		v, ok := e.lits[key]
		e.mu.Unlock()
		if ok {
			return v
		}
	}
	b, err := t.Read(p)
	var v []string
	if err == nil {
		v = jvmscan.ExtractPathLiterals(b)
	}
	if key != "" {
		e.mu.Lock()
		if e.lits == nil {
			e.lits = map[string][]string{}
		}
		e.lits[key] = v
		e.mu.Unlock()
	}
	return v
}

// prefetchLiterals computes pathLiterals for every Java/Kotlin test source under a unit directory in parallel,
// delegating to sc's batched Prefetch when available so warm caches do zero disk reads.
func (e *Eco) prefetchLiterals(ctx context.Context, t tree.Tree, sc eco.Scanner, units []*unit) {
	dirs := map[string]bool{}
	for _, u := range units {
		dirs[u.dir] = true
	}
	var files []string
	for _, f := range t.Files() {
		if !testSourceExts[path.Ext(f)] || skipFile(f) {
			continue
		}
		// Match src/<test-set>/** as well as Mill's test/** and it/** under any unit directory.
		d, rel := ".", f
		switch {
		case strings.HasPrefix(f, "src/"), strings.HasPrefix(f, "test/"), strings.HasPrefix(f, "it/"):
		default:
			if i := strings.Index(f, "/src/"); i >= 0 {
				d, rel = f[:i], f[i+1:]
			} else if i := strings.Index(f, "/test/"); i >= 0 {
				d, rel = f[:i], f[i+1:]
			} else if i := strings.Index(f, "/it/"); i >= 0 {
				d, rel = f[:i], f[i+1:]
			} else {
				continue
			}
		}
		if dirs[d] && testSource(rel) {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return
	}
	if pf, ok := sc.(batchPrefetcher); ok {
		_ = pf.Prefetch(ctx, t, files, 16)
		return
	}
	const workers = 16
	ch := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range ch {
				e.pathLiterals(t, sc, f)
			}
		}()
	}
	for _, f := range files {
		ch <- f
	}
	close(ch)
	wg.Wait()
}

// scanPathLiterals lexes Java/Kotlin/Groovy/Scala source b and returns path-like string literals.
func scanPathLiterals(b []byte) []string {
	return jvmscan.ExtractPathLiterals(b)
}

// literalTarget resolves literal s against directory base: the repo-relative path it names, ok=false when it is absolute, a URL,
// interpolated, or leaves the repository.
func literalTarget(s, base string) (string, bool) {
	s = strings.ReplaceAll(s, `\\`, "/")
	s = strings.ReplaceAll(s, `\`, "/")
	if strings.HasPrefix(s, "/") || len(s) > 1 && s[1] == ':' || strings.Contains(s, "$") || strings.ContainsAny(s, "*?%{}<>|\"") {
		return "", false
	}
	tg := path.Join(base, s)
	if tg == ".." || strings.HasPrefix(tg, "../") {
		return "", false
	}
	return tg, true
}

// isLiteralSourceExt: the path literals of test sources with this extension are dependencies (.java/.kt read directly,
// .scala/.groovy through the scan cache).
func isLiteralSourceExt(ext string) bool {
	return testSourceExts[ext] || ext == ".scala" || ext == ".groovy"
}
