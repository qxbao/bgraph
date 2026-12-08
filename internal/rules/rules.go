// Package rules reads bgraph.toml (docs/configuration.md): user-declared rules and declarations of generated-code outputs.
//
// Strict decoding: unknown keys are an error. A bgraph.toml error is NEVER ignored; callers widen to full (user_rule).
package rules

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/glob"

	"github.com/pelletier/go-toml/v2"
)

// FileName is the name of the rules file at the repo root.
const FileName = "bgraph.toml"

// DefaultMaxChanged is the default threshold on the number of changed files; beyond it a full run is used.
const DefaultMaxChanged = 5000

// Rule is a [[rule]]. AffectsAll/AffectsNone/Affects are mutually exclusive.
type Rule struct {
	Index       int // order in the file, from 0
	Paths       []*glob.Pattern
	RawPaths    []string
	AffectsAll  bool
	AffectsNone bool
	Affects     []string // project directory or test glob
	Reason      string
}

// Generated is a [[generated]]: an ignored output that code imports.
type Generated struct {
	Outputs, Sources       []*glob.Pattern
	RawOutputs, RawSources []string
	Owner                  string
}

// Config is a [[config]]: the user's description of runner-config keys whose value is computed in code, which bgraph
// cannot read and therefore widens on (config_is_code). A declaration replaces that widening for the named keys of one
// config file. It is a user assertion: a wrong declaration can make bgraph skip a test that depends on the change (the
// same trust as affects = "none"), so every field is explicit and a reason is required.
type Config struct {
	Index    int
	File     string   // repo-relative runner config file (vitest.config.ts, jest.config.js...)
	Replaces []string // computed keys this declaration describes (see ConfigKeys)
	// Alias (vite semantics: spec == key or starts with key + "/" → target + rest) and AliasRegex (jest moduleNameMapper
	// semantics: full-match regex → target with $1..$9). Both empty with an alias key replaced: the computed alias only
	// redirects to what normal package resolution (workspace package.json exports/main) finds.
	Alias      map[string]string
	AliasRegex map[string]string
	// Tests: test-file globs (repo-relative) for replaced test-pattern keys; empty → bgraph's default test-file detection
	// finds every test.
	Tests       []*glob.Pattern
	RawTests    []string
	Sources     []string // helper files that compute the keys: their unresolved imports are described by this declaration
	IgnorePaths []string // path literals in the config that belong to the computation, not inputs of every test
	Reason      string
}

// Dynamic is a [[dynamic]]: the user's description of what the dynamic imports (importlib.import_module(name), __import__(name),
// non-literal sys.path edits...) of one file can load. Without it bgraph cannot know and treats any change in the project as a
// possible target. Like [[config]] it narrows the selection on the user's word: a reason is required. The Python and Ruby
// ecosystems consume it (Ruby: computed require/load/autoload sites; sys_path_only does not apply).
type Dynamic struct {
	Index       int
	File        string // repo-relative file containing the dynamic sites
	Lines       []int  // only these sites; empty: every dynamic site of the file
	Loads       []*glob.Pattern
	RawLoads    []string
	None        bool // the sites load nothing from the repo
	SysPathOnly bool // the declaration covers only the sys.path sites of the file
	Reason      string
}

// RubyAutoload declares Ruby files reached through ordinary constant lookup or modeled loads.
type RubyAutoload struct {
	Paths  []*glob.Pattern
	Reason string
}

// Config keys a [[config]] may replace, by kind.
var (
	AliasKeys       = []string{"alias", "moduleNameMapper"}
	TestPatternKeys = []string{"include", "testMatch", "testRegex"}
	ProjectKeys     = []string{"projects", "workspace"}
)

// ConfigKeys are all the keys a [[config]] may replace.
var ConfigKeys = slices.Concat(AliasKeys, TestPatternKeys, ProjectKeys)

// Options holds the optional knobs.
type Options struct {
	MaxChanged int
	// NestedGlobalInputs: NestedGlobalFull (default) or NestedGlobalSubtree (docs/configuration.md, [options]).
	NestedGlobalInputs string
	// Order: OrderAlpha (default) or OrderFailFast ([options] order).
	Order string
	// StripCoverage: strip repo-wide coverage gates (--no-cov, --coverage=false) on narrowed non-full plans.
	StripCoverage bool
	// RustRunner: "", RustRunnerAuto, RustRunnerCargo or RustRunnerNextest.
	RustRunner string
	// PythonLauncher: "", PythonLauncherPython, PythonLauncherUV or PythonLauncherPoetry.
	PythonLauncher string
}

// Values of [options] order and --order.
const (
	OrderAlpha    = "alpha"
	OrderFailFast = "fail-fast"
)

