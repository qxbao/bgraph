package jvmdyn

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// ArtifactRoots names the host-local Maven, Gradle and Ivy artifact cache roots used to canonicalize and re-resolve
// external JVM artifact keys across machines (CI -> developer laptop portability).
type ArtifactRoots struct {
	M2     string // Maven local repository (e.g. ~/.m2/repository)
	Gradle string // Gradle user home (e.g. ~/.gradle)
	Ivy    string // Ivy cache home (e.g. ~/.ivy2)
}

// DefaultArtifactRoots resolves the local Maven, Gradle and Ivy cache roots from env (KEY=VALUE overrides) or the
// process environment and user home directory. Empty fields mean that root could not be resolved on this host.
func DefaultArtifactRoots(env []string) ArtifactRoots {
	home, _ := os.UserHomeDir()
	cleanDir := func(p string) string {
		if strings.TrimSpace(p) == "" {
			return ""
		}
		return filepath.Clean(p)
	}
	m2 := lookupEnv(env, "MAVEN_REPO_LOCAL")
	if m2 == "" && home != "" {
		m2 = filepath.Join(home, ".m2", "repository")
	}
	gradle := lookupEnv(env, "GRADLE_USER_HOME")
	if gradle == "" && home != "" {
		gradle = filepath.Join(home, ".gradle")
	}
	ivy := lookupEnv(env, "IVY_HOME")
	if ivy == "" && home != "" {
		ivy = filepath.Join(home, ".ivy2")
	}
	return ArtifactRoots{
		M2:     cleanDir(m2),
		Gradle: cleanDir(gradle),
		Ivy:    cleanDir(ivy),
	}
}

// CanonicalizeArtifact rewrites an absolute external artifact path into a portable logical key ("m2:<rel>",
// "gradle:<rel>", "ivy:<rel>") when it lives under a known cache root; paths outside all known roots stay cleaned
// absolute paths (fail-closed backwards compatibility).
func CanonicalizeArtifact(absPath string, roots ArtifactRoots) string {
	p := filepath.Clean(absPath)
	if p == "" {
		return ""
	}
	tryRoot := func(prefix, root string) (string, bool) {
		if root == "" {
			return "", false
		}
		root = filepath.Clean(root)
		if !under(p, root) {
			return "", false
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return "", false
		}
		rel = filepath.ToSlash(rel)
		if rel == "." || rel == "" || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
			return "", false
		}
		return prefix + rel, true
	}
	if k, ok := tryRoot("m2:", roots.M2); ok {
		return k
	}
	if k, ok := tryRoot("gradle:", roots.Gradle); ok {
		return k
	}
	if k, ok := tryRoot("ivy:", roots.Ivy); ok {
		return k
	}
	return p
}

// ResolveArtifact maps a recorded artifact key back to a local host path using roots. Portable keys ("m2:<rel>",
// "gradle:<rel>", "ivy:<rel>") fail closed when the corresponding root is unknown or the relative path is invalid.
// Legacy raw paths are returned as-is for backwards compatibility with older records.
func ResolveArtifact(key string, roots ArtifactRoots) (string, error) {
	resolve := func(prefix, root, rel string) (string, error) {
		if root == "" {
			return "", fmt.Errorf("cannot resolve %s artifact %q: local cache root is unknown", strings.TrimSuffix(prefix, ":"), key)
		}
		if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || (len(rel) > 1 && rel[1] == ':') {
			return "", fmt.Errorf("invalid portable artifact key %q", key)
		}
		cleaned := path.Clean(rel)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
			return "", fmt.Errorf("invalid portable artifact key %q", key)
		}
		joined := filepath.Join(filepath.Clean(root), filepath.FromSlash(cleaned))
		if !under(joined, root) {
			return "", fmt.Errorf("portable artifact key %q escapes cache root", key)
		}
		return joined, nil
	}
	switch {
	case strings.HasPrefix(key, "m2:"):
		return resolve("m2:", roots.M2, strings.TrimPrefix(key, "m2:"))
	case strings.HasPrefix(key, "gradle:"):
		return resolve("gradle:", roots.Gradle, strings.TrimPrefix(key, "gradle:"))
	case strings.HasPrefix(key, "ivy:"):
		return resolve("ivy:", roots.Ivy, strings.TrimPrefix(key, "ivy:"))
	}
	if runtime.GOOS == "windows" && strings.HasPrefix(key, "/") {
		return "", fmt.Errorf("unportable Unix artifact path %q on Windows", key)
	}
	return key, nil
}

