package jvm

import (
	"bytes"
	"path"
	"strings"

	"github.com/qxbao/bgraph/internal/model"
)

// IsTestSourcePath reports whether repo-relative path p is a Java or Kotlin test source path
// whose string literals JVM analysis inspects for cross-module fixture/file references.
// It is a strict superset of internal/eco/jvm's testSource(rel) for .java and .kt files so
// scancache.Prefetch skips main production sources (e.g. src/main/java) while caching all test sources.
func IsTestSourcePath(p string) bool {
	ext := path.Ext(p)
	if ext != ".java" && ext != ".kt" {
		return false
	}
	dir := path.Dir(p)
	if dir == "." || dir == "" {
		return false
	}
	prevSrc := false
	for rest := dir; rest != ""; {
		seg, after, found := strings.Cut(rest, "/")
		if seg == "test" || seg == "it" {
			return true
		}
		if prevSrc {
			ls := strings.ToLower(seg)
			if ls == "it" || strings.Contains(ls, "test") {
				return true
			}
		}
		prevSrc = seg == "src"
		if !found {
			break
		}
		rest = after
	}
	return false
}

// ExtractPathLiterals lexes Java/Kotlin/Groovy/Scala source b (comments, "..." / '...' strings
// with escapes, """ text blocks) and returns literal contents holding a path separator and no line break.
func ExtractPathLiterals(b []byte) []string {
	if !bytes.ContainsAny(b, `"'`) {
		return nil
	}
	var out []string
	keep := func(s []byte) {
		if len(s) > 1 && len(s) < 512 && bytes.ContainsAny(s, `/\`) && !bytes.ContainsAny(s, "\n\r") {
			out = append(out, string(s))
		}
	}
	n := len(b)
	for i := 0; i < n; {
		c := b[i]
		switch {
		case c == '/' && i+1 < n && b[i+1] == '/':
			for i < n && b[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && b[i+1] == '*':
			j := bytes.Index(b[i+2:], []byte("*/"))
			if j < 0 {
				return out
			}
			i += j + 4
		case c == '"' && i+2 < n && b[i+1] == '"' && b[i+2] == '"':
			j := bytes.Index(b[i+3:], []byte(`"""`))
			if j < 0 {
				return out
			}
			keep(b[i+3 : i+3+j])
			i += j + 6
		case c == '"' || c == '\'':
			j := i + 1
			for j < n && b[j] != c && b[j] != '\n' {
				if b[j] == '\\' {
					j++
				}
				j++
			}
			if j < n && b[j] == c {
				keep(b[i+1 : j])
			}
			i = j + 1
		default:
			i++
		}
	}
	return out
}

// ScanPathLiterals wraps ExtractPathLiterals as a cacheable ScanResult for Java/Kotlin test sources.
func ScanPathLiterals(b []byte) model.ScanResult {
	lits := ExtractPathLiterals(b)
	if len(lits) == 0 {
		return model.ScanResult{}
	}
	return model.ScanResult{JVM: &model.JVMScan{Strings: lits}}
}
