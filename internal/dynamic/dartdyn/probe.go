// Package dartdyn is bgraph's Dart and Flutter dynamic layer (docs/dynamic-layer.md §14):
// per-test-file recording via Dart VM coverage (`dart test --coverage`) and Flutter LCOV coverage
// (`flutter test --coverage`), with fail-closed runtime-I/O auditing, a Dart function/method body guard,
// a line-shift guard, and real `dart analyze` compile validation.
package dartdyn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/tree"
)

// Eco is the ecosystem name of the records this package produces.
const Eco = dart.Name

// CollectorID identifies the Dart/Flutter collector and record format. Bump it whenever what the collector observes or
// writes changes (never bump dynamic.Fingerprint's global prefix for one ecosystem).
const CollectorID = "dart-vm-cov-2"

// Runner names matching internal/eco/dart.
const (
	RunnerDart    = dart.RunnerDart
	RunnerFlutter = dart.RunnerFlutter
)

// ResolveDart resolves the Dart executable: cfg when set (relative to root if it has a path separator, else looked up on PATH),
// otherwise "dart" on PATH.
func ResolveDart(root, cfg string) (string, error) {
	return resolveExe(root, cfg, "dart")
}

// ResolveFlutter resolves the Flutter executable: cfg when set (relative to root if it has a path separator, else looked up on
// PATH), otherwise "flutter" on PATH.
func ResolveFlutter(root, cfg string) (string, error) {
	return resolveExe(root, cfg, "flutter")
}