// NormalizeOrder validates and canonicalizes a test ordering mode ("", "alpha", "fail-fast", or "fail_fast").
func NormalizeOrder(s string) (string, bool) {
	switch strings.TrimSpace(s) {
	case "":
		return "", true
	case OrderAlpha:
		return OrderAlpha, true
	case OrderFailFast, "fail_fast":
		return OrderFailFast, true
	}
	return "", false
}

// TestOrder returns the configured test ordering mode (OrderAlpha when f is nil or unset).
func (f *File) TestOrder() string {
	if f == nil || f.Options.Order == "" {
		return OrderAlpha
	}
	return f.Options.Order
}

// Values of [options] nested_global_inputs.
const (
	// NestedGlobalFull: a file of the global widening table selects the full suite wherever it lies (default).
	NestedGlobalFull = "full"
	// NestedGlobalSubtree: a global input below the repository root (except CI definitions) widens only to the subtree of its
	// project or directory (narrowing: see docs/configuration.md).
	NestedGlobalSubtree = "subtree"
)

// Values of [options] rust_runner.
const (
	RustRunnerAuto    = "auto"
	RustRunnerCargo   = "cargo"
	RustRunnerNextest = "nextest"
)

// Values of [options] python_launcher and [runner_launcher].
const (
	PythonLauncherPython = "python"
	PythonLauncherUV     = "uv"
	PythonLauncherPoetry = "poetry"
)

// NestedGlobal returns the configured nested_global_inputs mode (NestedGlobalFull when f is nil or the key is not set).
func (f *File) NestedGlobal() string {
	if f == nil || f.Options.NestedGlobalInputs == "" {
		return NestedGlobalFull
	}
	return f.Options.NestedGlobalInputs
}

// StripCoverage returns the configured [options] strip_coverage setting (false when f is nil or unset).
func (f *File) StripCoverage() bool {
	return f != nil && f.Options.StripCoverage
}

// RustRunner returns the configured [options] rust_runner ("" when f is nil or the key is not set).
func (f *File) RustRunner() string {
	if f == nil {
		return ""
	}
	return f.Options.RustRunner
}

// PythonLauncher returns the configured [options] python_launcher ("" when f is nil or the key is not set).
func (f *File) PythonLauncher() string {
	if f == nil {
		return ""
	}
	return f.Options.PythonLauncher
}

// Index is the [index] table.
type Index struct {
	// Exclude: files that are not analyzed (vendored third-party trees...). They stay in the trees as plain leaf files: imports of
	// analyzed files still resolve to them and their changes still reach those importers, but they contribute no project, test
	// unit, import or unresolved import, and a changed excluded file that no analyzed file depends on selects nothing.
	Exclude    []*glob.Pattern
	RawExclude []string
	Reason     string
}

// Excluded reports whether p matches [index] exclude (false when f is nil).
func (f *File) Excluded(p string) bool {
	if f == nil {
		return false
	}
	for _, g := range f.Index.Exclude {
		if g.Match(p) {
			return true
		}
	}
	return false
}

// HasExclude reports whether [index] exclude lists at least one pattern.
func (f *File) HasExclude() bool { return f != nil && len(f.Index.Exclude) > 0 }

// DynamicEcosystems are the ecosystems with a dynamic layer (docs/dynamic-layer.md).
var DynamicEcosystems = []string{"python", "node", "jvm", "dotnet", "ruby", "php", "go", "rust", "dart", "elixir"}

// DynamicLayer is the [dynamic_layer] table: the dynamic layer (docs/dynamic-layer.md), off by default. It is a table of its own,
// not [dynamic], because [[dynamic]] is already the array of dynamic-import declarations and TOML cannot hold both.
type DynamicLayer struct {
	// Ecosystems narrowed by recorded dependencies (subset of DynamicEcosystems). Empty: the layer is off unless the caller
	// enables it (bgraph --dynamic).
	Ecosystems []string
	// Python: the interpreter used by `bgraph record` and for the environment fingerprint at selection time. A path with a
	// separator is relative to the repo root; a bare name is looked up on PATH. Empty: "python".
	Python string
	// Node: the node executable used by `bgraph record` and for the Node environment fingerprint (same rules as Python).
	// Empty: "node".
	Node string
	// Ruby: the Ruby executable used by `bgraph record` and for the Ruby environment fingerprint (same rules as Python; its
	// directory is put first on PATH for the recorded test processes). Empty: "ruby".
	Ruby string
	// PHP: the PHP executable used by `bgraph record` (it must load Xdebug 3) and, at selection time, for the PHP environment
	// fingerprint and the tokenizer cross-check of the function-level refinement (same rules as Python). Empty: "php".
	PHP string
	// Go: the go command used by `bgraph record` and, at selection time, for the Go environment fingerprint (same rules as
	// Python). Empty: "go".
	Go string
	// Cargo: the cargo command used by `bgraph record` and, at selection time, for the Rust environment fingerprint (same rules
	// as Python). Empty: "cargo".
	Cargo string
	// Dart: the dart executable used by `bgraph record --eco dart`, the Dart environment fingerprint, and the compile check
	// (same rules as Python). Empty: "dart".
	Dart string
	// Flutter: the flutter executable used by `bgraph record --eco dart` and the environment fingerprint for Flutter packages
	// (same rules as Python). Empty: "flutter".
	Flutter string
	// Elixir: the elixir executable used by `bgraph record --eco elixir`, the Elixir environment fingerprint, and
	// Code.string_to_quoted/2 AST verification (same rules as Python). Empty: "elixir".
	Elixir string
	// TrustNativeEnv: native extension modules installed in the environment (not CPython's own) do not make a record
	// incomplete; the environment fingerprint covers their versions.
	TrustNativeEnv bool
}