// External artifacts (docs/dynamic-layer.md §9.9): the build-definition digest of the fingerprint does not see an external
// dependency that changes without a file change (a SNAPSHOT, a version range, a rewritten local repository). Each class record
// therefore lists the archives outside the repository and the JDK that its JVM loaded classes from or read (the resolved
// external class path as the agent observed it), with their size and SHA-1; at selection time every listed archive must still
// exist with the same content, otherwise the record is not usable.

// External returns the archives (absolute paths) outside the repository and outside the fork's JDK that fork f loaded classes
// from or read, and the reasons its record is incomplete because an external class-path entry cannot be checked (a class
// directory outside the repository).
func (m *Mapper) External(f *Fork) (paths []string, why []string) {
	seen := map[string]bool{}
	loaded := true
	add := func(p string) {
		p = filepath.Clean(p)
		if !loaded {
			// Read only, never a class source, and gone after the run: a temporary class-path manifest jar (surefire's
			// booter jar); the classes it points to are recorded with their own archives.
			if _, err := os.Stat(p); err != nil {
				return
			}
		}
		if p == "" || seen[p] || m.rel(p) != "" || f.JavaHome != "" && under(p, f.JavaHome) {
			return
		}
		seen[p] = true
		lp := strings.ToLower(p)
		if strings.HasSuffix(lp, ".jar") || strings.HasSuffix(lp, ".zip") {
			paths = append(paths, p)
			return
		}
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			why = append(why, "loads classes from a directory outside the repository: "+p)
		}
	}
	for _, c := range f.Classes {
		if lp := locationPath(c.Location); lp != "" {
			add(lp)
		}
	}
	loaded = false
	for _, r := range f.Reads {
		lr := strings.ToLower(r)
		if strings.HasSuffix(lr, ".jar") || strings.HasSuffix(lr, ".zip") {
			add(r)
		}
	}
	return paths, why
}

var artifactCache sync.Map // "path|size|mtime" → "size:sha1"

// ArtifactDigest returns "size:sha1" of file p (cached by path, size and modification time).
func ArtifactDigest(p string) (string, error) {
	st, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("%s is a directory", p)
	}
	key := fmt.Sprintf("%s|%d|%d", p, st.Size(), st.ModTime().UnixNano())
	if v, ok := artifactCache.Load(key); ok {
		return v.(string), nil
	}
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	d := fmt.Sprintf("%d:%s", st.Size(), hex.EncodeToString(h.Sum(nil)))
	artifactCache.Store(key, d)
	return d, nil
}

// ArtifactsUnchanged returns "" when every recorded artifact exists with its recorded digest, otherwise why not.
func ArtifactsUnchanged(arts map[string]string) string {
	return ArtifactsUnchangedWithRoots(arts, DefaultArtifactRoots(nil))
}

// ArtifactsUnchangedWithRoots is ArtifactsUnchanged using explicit local cache roots (m2:/gradle:/ivy:).
func ArtifactsUnchangedWithRoots(arts map[string]string, roots ArtifactRoots) string {
	for k, want := range arts {
		p, err := ResolveArtifact(k, roots)
		if err != nil {
			return err.Error()
		}
		got, err := ArtifactDigest(p)
		switch {
		case err != nil:
			return "external artifact " + k + " is missing"
		case got != want:
			return "external artifact " + k + " changed since the recording"
		}
	}
	return ""
}