func resolveExe(root, cfg, def string) (string, error) {
	if cfg == "" {
		p, err := exec.LookPath(def)
		if err != nil {
			return "", fmt.Errorf("%s not found on PATH: %w", def, err)
		}
		return p, nil
	}
	if strings.ContainsAny(cfg, `/\`) {
		p := cfg
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, filepath.FromSlash(p))
		}
		p = filepath.Clean(p)
		st, err := os.Stat(p)
		if err != nil {
			return "", fmt.Errorf("%s executable %s: %w", def, cfg, err)
		}
		if st.IsDir() {
			return "", fmt.Errorf("%s executable %s is a directory", def, cfg)
		}
		return p, nil
	}
	p, err := exec.LookPath(cfg)
	if err != nil {
		return "", fmt.Errorf("%s executable %q not found on PATH: %w", def, cfg, err)
	}
	return p, nil
}

// Probe is the cached toolchain version description of a dart or flutter executable.
type Probe struct {
	Exe     string
	Version string // normalized version line(s)
	OS      string
	Arch    string
}

type probeKey struct {
	exe   string
	mtime int64
	size  int64
}

// ProbeCache caches Dart and Flutter executable probes keyed by executable path, modification time and size.
type ProbeCache struct {
	mu   sync.Mutex
	seen map[probeKey]Probe
}

// GetDart probes the Dart executable exe (cached by path + mtime + size).
func (c *ProbeCache) GetDart(ctx context.Context, exe string) (Probe, error) {
	return c.get(ctx, exe, false)
}

// GetFlutter probes the Flutter executable exe (cached by path + mtime + size).
func (c *ProbeCache) GetFlutter(ctx context.Context, exe string) (Probe, error) {
	return c.get(ctx, exe, true)
}

func (c *ProbeCache) get(ctx context.Context, exe string, flutter bool) (Probe, error) {
	st, err := os.Stat(exe)
	if err != nil {
		return Probe{}, err
	}
	k := probeKey{exe: exe, mtime: st.ModTime().UnixNano(), size: st.Size()}
	c.mu.Lock()
	if p, ok := c.seen[k]; ok {
		c.mu.Unlock()
		return p, nil
	}
	c.mu.Unlock()

	p, err := runProbe(ctx, exe, flutter)
	if err != nil {
		return Probe{}, err
	}
	c.mu.Lock()
	if c.seen == nil {
		c.seen = map[probeKey]Probe{}
	}
	c.seen[k] = p
	c.mu.Unlock()
	return p, nil
}

func runProbe(ctx context.Context, exe string, flutter bool) (Probe, error) {
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"--version"}
	if flutter {
		// --machine prints JSON with stable fields; the human output has a relative age ("(3 weeks ago)") that changes daily.
		args = append(args, "--machine", "--suppress-analytics")
	}
	cmd := exec.CommandContext(pctx, exe, args...)
	if tmp, err := os.MkdirTemp("", "bgraph-dartprobe-"); err == nil {
		defer os.RemoveAll(tmp)
		cmd.Dir = tmp
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return Probe{}, fmt.Errorf("probe %s %s: %w (%s)", exe, strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	ver := ""
	if flutter {
		ver = parseFlutterMachine(out.String())
	}
	if ver == "" {
		ver = parseVersionOutput(out.String(), flutter)
	}
	if ver == "" {
		return Probe{}, fmt.Errorf("probe %s: empty version output", exe)
	}
	return Probe{Exe: exe, Version: ver, OS: runtime.GOOS, Arch: runtime.GOARCH}, nil
}

// parseFlutterMachine describes the toolchain from `flutter --version --machine` output by its stable fields only (framework
// version and revision, engine revision, channel, Dart SDK version), or returns "" when no JSON object with them is found.
func parseFlutterMachine(raw string) string {
	i := strings.Index(raw, "{")
	j := strings.LastIndex(raw, "}")
	if i < 0 || j < i {
		return ""
	}
	var v struct {
		FrameworkVersion  string `json:"frameworkVersion"`
		Channel           string `json:"channel"`
		FrameworkRevision string `json:"frameworkRevision"`
		EngineRevision    string `json:"engineRevision"`
		DartSdkVersion    string `json:"dartSdkVersion"`
	}
	if err := json.Unmarshal([]byte(raw[i:j+1]), &v); err != nil || v.FrameworkRevision == "" {
		return ""
	}
	return fmt.Sprintf("Flutter %s channel %s framework %s engine %s dart %s",
		v.FrameworkVersion, v.Channel, v.FrameworkRevision, v.EngineRevision, v.DartSdkVersion)
}

// relativeAge matches the relative age Flutter prints after a revision ("(3 weeks ago)"), which changes as time passes.
var relativeAge = regexp.MustCompile(`\s*\([^()]*\bago\)`)

func parseVersionOutput(raw string, flutter bool) string {
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if !flutter {
			if strings.Contains(l, "Dart SDK version:") {
				return l
			}
			lines = append(lines, l)
			continue
		}
		l = relativeAge.ReplaceAllString(l, "")
		if strings.HasPrefix(l, "Flutter ") || strings.HasPrefix(l, "Framework ") ||
			strings.HasPrefix(l, "Engine ") || strings.HasPrefix(l, "Tools ") {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		for _, l := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				return l
			}
		}
		return ""
	}
	if !flutter {
		return lines[0]
	}
	return strings.Join(lines, " | ")
}

// PackageEntry is one package resolved in .dart_tool/package_config.json.
type PackageEntry struct {
	Name            string `json:"name"`
	RootURI         string `json:"rootUri"`
	PackageURI      string `json:"packageUri"`
	LanguageVersion string `json:"languageVersion"`

	rootDir string // cleaned OS path of rootUri
	libDir  string // cleaned OS path of rootUri + packageUri
}

// PackageConfig is the parsed .dart_tool/package_config.json of a package or pub workspace.
type PackageConfig struct {
	Path          string
	ConfigVersion int            `json:"configVersion"`
	Packages      []PackageEntry `json:"packages"`
	byName        map[string]*PackageEntry
	sdkPins       map[string]string // sdkPinnedPackages -> exact version the Flutter SDK resolves
}

// LoadPackageConfig finds and reads .dart_tool/package_config.json for pkgDir, walking ancestors up to root (pub workspaces).
func LoadPackageConfig(root, pkgDir string) (*PackageConfig, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if ev, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = ev
	}
	rel := path.Clean(pkgDir)
	for {
		dir := absRoot
		if rel != "" && rel != "." {
			dir = filepath.Join(absRoot, filepath.FromSlash(rel))
		}
		cand := filepath.Join(dir, ".dart_tool", "package_config.json")
		if b, err := os.ReadFile(cand); err == nil {
			return parsePackageConfig(cand, b)
		}
		if rel == "" || rel == "." {
			break
		}
		next := path.Dir(rel)
		if next == rel {
			break
		}
		rel = next
	}
	return nil, errors.New("no .dart_tool/package_config.json found (run `dart pub get` or `flutter pub get`)")
}

func parsePackageConfig(file string, b []byte) (*PackageConfig, error) {
	var pc PackageConfig
	if err := json.Unmarshal(b, &pc); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if pc.ConfigVersion < 2 || len(pc.Packages) == 0 {
		return nil, fmt.Errorf("%s: unsupported or empty package_config.json (configVersion=%d)", file, pc.ConfigVersion)
	}
	pc.Path = file
	baseDir := filepath.Dir(file) // .../.dart_tool
	pc.byName = make(map[string]*PackageEntry, len(pc.Packages))
	for i := range pc.Packages {
		e := &pc.Packages[i]
		rootDir, err := resolveConfigURI(baseDir, e.RootURI)
		if err != nil {
			return nil, fmt.Errorf("%s: package %q rootUri %q: %w", file, e.Name, e.RootURI, err)
		}
		e.rootDir = rootDir
		pkgURI := e.PackageURI
		if pkgURI == "" {
			pkgURI = "."
		}
		libDir, err := resolveConfigURI(rootDir, pkgURI)
		if err != nil {
			return nil, fmt.Errorf("%s: package %q packageUri %q: %w", file, e.Name, e.PackageURI, err)
		}
		e.libDir = libDir
		pc.byName[e.Name] = e
	}
	pc.sdkPins = flutterSDKPins(&pc)
	return &pc, nil
}

// resolveConfigURI resolves a package_config.json URI (file:// or relative to baseDir) into a cleaned OS file path.
func resolveConfigURI(baseDir, raw string) (string, error) {
	if strings.HasPrefix(raw, "file://") {
		return fileURIToPath(raw)
	}
	u, err := url.PathUnescape(raw)
	if err != nil {
		return "", err
	}
	p := filepath.Join(baseDir, filepath.FromSlash(u))
	return filepath.Clean(p), nil
}

// fileURIToPath converts a file:// URI (Unix or Windows file:///C:/...) into a cleaned OS path.
func fileURIToPath(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Scheme != "file" {
		return "", fmt.Errorf("not a file URI: %q", raw)
	}
	p := u.Path
	// Windows file:///C:/path has a leading slash before the drive letter.
	if len(p) >= 3 && p[0] == '/' && ((p[1] >= 'A' && p[1] <= 'Z') || (p[1] >= 'a' && p[1] <= 'z')) && p[2] == ':' {
		p = p[1:]
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		p = "//" + u.Host + p
	}
	return filepath.Clean(filepath.FromSlash(p)), nil
}

// ResolvePackageURI resolves a `package:<name>/<subpath>` URI to a cleaned OS path using pc.
func (pc *PackageConfig) ResolvePackageURI(uri string) (string, bool) {
	if pc == nil {
		return "", false
	}
	rest, ok := strings.CutPrefix(uri, "package:")
	if !ok {
		return "", false
	}
	name, sub, ok := strings.Cut(rest, "/")
	if !ok || name == "" || sub == "" {
		return "", false
	}
	e := pc.byName[name]
	if e == nil {
		return "", false
	}
	u, err := url.PathUnescape(sub)
	if err != nil {
		return "", false
	}
	return filepath.Clean(filepath.Join(e.libDir, filepath.FromSlash(u))), true
}

// FingerprintLines returns deterministic lines describing every installed package in pc. A package outside the repository
// and outside the pub cache and the Flutter SDK (a path dependency such as ../shared) is described by a digest of its
// contents: coverage records only repository files, so without it an edit there would leave every record current.
func (pc *PackageConfig) FingerprintLines(root string) ([]string, error) {
	if pc == nil {
		return nil, nil
	}
	absRoot, _ := filepath.Abs(root)
	if ev, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = ev
	}
	lines := make([]string, 0, len(pc.Packages))
	for _, e := range pc.Packages {
		loc, err := normalizePkgRoot(absRoot, e.Name, e.rootDir)
		if err != nil {
			return nil, fmt.Errorf("package %s: %w", e.Name, err)
		}
		lines = append(lines, fmt.Sprintf("pkg:%s=%s@%s", e.Name, loc, e.LanguageVersion))
	}
	slices.Sort(lines)
	return lines, nil
}

func normalizePkgRoot(absRoot, name, dir string) (string, error) {
	cand := dir
	if ev, err := filepath.EvalSymlinks(dir); err == nil {
		cand = ev
	}
	if absRoot != "" {
		if rel, err := filepath.Rel(absRoot, cand); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "repo:" + filepath.ToSlash(rel), nil
		}
	}
	s := filepath.ToSlash(cand)
	parts := strings.Split(strings.Trim(s, "/"), "/")
	if immutablePackageDir(name, parts) {
		// Pub cache entries are immutable per version (hosted/<host>/<name>-<version>, git/<repo>-<sha>) and Flutter SDK
		// packages follow the Flutter revision: the versioned directory names them.
		if len(parts) >= 2 {
			return "ext:" + parts[len(parts)-2] + "/" + parts[len(parts)-1], nil
		}
		return "ext:" + s, nil
	}
	sum, err := dirDigest(cand)
	if err != nil {
		return "", fmt.Errorf("path dependency outside the repository %s: %w", s, err)
	}
	return "path:" + sum, nil
}

// flutterSDKPackages are the packages the Flutter SDK ships (packages/<name>, bin/cache/pkg/<name>).
var flutterSDKPackages = map[string]bool{
	"flutter": true, "flutter_test": true, "flutter_driver": true, "flutter_localizations": true, "flutter_web_plugins": true,
	"flutter_goldens": true, "integration_test": true, "fuchsia_remote_debug_protocol": true, "sky_engine": true,
}

var gitCacheEntry = regexp.MustCompile(`-[0-9a-f]{40}$`)

// immutablePackageDir reports whether the package directory (path segments) is a pub cache entry or a Flutter SDK package.
func immutablePackageDir(name string, parts []string) bool {
	n := len(parts)
	if n >= 3 && parts[n-3] == "hosted" && strings.HasPrefix(parts[n-1], name+"-") {
		return true
	}
	for i := 0; i+1 < n; i++ {
		if parts[i] == "git" && gitCacheEntry.MatchString(parts[i+1]) {
			return true
		}
	}
	return flutterSDKPackageDir(name, parts)
}

// flutterSDKPackageDir reports whether the package directory (path segments) is the Flutter SDK's own copy of package name.
func flutterSDKPackageDir(name string, parts []string) bool {
	n := len(parts)
	return flutterSDKPackages[name] && n >= 2 && parts[n-1] == name &&
		(parts[n-2] == "packages" || n >= 4 && parts[n-4] == "bin" && parts[n-3] == "cache" && parts[n-2] == "pkg")
}

// frameworkPackages are the Flutter SDK packages a widget test runs on. Their transitive audit would always fail: the framework
// itself defines rootBundle/AssetBundle and uses dart:io. Their reads are of the app's declared assets, fonts and goldens, which
// the layer covers elsewhere: a changed asset or other non-Dart file refuses narrowing (Guard), a declared asset is a
// <flutter-assets> edge that keeps the tests reaching it (Tainted), and repository code naming rootBundle, AssetBundle or a
// golden comparator is caught by flutterAssetIdents. flutter_driver, integration_test and flutter_goldens stay audited.
var frameworkPackages = map[string]bool{
	"flutter": true, "flutter_test": true, "flutter_localizations": true, "flutter_web_plugins": true, "sky_engine": true,
}

// FrameworkPackage reports whether package name resolves to the Flutter SDK's own copy of a framework package (not a path or
// pub cache package that merely uses the name), or to the pub.dev copy of an SDK-pinned package in the exact version the
// SDK resolves.
func (pc *PackageConfig) FrameworkPackage(name string) bool {
	if pc == nil || !frameworkPackages[name] && !sdkPinnedPackages[name] {
		return false
	}
	e := pc.byName[name]
	if e == nil {
		return false
	}
	dir := e.rootDir
	if ev, err := filepath.EvalSymlinks(dir); err == nil {
		dir = ev
	}
	if frameworkPackages[name] {
		return flutterSDKPackageDir(name, strings.Split(strings.Trim(filepath.ToSlash(dir), "/"), "/"))
	}
	// An SDK-pinned package: the pub.dev copy of exactly the version the Flutter SDK resolves.
	want := pc.sdkPins[name]
	parts := strings.Split(strings.Trim(filepath.ToSlash(dir), "/"), "/")
	n := len(parts)
	return want != "" && n >= 3 && parts[n-3] == "hosted" && (parts[n-2] == "pub.dev" || parts[n-2] == "pub.dartlang.org") &&
		parts[n-1] == name+"-"+want
}

// flutterSDKPins returns the exact versions the Flutter SDK resolves for sdkPinnedPackages, read from the SDK's own lockfile
// (<sdk>/pubspec.lock, a pub workspace since Flutter 3.29) or, for older SDKs, from the exact pins in
// <sdk>/packages/flutter_test/pubspec.yaml. Only a hosted pub.dev entry counts. Nil when flutter_test is not the SDK's copy.
func flutterSDKPins(pc *PackageConfig) map[string]string {
	if !pc.FrameworkPackage("flutter_test") {
		return nil
	}
	ftDir := pc.byName["flutter_test"].rootDir
	if ev, err := filepath.EvalSymlinks(ftDir); err == nil {
		ftDir = ev
	}
	pins := map[string]string{}
	if b, err := os.ReadFile(filepath.Join(ftDir, "..", "..", "pubspec.lock")); err == nil {
		var name, version, source, url string
		flush := func() {
			if sdkPinnedPackages[name] && source == "hosted" && (url == "https://pub.dev" || url == "https://pub.dartlang.org") {
				pins[name] = version
			}
			name, version, source, url = "", "", "", ""
		}
		for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
			trimmed := strings.TrimSpace(line)
			indent := len(line) - len(strings.TrimLeft(line, " "))
			key, val, _ := strings.Cut(trimmed, ":")
			val = strings.Trim(strings.TrimSpace(val), `"'`)
			switch {
			case trimmed == "" || strings.HasPrefix(trimmed, "#"):
			case indent == 0:
				flush()
			case indent == 2:
				flush()
				name = key
			case indent == 4 && key == "version":
				version = val
			case indent == 4 && key == "source":
				source = val
			case indent == 6 && key == "url":
				url = val
			}
		}
		flush()
	}
	if len(pins) > 0 {
		return pins
	}
	b, err := os.ReadFile(filepath.Join(ftDir, "pubspec.yaml"))
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		if !strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "   ") {
			continue
		}
		key, val, ok := strings.Cut(strings.TrimSpace(line), ":")
		val, _, _ = strings.Cut(val, "#")
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		if ok && sdkPinnedPackages[key] && exactVersion.MatchString(val) {
			pins[key] = val
		}
	}
	return pins
}

var exactVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?$`)

// benignExternalFiles are single files of pub.dev packages (package name -> paths under the package root) that import dart:io
// or dart:isolate only to construct values, never to read a file or run a process. mockito's platform dummies build a
// ProcessResult and an Isolate as default stub results; mockito.dart reaches the file through a conditional import, so without
// the exemption every test using mockito is incomplete. The rest of the package is audited as usual.
var benignExternalFiles = map[string][]string{
	"mockito": {"lib/src/platform_dummies_vm.dart"},
}

// BenignExternalFile reports whether abs is one of benignExternalFiles in a package that package_config.json resolves to a
// pub.dev cache entry (hosted/pub.dev/<name>-<version>).
func (pc *PackageConfig) BenignExternalFile(abs string) bool {
	if pc == nil {
		return false
	}
	abs = filepath.Clean(abs)
	for name, rels := range benignExternalFiles {
		e := pc.byName[name]
		if e == nil {
			continue
		}
		parts := strings.Split(strings.Trim(filepath.ToSlash(e.rootDir), "/"), "/")
		n := len(parts)
		if n < 3 || parts[n-3] != "hosted" || parts[n-2] != "pub.dev" && parts[n-2] != "pub.dartlang.org" ||
			!strings.HasPrefix(parts[n-1], name+"-") {
			continue
		}
		for _, rel := range rels {
			if abs == filepath.Join(e.rootDir, filepath.FromSlash(rel)) {
				return true
			}
		}
	}
	return false
}

// sdkPinnedPackages are pub.dev packages flutter_test itself depends on, exempt from the transitive audit only in the exact
// version the Flutter SDK resolves (see FrameworkPackage). leak_tracker imports dart:io for the process RSS and dart:isolate
// for VM-service heap queries; it reads no repository file. Flutter's recommended test/flutter_test_config.dart imports
// leak_tracker_flutter_testing, so without the exemption every record of such a repository is incomplete.
var sdkPinnedPackages = map[string]bool{
	"leak_tracker": true, "leak_tracker_flutter_testing": true, "leak_tracker_testing": true,
}

// Limits of dirDigest: a path dependency larger than this is refused rather than hashed on every selection.
const (
	maxDigestFiles = 20000
	maxDigestBytes = 256 << 20
)

// dirDigest hashes the relative path and contents of every regular file under dir, skipping .dart_tool, .git and build.
// A symbolic link, an unreadable entry or a tree over the limits is an error.
func dirDigest(dir string) (string, error) {
	h := sha256.New()
	files, total := 0, int64(0)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && (d.Name() == ".dart_tool" || d.Name() == ".git" || d.Name() == "build") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", p)
		}
		files++
		if files > maxDigestFiles {
			return fmt.Errorf("more than %d files", maxDigestFiles)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		total += int64(len(b))
		if total > maxDigestBytes {
			return fmt.Errorf("more than %d bytes", maxDigestBytes)
		}
		rel, _ := filepath.Rel(dir, p)
		sum := sha256.Sum256(b)
		fmt.Fprintf(h, "%s\x00%x\n", filepath.ToSlash(rel), sum)
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// EnvParts builds the interpreter/package lines and runner-config file digests for package pkgDir.
func EnvParts(dartProbe Probe, flutterProbe *Probe, root, pkgDir string, pc *PackageConfig, t tree.Tree) ([]string, map[string]string, error) {
	interp := []string{
		"os=" + dartProbe.OS,
		"arch=" + dartProbe.Arch,
		"dart=" + dartProbe.Version,
	}
	if flutterProbe != nil && flutterProbe.Version != "" {
		interp = append(interp, "flutter="+flutterProbe.Version)
	}
	if opts := os.Getenv("DART_VM_OPTIONS"); opts != "" {
		interp = append(interp, "env:DART_VM_OPTIONS="+opts)
	}
	pkgs, err := pc.FingerprintLines(root)
	if err != nil {
		return nil, nil, err
	}
	interp = append(interp, pkgs...)

	files := map[string]string{}
	if t != nil {
		add := func(p string) {
			if t.Has(p) {
				files[p] = t.Key(p)
			}
		}
		// Package-local and ancestor runner/build configs (dart_test.yaml, build*.yaml, l10n.yaml, melos.yaml, pubspec_overrides.yaml).
		dir := path.Clean(pkgDir)
		if dir == "" {
			dir = "."
		}
		for {
			for _, name := range []string{"dart_test.yaml", "l10n.yaml", "melos.yaml", "pubspec_overrides.yaml", "build.yaml"} {
				p := name
				if dir != "." {
					p = dir + "/" + name
				}
				add(p)
			}
			if dir == "." {
				break
			}
			next := path.Dir(dir)
			if next == dir {
				break
			}
			dir = next
		}
		// Include any build.<name>.yaml at pkgDir.
		prefix := ""
		if pkgDir != "" && pkgDir != "." {
			prefix = path.Clean(pkgDir) + "/"
		}
		for _, f := range t.Files() {
			if strings.HasPrefix(f, prefix) {
				rest := strings.TrimPrefix(f, prefix)
				if !strings.Contains(rest, "/") && strings.HasPrefix(rest, "build.") && strings.HasSuffix(rest, ".yaml") && strings.Count(rest, ".") == 2 {
					files[f] = t.Key(f)
				}
			}
		}
	}
	return interp, files, nil
}

// Fingerprint computes the environment fingerprint for Dart/Flutter package pkgDir at tree t (docs/dynamic-layer.md §14.5).
func Fingerprint(dartProbe Probe, flutterProbe *Probe, root, pkgDir string, t tree.Tree) (string, *PackageConfig, error) {
	if dartProbe.Version == "" {
		return "", nil, errors.New("dart toolchain version unavailable")
	}
	pc, err := LoadPackageConfig(root, pkgDir)
	if err != nil {
		return "", nil, err
	}
	interp, files, err := EnvParts(dartProbe, flutterProbe, root, pkgDir, pc, t)
	if err != nil {
		return "", nil, err
	}
	return dynamic.Fingerprint(CollectorID, interp, files), pc, nil
}