// Precision is the [precision] table: optional static-analysis precision knobs (docs/configuration.md).
type Precision struct {
	// SemanticNoop enables the pure-Go fail-closed semantic no-op diff filter, which skips modified
	// source/test files proven to have only comment or formatting changes. Off by default (opt-in via
	// bgraph.toml [precision] semantic_noop = true or CLI --skip-noop).
	SemanticNoop bool
	// IgnoreLineShifts lets the semantic no-op diff filter skip comment/formatting-only edits even when token
	// line numbers shift. Off by default to protect tests that assert stack-trace line numbers (runtime.Caller,
	// Rust line!(), JS Error.stack).
	IgnoreLineShifts bool
	// BarrelNarrowing lets JS/TS pure re-export barrels narrow runtime named imports directly to their leaf
	// modules even when package.json does not declare "sideEffects": false. Pure type-only imports narrow safely
	// without this setting. Off by default.
	BarrelNarrowing bool
}

// SemanticNoop reports whether [precision] semantic_noop is enabled (false when f is nil).
func (f *File) SemanticNoop() bool { return f != nil && f.Precision.SemanticNoop }

// IgnoreLineShifts reports whether [precision] ignore_line_shifts is enabled (false when f is nil).
func (f *File) IgnoreLineShifts() bool { return f != nil && f.Precision.IgnoreLineShifts }

// BarrelNarrowing reports whether [precision] barrel_narrowing is enabled (false when f is nil).
func (f *File) BarrelNarrowing() bool { return f != nil && f.Precision.BarrelNarrowing }

// File is the validated content of bgraph.toml.
type File struct {
	Rules        []Rule
	Generated    []Generated
	Configs      []Config
	Dynamics     []Dynamic
	RubyAutoload []RubyAutoload
	Options      Options
	Index        Index        // [index]
	Dynamic      DynamicLayer // [dynamic_layer]
	Lockfile     Lockfile     // [lockfile]
	Precision    Precision    // [precision]
	// RunnerArgs, RunnerEnv and RunnerLauncher: [runner_args], [runner_env] and [runner_launcher], by "<runner>" or
	// "<runner>@<project directory>" (see bgraph.Options.RunnerArgs).
	RunnerArgs     map[string][]string
	RunnerEnv      map[string][]string
	RunnerLauncher map[string]string
	Path           string // path of the file read; empty if there is no file
}

// RunnerLauncherTable returns [runner_launcher] (nil when f is nil).
func (f *File) RunnerLauncherTable() map[string]string {
	if f == nil {
		return nil
	}
	return f.RunnerLauncher
}

// RunnerArgsTable returns [runner_args] (nil when f is nil).
func (f *File) RunnerArgsTable() map[string][]string {
	if f == nil {
		return nil
	}
	return f.RunnerArgs
}

// RunnerEnvTable returns [runner_env] (nil when f is nil).
func (f *File) RunnerEnvTable() map[string][]string {
	if f == nil {
		return nil
	}
	return f.RunnerEnv
}

var (
	runnerNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// ValidRunnerName reports whether s is a runner name (go, pytest, node-test...).
func ValidRunnerName(s string) bool { return runnerNameRe.MatchString(s) }

// ValidEnvEntry reports whether e is KEY=VALUE with a valid variable name.
func ValidEnvEntry(e string) bool {
	k, _, ok := strings.Cut(e, "=")
	return ok && envNameRe.MatchString(k)
}

// NormRunnerProject normalizes the project directory of a "<runner>@<project>" key: repo-relative, forward slashes, no "./" prefix
// nor trailing slash, "." for the root. "" when p is not such a directory (absolute, backslash, "..", empty).
func NormRunnerProject(p string) string {
	if p == "" || strings.Contains(p, "\\") || path.IsAbs(p) || (len(p) > 1 && p[1] == ':') {
		return ""
	}
	c := path.Clean(p)
	if c == ".." || strings.HasPrefix(c, "../") {
		return ""
	}
	return c
}

// parseRunnerTable validates a [runner_args] / [runner_env] table.
func parseRunnerTable(name, table string, m map[string][]string, env bool) (map[string][]string, error) {
	if len(m) == 0 {
		return nil, nil
	}
	out := make(map[string][]string, len(m))
	for k, v := range m {
		run, proj, at := strings.Cut(k, "@")
		if !ValidRunnerName(run) || at && NormRunnerProject(proj) == "" {
			return nil, fmt.Errorf("%s: %s: invalid key %q (want <runner> or <runner>@<project directory>)", name, table, k)
		}
		if at {
			k = run + "@" + NormRunnerProject(proj)
		}
		for _, e := range v {
			if env && !ValidEnvEntry(e) {
				return nil, fmt.Errorf("%s: %s.%s: %q is not KEY=VALUE", name, table, k, e)
			}
		}
		out[k] = v
	}
	return out, nil
}

// parseRunnerLauncherTable validates a [runner_launcher] table ("<runner>" or "<runner>@<project>" -> "python" | "uv" | "poetry").
func parseRunnerLauncherTable(name string, m map[string]string) (map[string]string, error) {
	if len(m) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		run, proj, at := strings.Cut(k, "@")
		if !ValidRunnerName(run) || at && NormRunnerProject(proj) == "" {
			return nil, fmt.Errorf("%s: runner_launcher: invalid key %q (want <runner> or <runner>@<project directory>)", name, k)
		}
		if at {
			k = run + "@" + NormRunnerProject(proj)
		}
		switch v {
		case PythonLauncherPython, PythonLauncherUV, PythonLauncherPoetry:
		default:
			return nil, fmt.Errorf("%s: runner_launcher.%s: %q is not a launcher (%q, %q or %q)",
				name, k, v, PythonLauncherPython, PythonLauncherUV, PythonLauncherPoetry)
		}
		out[k] = v
	}
	return out, nil
}

// Lockfile levels (docs/lockfiles.md).
const (
	LockL0 = "L0" // every project of the lockfile's directory
	LockL1 = "L1" // projects whose resolved dependency closure changed, and their reverse dependents (default)
	LockL2 = "L2" // within those projects, only the tests that import a changed package (opt-in, guarded)
)

// Lockfile is the [lockfile] table.
type Lockfile struct {
	Level string // LockL0, LockL1 or LockL2; empty means LockL1
}

// LockLevel returns the configured lockfile level (LockL1 when f is nil or the level is not set).
func (f *File) LockLevel() string {
	if f == nil || f.Lockfile.Level == "" {
		return LockL1
	}
	return f.Lockfile.Level
}

type rawFile struct {
	Rule []struct {
		Paths   []string `toml:"paths"`
		Affects any      `toml:"affects"`
		Reason  string   `toml:"reason"`
	} `toml:"rule"`
	Generated []struct {
		Outputs []string `toml:"outputs"`
		Sources []string `toml:"sources"`
		Owner   string   `toml:"owner"`
	} `toml:"generated"`
	Config []struct {
		File        string            `toml:"file"`
		Replaces    []string          `toml:"replaces"`
		Alias       map[string]string `toml:"alias"`
		AliasRegex  map[string]string `toml:"alias_regex"`
		Tests       []string          `toml:"tests"`
		Sources     []string          `toml:"sources"`
		IgnorePaths []string          `toml:"ignore_paths"`
		Reason      string            `toml:"reason"`
	} `toml:"config"`
	Dynamic []struct {
		File        string   `toml:"file"`
		Lines       []int64  `toml:"lines"`
		Loads       []string `toml:"loads"`
		None        bool     `toml:"none"`
		SysPathOnly bool     `toml:"sys_path_only"`
		Reason      string   `toml:"reason"`
	} `toml:"dynamic"`
	RubyAutoload []struct {
		Paths  []string `toml:"paths"`
		Reason string   `toml:"reason"`
	} `toml:"ruby_autoload"`
	Options struct {
		MaxChanged         *int64 `toml:"max_changed"`
		NestedGlobalInputs string `toml:"nested_global_inputs"`
		Order              string `toml:"order"`
		StripCoverage      *bool  `toml:"strip_coverage"`
		RustRunner         string `toml:"rust_runner"`
		PythonLauncher     string `toml:"python_launcher"`
	} `toml:"options"`
	Index struct {
		Exclude []string `toml:"exclude"`
		Reason  string   `toml:"reason"`
	} `toml:"index"`
	DynamicLayer struct {
		Ecosystems     []string `toml:"ecosystems"`
		Python         string   `toml:"python"`
		Node           string   `toml:"node"`
		Ruby           string   `toml:"ruby"`
		PHP            string   `toml:"php"`
		Go             string   `toml:"go"`
		Cargo          string   `toml:"cargo"`
		Dart           string   `toml:"dart"`
		Flutter        string   `toml:"flutter"`
		Elixir         string   `toml:"elixir"`
		TrustNativeEnv bool     `toml:"trust_native_env"`
	} `toml:"dynamic_layer"`
	Lockfile struct {
		Level string `toml:"level"`
	} `toml:"lockfile"`
	Precision struct {
		SemanticNoop     bool `toml:"semantic_noop"`
		IgnoreLineShifts bool `toml:"ignore_line_shifts"`
		BarrelNarrowing  bool `toml:"barrel_narrowing"`
	} `toml:"precision"`
	RunnerArgs     map[string][]string `toml:"runner_args"`
	RunnerEnv      map[string][]string `toml:"runner_env"`
	RunnerLauncher map[string]string   `toml:"runner_launcher"`
}

// Load reads <root>/bgraph.toml. No file → an empty File with defaults, no error.
func Load(root string) (*File, error) {
	p := filepath.Join(root, FileName)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &File{Options: Options{MaxChanged: DefaultMaxChanged}}, nil
		}
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	return Parse(p, data)
}

// Parse decodes and validates the content; name is used in error messages and assigned to File.Path.
func Parse(name string, data []byte) (*File, error) {
	var raw rawFile
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		var se *toml.StrictMissingError
		if errors.As(err, &se) {
			return nil, fmt.Errorf("%s: invalid key:\n%s", name, se.String())
		}
		var de *toml.DecodeError
		if errors.As(err, &de) {
			return nil, fmt.Errorf("%s: %s", name, de.String())
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	f := &File{Path: name, Options: Options{MaxChanged: DefaultMaxChanged}}

	for i, r := range raw.Rule {
		out := Rule{Index: i, RawPaths: r.Paths, Reason: r.Reason}
		if len(r.Paths) == 0 {
			return nil, fmt.Errorf("%s: rule[%d]: 'paths' is required and must not be empty", name, i)
		}
		for _, s := range r.Paths {
			p, err := glob.Compile(s)
			if err != nil {
				return nil, fmt.Errorf("%s: rule[%d].paths: %w", name, i, err)
			}
			out.Paths = append(out.Paths, p)
		}
		switch v := r.Affects.(type) {
		case nil:
			return nil, fmt.Errorf("%s: rule[%d]: 'affects' is required", name, i)
		case string:
			switch v {
			case "all":
				out.AffectsAll = true
			case "none":
				out.AffectsNone = true
			default:
				return nil, fmt.Errorf("%s: rule[%d].affects: a string must be \"all\" or \"none\" (got %q); use an array for directories/globs", name, i, v)
			}
		case []any:
			if len(v) == 0 {
				return nil, fmt.Errorf("%s: rule[%d].affects: empty array", name, i)
			}
			for _, e := range v {
				s, ok := e.(string)
				if !ok || s == "" {
					return nil, fmt.Errorf("%s: rule[%d].affects: elements must be non-empty strings", name, i)
				}
				if _, err := glob.Compile(s); err != nil {
					return nil, fmt.Errorf("%s: rule[%d].affects: %w", name, i, err)
				}
				out.Affects = append(out.Affects, s)
			}
		default:
			return nil, fmt.Errorf("%s: rule[%d].affects: must be \"all\", \"none\" or an array of strings", name, i)
		}
		f.Rules = append(f.Rules, out)
	}

	for i, g := range raw.Generated {
		out := Generated{RawOutputs: g.Outputs, RawSources: g.Sources, Owner: g.Owner}
		if len(g.Outputs) == 0 {
			return nil, fmt.Errorf("%s: generated[%d]: 'outputs' is required and must not be empty", name, i)
		}
		if g.Owner == "" {
			return nil, fmt.Errorf("%s: generated[%d]: 'owner' is required", name, i)
		}
		for _, s := range g.Outputs {
			p, err := glob.Compile(s)
			if err != nil {
				return nil, fmt.Errorf("%s: generated[%d].outputs: %w", name, i, err)
			}
			out.Outputs = append(out.Outputs, p)
		}
		for _, s := range g.Sources {
			p, err := glob.Compile(s)
			if err != nil {
				return nil, fmt.Errorf("%s: generated[%d].sources: %w", name, i, err)
			}
			out.Sources = append(out.Sources, p)
		}
		f.Generated = append(f.Generated, out)
	}

	for i, c := range raw.Config {
		at := fmt.Sprintf("%s: config[%d]", name, i)
		file, ok := repoPath(c.File)
		if !ok {
			return nil, fmt.Errorf("%s: 'file' is required: the repo-relative path of the runner config whose keys are computed in code", at)
		}
		out := Config{Index: i, File: file, Replaces: c.Replaces, Alias: map[string]string{}, AliasRegex: map[string]string{},
			RawTests: c.Tests, Reason: c.Reason}
		if len(c.Replaces) == 0 {
			return nil, fmt.Errorf("%s: 'replaces' is required: the computed keys this declaration describes (%s)", at, strings.Join(ConfigKeys, ", "))
		}
		for _, k := range c.Replaces {
			if !slices.Contains(ConfigKeys, k) {
				return nil, fmt.Errorf("%s.replaces: %q is not supported (allowed: %s)", at, k, strings.Join(ConfigKeys, ", "))
			}
		}
		if strings.TrimSpace(c.Reason) == "" {
			return nil, fmt.Errorf("%s: 'reason' is required (a declaration narrows the selection: say why it is right)", at)
		}
		hasAny := func(keys []string) bool {
			return slices.ContainsFunc(c.Replaces, func(k string) bool { return slices.Contains(keys, k) })
		}
		if (len(c.Alias) > 0 || len(c.AliasRegex) > 0) && !hasAny(AliasKeys) {
			return nil, fmt.Errorf("%s: 'alias'/'alias_regex' need an alias key in 'replaces' (%s)", at, strings.Join(AliasKeys, ", "))
		}
		if len(c.Tests) > 0 && !hasAny(TestPatternKeys) {
			return nil, fmt.Errorf("%s: 'tests' needs a test-pattern key in 'replaces' (%s)", at, strings.Join(TestPatternKeys, ", "))
		}
		for k, v := range c.Alias {
			t, ok := repoPath(v)
			if k == "" || !ok {
				return nil, fmt.Errorf("%s.alias: %q = %q: the key must be non-empty and the target a repo-relative path inside the repo", at, k, v)
			}
			out.Alias[k] = t
		}
		for k, v := range c.AliasRegex {
			if _, err := regexp.Compile(k); err != nil {
				return nil, fmt.Errorf("%s.alias_regex: %q: %w", at, k, err)
			}
			if _, ok := repoPath(v); !ok {
				return nil, fmt.Errorf("%s.alias_regex: %q = %q: the target must be a repo-relative path inside the repo", at, k, v)
			}
			out.AliasRegex[k] = strings.ReplaceAll(v, "\\", "/")
		}
		for _, g := range c.Tests {
			p, err := glob.Compile(g)
			if err != nil {
				return nil, fmt.Errorf("%s.tests: %w", at, err)
			}
			out.Tests = append(out.Tests, p)
		}
		for _, list := range []struct {
			key string
			in  []string
			out *[]string
		}{{"sources", c.Sources, &out.Sources}, {"ignore_paths", c.IgnorePaths, &out.IgnorePaths}} {
			for _, v := range list.in {
				t, ok := repoPath(v)
				if !ok {
					return nil, fmt.Errorf("%s.%s: %q: must be a repo-relative path inside the repo", at, list.key, v)
				}
				*list.out = append(*list.out, t)
			}
		}
		f.Configs = append(f.Configs, out)
	}

	for i, d := range raw.Dynamic {
		at := fmt.Sprintf("%s: dynamic[%d]", name, i)
		file, ok := repoPath(d.File)
		if !ok {
			return nil, fmt.Errorf("%s: 'file' is required: the repo-relative path of the file that contains the dynamic imports", at)
		}
		out := Dynamic{Index: i, File: file, RawLoads: d.Loads, None: d.None, SysPathOnly: d.SysPathOnly, Reason: d.Reason}
		if strings.TrimSpace(d.Reason) == "" {
			return nil, fmt.Errorf("%s: 'reason' is required (a declaration narrows the selection: say why it is right)", at)
		}
		for _, ln := range d.Lines {
			if ln < 1 {
				return nil, fmt.Errorf("%s.lines: line numbers start at 1 (got %d)", at, ln)
			}
			out.Lines = append(out.Lines, int(ln))
		}
		switch {
		case d.None && len(d.Loads) > 0:
			return nil, fmt.Errorf("%s: 'none = true' and 'loads' are mutually exclusive", at)
		case len(d.Loads) == 0 && !d.None && !d.SysPathOnly:
			return nil, fmt.Errorf("%s: 'loads' is required (globs of what the dynamic imports can load), or 'none = true', or 'sys_path_only = true'", at)
		}
		if d.SysPathOnly && len(d.Lines) > 0 {
			return nil, fmt.Errorf("%s: 'sys_path_only' and 'lines' cannot be combined (pick the sites by line or all sys.path sites)", at)
		}
		for _, g := range d.Loads {
			if g == "" {
				return nil, fmt.Errorf("%s.loads: empty glob", at)
			}
			p, err := glob.Compile(g)
			if err != nil {
				return nil, fmt.Errorf("%s.loads: %w", at, err)
			}
			out.Loads = append(out.Loads, p)
		}
		f.Dynamics = append(f.Dynamics, out)
	}

	for i, a := range raw.RubyAutoload {
		at := fmt.Sprintf("%s: ruby_autoload[%d]", name, i)
		if len(a.Paths) == 0 || strings.TrimSpace(a.Reason) == "" {
			return nil, fmt.Errorf("%s: 'paths' and 'reason' are required", at)
		}
		out := RubyAutoload{Reason: a.Reason}
		for _, g := range a.Paths {
			if strings.TrimSpace(g) == "" {
				return nil, fmt.Errorf("%s.paths: empty glob", at)
			}
			p, err := glob.Compile(g)
			if err != nil {
				return nil, fmt.Errorf("%s.paths: %w", at, err)
			}
			out.Paths = append(out.Paths, p)
		}
		f.RubyAutoload = append(f.RubyAutoload, out)
	}

	if m := raw.Options.MaxChanged; m != nil {
		if *m < 1 {
			return nil, fmt.Errorf("%s: options.max_changed: must be ≥ 1 (got %d)", name, *m)
		}
		f.Options.MaxChanged = int(*m)
	}
	switch v := raw.Options.NestedGlobalInputs; v {
	case "", NestedGlobalFull, NestedGlobalSubtree:
		f.Options.NestedGlobalInputs = v
	default:
		return nil, fmt.Errorf("%s: options.nested_global_inputs: %q is not a mode (%q or %q)", name, v, NestedGlobalFull, NestedGlobalSubtree)
	}
	if ord, ok := NormalizeOrder(raw.Options.Order); ok {
		f.Options.Order = ord
	} else {
		return nil, fmt.Errorf("%s: options.order: %q is not an order (%q or %q)", name, raw.Options.Order, OrderAlpha, OrderFailFast)
	}
	if sc := raw.Options.StripCoverage; sc != nil {
		f.Options.StripCoverage = *sc
	}
	switch v := raw.Options.RustRunner; v {
	case "", RustRunnerAuto, RustRunnerCargo, RustRunnerNextest:
		f.Options.RustRunner = v
	default:
		return nil, fmt.Errorf("%s: options.rust_runner: %q is not a runner (%q, %q or %q)", name, v, RustRunnerAuto, RustRunnerCargo, RustRunnerNextest)
	}
	switch v := raw.Options.PythonLauncher; v {
	case "", PythonLauncherPython, PythonLauncherUV, PythonLauncherPoetry:
		f.Options.PythonLauncher = v
	default:
		return nil, fmt.Errorf("%s: options.python_launcher: %q is not a launcher (%q, %q or %q)", name, v, PythonLauncherPython, PythonLauncherUV, PythonLauncherPoetry)
	}
	if ix := raw.Index; len(ix.Exclude) > 0 || ix.Reason != "" {
		if len(ix.Exclude) == 0 {
			return nil, fmt.Errorf("%s: index: 'exclude' is required with 'reason' (globs of the files bgraph must not analyze)", name)
		}
		if strings.TrimSpace(ix.Reason) == "" {
			return nil, fmt.Errorf("%s: index: 'reason' is required (excluding files narrows the selection: say why no test depends on their analysis)", name)
		}
		f.Index.Reason = ix.Reason
		for _, g := range ix.Exclude {
			if strings.TrimSpace(g) == "" {
				return nil, fmt.Errorf("%s: index.exclude: empty glob", name)
			}
			if g == "**" || g == "**/*" {
				return nil, fmt.Errorf("%s: index.exclude: %q excludes the whole repository", name, g)
			}
			p, err := glob.Compile(g)
			if err != nil {
				return nil, fmt.Errorf("%s: index.exclude: %w", name, err)
			}
			if p.Match(FileName) {
				return nil, fmt.Errorf("%s: index.exclude: %q matches %s itself", name, g, FileName)
			}
			f.Index.Exclude = append(f.Index.Exclude, p)
			f.Index.RawExclude = append(f.Index.RawExclude, g)
		}
	}
	var err error
	if f.RunnerArgs, err = parseRunnerTable(name, "runner_args", raw.RunnerArgs, false); err != nil {
		return nil, err
	}
	if f.RunnerEnv, err = parseRunnerTable(name, "runner_env", raw.RunnerEnv, true); err != nil {
		return nil, err
	}
	if f.RunnerLauncher, err = parseRunnerLauncherTable(name, raw.RunnerLauncher); err != nil {
		return nil, err
	}
	dl := raw.DynamicLayer
	for _, e := range dl.Ecosystems {
		if !slices.Contains(DynamicEcosystems, e) {
			return nil, fmt.Errorf("%s: dynamic_layer.ecosystems: %q has no dynamic layer (supported: %s)", name, e, strings.Join(DynamicEcosystems, ", "))
		}
		if !slices.Contains(f.Dynamic.Ecosystems, e) {
			f.Dynamic.Ecosystems = append(f.Dynamic.Ecosystems, e)
		}
	}
	if strings.ContainsRune(dl.Python, 0) || dl.Python != strings.TrimSpace(dl.Python) {
		return nil, fmt.Errorf("%s: dynamic_layer.python: invalid interpreter %q", name, dl.Python)
	}
	if strings.ContainsRune(dl.Node, 0) || dl.Node != strings.TrimSpace(dl.Node) {
		return nil, fmt.Errorf("%s: dynamic_layer.node: invalid executable %q", name, dl.Node)
	}
	if strings.ContainsRune(dl.Ruby, 0) || dl.Ruby != strings.TrimSpace(dl.Ruby) {
		return nil, fmt.Errorf("%s: dynamic_layer.ruby: invalid executable %q", name, dl.Ruby)
	}
	if strings.ContainsRune(dl.PHP, 0) || dl.PHP != strings.TrimSpace(dl.PHP) {
		return nil, fmt.Errorf("%s: dynamic_layer.php: invalid executable %q", name, dl.PHP)
	}
	if strings.ContainsRune(dl.Go, 0) || dl.Go != strings.TrimSpace(dl.Go) {
		return nil, fmt.Errorf("%s: dynamic_layer.go: invalid executable %q", name, dl.Go)
	}
	if strings.ContainsRune(dl.Cargo, 0) || dl.Cargo != strings.TrimSpace(dl.Cargo) {
		return nil, fmt.Errorf("%s: dynamic_layer.cargo: invalid executable %q", name, dl.Cargo)
	}
	if strings.ContainsRune(dl.Dart, 0) || dl.Dart != strings.TrimSpace(dl.Dart) {
		return nil, fmt.Errorf("%s: dynamic_layer.dart: invalid executable %q", name, dl.Dart)
	}
	if strings.ContainsRune(dl.Flutter, 0) || dl.Flutter != strings.TrimSpace(dl.Flutter) {
		return nil, fmt.Errorf("%s: dynamic_layer.flutter: invalid executable %q", name, dl.Flutter)
	}
	if strings.ContainsRune(dl.Elixir, 0) || dl.Elixir != strings.TrimSpace(dl.Elixir) {
		return nil, fmt.Errorf("%s: dynamic_layer.elixir: invalid executable %q", name, dl.Elixir)
	}
	f.Dynamic.Python, f.Dynamic.Node, f.Dynamic.Ruby, f.Dynamic.PHP, f.Dynamic.Go, f.Dynamic.Cargo, f.Dynamic.Dart, f.Dynamic.Flutter,
		f.Dynamic.Elixir, f.Dynamic.TrustNativeEnv = dl.Python, dl.Node, dl.Ruby, dl.PHP, dl.Go, dl.Cargo, dl.Dart, dl.Flutter, dl.Elixir, dl.TrustNativeEnv
	switch lv := raw.Lockfile.Level; lv {
	case "", LockL0, LockL1, LockL2:
		f.Lockfile.Level = lv
	default:
		return nil, fmt.Errorf("%s: lockfile.level: %q is not a level (L0, L1 or L2)", name, lv)
	}
	f.Precision.SemanticNoop = raw.Precision.SemanticNoop
	f.Precision.IgnoreLineShifts = raw.Precision.IgnoreLineShifts
	f.Precision.BarrelNarrowing = raw.Precision.BarrelNarrowing
	return f, nil
}

// repoPath cleans a user-written repo-relative path (slash form) and reports whether it stays inside the repo.
func repoPath(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	c := path.Clean(strings.ReplaceAll(p, "\\", "/"))
	if c == "." || c == ".." || strings.HasPrefix(c, "../") || strings.HasPrefix(c, "/") || (len(c) > 1 && c[1] == ':') {
		return "", false
	}
	return c, true
}

// Match returns the rules whose paths match path, in file order.
func (f *File) Match(path string) []Rule {
	var out []Rule
	for _, r := range f.Rules {
		for _, p := range r.Paths {
			if p.Match(path) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// GeneratedFor returns the first [[generated]] whose outputs match path, or nil.
func (f *File) GeneratedFor(path string) *Generated {
	for i := range f.Generated {
		for _, p := range f.Generated[i].Outputs {
			if p.Match(path) {
				return &f.Generated[i]
			}
		}
	}
	return nil
}
