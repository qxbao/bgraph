// Package urts implements Unified Regression Test Selection (uRTS) parameter-level declarative configuration slicing.
//
// Supported declarative formats (.json, .yaml/.yml, .toml, .ini, .properties, .env) are parsed into canonical flat
// key-value maps on both base and head trees so that a single-parameter edit only keeps tests whose dynamic records
// intersect the changed parameter keys (or that failed closed via WildcardEnv / untraced keys / parse errors).
package urts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"gopkg.in/yaml.v3"
)

// nonDeclarativeOrBuildFiles are build manifests, lockfiles, runner configs, and tool configs that must always remain
// owned by ecosystem/global classifiers rather than uRTS parameter slicing.
var nonDeclarativeOrBuildFiles = map[string]bool{
	"package.json":              true,
	"package-lock.json":         true,
	"npm-shrinkwrap.json":       true,
	"composer.json":             true,
	"composer.lock":             true,
	"tsconfig.json":             true,
	"jsconfig.json":             true,
	"global.json":               true,
	"packages.lock.json":        true,
	"dotnet-tools.json":         true,
	"deno.json":                 true,
	"deno.lock":                 true,
	"project.json":              true,
	"turbo.json":                true,
	"nx.json":                   true,
	"bgraph.toml":               true,
	"cargo.toml":                true,
	"cargo.lock":                true,
	"pyproject.toml":            true,
	"poetry.lock":               true,
	"uv.lock":                   true,
	"pdm.lock":                  true,
	"pipfile.lock":              true,
	"pylock.toml":               true,
	"bunfig.toml":               true,
	"pnpm-lock.yaml":            true,
	"pnpm-workspace.yaml":       true,
	"pubspec.yaml":              true,
	"pubspec.lock":              true,
	"pytest.ini":                true,
	"tox.ini":                   true,
	"mypy.ini":                  true,
	"setup.cfg":                 true,
	"gradle.properties":         true,
	"gradle-wrapper.properties": true,
	"maven-wrapper.properties":  true,
	"package.resolved":          true,
	"go.mod":                    true,
	"go.sum":                    true,
	".mcp.json":                 true,
	"settings.json":             true,
	"settings.local.json":       true,
	"hooks.json":                true,
}

// Format returns the declarative configuration format of repoPath ("json", "yaml", "toml", "ini", "properties", "env"),
// or "" when repoPath is not a supported declarative config (O(1), zero I/O).
func Format(repoPath string) string {
	base := strings.ToLower(path.Base(repoPath))
	if base == "" || base == "." || base == "/" {
		return ""
	}
	if nonDeclarativeOrBuildFiles[base] {
		return ""
	}
	if strings.HasPrefix(base, "tsconfig.") && strings.HasSuffix(base, ".json") {
		return ""
	}
	if strings.HasSuffix(base, ".versions.toml") {
		return ""
	}
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") {
		return "env"
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".json":
		return "json"
	case ".yaml", ".yml":
		return "yaml"
	case ".toml":
		return "toml"
	case ".ini":
		return "ini"
	case ".properties":
		return "properties"
	default:
		return ""
	}
}

// Supported reports whether repoPath has a supported declarative configuration format.
func Supported(repoPath string) bool { return Format(repoPath) != "" }

// DiffResult is the parameter-level delta between base and head versions of one declarative config file.
type DiffResult struct {
	Format      string
	ChangedKeys []string // sorted changed/added/removed canonical parameter keys
}

// Diff parses both baseData and headData as declarative configs and returns the changed parameter key set Δ_params.
// Any parse error, unsupported format, or unsafe dynamic construct (e.g. variable interpolation) returns an error so callers fail closed.
func Diff(repoPath string, baseData, headData []byte) (DiffResult, error) {
	format := Format(repoPath)
	if format == "" {
		return DiffResult{}, fmt.Errorf("%s: unsupported declarative config format", repoPath)
	}
	baseMap, err := Parse(repoPath, baseData)
	if err != nil {
		return DiffResult{}, fmt.Errorf("%s (base): %w", repoPath, err)
	}
	headMap, err := Parse(repoPath, headData)
	if err != nil {
		return DiffResult{}, fmt.Errorf("%s (head): %w", repoPath, err)
	}
	leafSet := map[string]bool{}
	for k, bv := range baseMap {
		if hv, ok := headMap[k]; !ok || hv != bv {
			leafSet[k] = true
		}
	}
	for k := range headMap {
		if _, ok := baseMap[k]; !ok {
			leafSet[k] = true
		}
	}
	keys := make([]string, 0, len(leafSet))
	for k := range leafSet {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return DiffResult{Format: format, ChangedKeys: keys}, nil
}

// Parse parses a declarative config file into a canonical flat key -> typed-value map.
func Parse(repoPath string, data []byte) (map[string]string, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	switch Format(repoPath) {
	case "json":
		return parseJSON(data)
	case "yaml":
		return parseYAML(data)
	case "toml":
		return parseTOML(data)
	case "ini":
		return parseINI(data, false)
	case "properties":
		return parseINI(data, true)
	case "env":
		return parseEnv(data)
	default:
		return nil, fmt.Errorf("unsupported declarative config format for %s", repoPath)
	}
}

func parseJSON(data []byte) (map[string]string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("json: trailing data after root object")
	}
	m, ok := root.(map[string]any)
	if !ok {
		return nil, errors.New("json: root value must be an object")
	}
	out := map[string]string{}
	if err := flattenValue(out, "", m); err != nil {
		return nil, err
	}
	return out, nil
}

func parseTOML(data []byte) (map[string]string, error) {
	var m map[string]any
	if err := toml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("toml: %w", err)
	}
	out := map[string]string{}
	if err := flattenValue(out, "", m); err != nil {
		return nil, err
	}
	return out, nil
}

func flattenValue(out map[string]string, prefix string, v any) error {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			if prefix != "" {
				out[prefix] = "empty_obj"
			}
			return nil
		}
		for k, sub := range x {
			if k == "" {
				return errors.New("empty map key")
			}
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			if err := flattenValue(out, next, sub); err != nil {
				return err
			}
		}
	case []any:
		if prefix == "" {
			return errors.New("top-level array is not a key-value map")
		}
		if len(x) == 0 {
			out[prefix] = "empty_arr"
			return nil
		}
		out[prefix+".#len"] = "n:" + strconv.Itoa(len(x))
		for i, sub := range x {
			if err := flattenValue(out, fmt.Sprintf("%s[%d]", prefix, i), sub); err != nil {
				return err
			}
		}
	case string:
		out[prefix] = "s:" + x
	case json.Number:
		out[prefix] = "n:" + x.String()
	case bool:
		out[prefix] = "b:" + strconv.FormatBool(x)
	case nil:
		out[prefix] = "null"
	case int64:
		out[prefix] = "n:" + strconv.FormatInt(x, 10)
	case uint64:
		out[prefix] = "n:" + strconv.FormatUint(x, 10)
	case float64:
		out[prefix] = "n:" + strconv.FormatFloat(x, 'g', -1, 64)
	default:
		out[prefix] = fmt.Sprintf("v:%T:%v", x, x)
	}
	return nil
}

func parseYAML(data []byte) (map[string]string, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]string{}, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("yaml: multi-document streams are not supported")
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return map[string]string{}, nil
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		return map[string]string{}, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("yaml: root must be a mapping")
	}
	out := map[string]string{}
	if err := flattenYAML(out, "", root); err != nil {
		return nil, err
	}
	return out, nil
}

func flattenYAML(out map[string]string, prefix string, n *yaml.Node) error {
	if n == nil {
		return nil
	}
	if n.Tag != "" && !strings.HasPrefix(n.Tag, "!!") {
		return fmt.Errorf("yaml: custom tag %q is not statically verifiable", n.Tag)
	}
	switch n.Kind {
	case yaml.AliasNode:
		return errors.New("yaml: anchors/aliases are not statically sliced (fail-closed)")
	case yaml.MappingNode:
		if len(n.Content) == 0 {
			if prefix != "" {
				out[prefix] = "empty_obj"
			}
			return nil
		}
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn, vn := n.Content[i], n.Content[i+1]
			if kn.Kind != yaml.ScalarNode || kn.Tag == "!!merge" || kn.Value == "<<" {
				return errors.New("yaml: non-scalar key or merge key (<<) is not supported")
			}
			if kn.Value == "" {
				return errors.New("yaml: empty mapping key")
			}
			if seen[kn.Value] {
				return fmt.Errorf("yaml: duplicate key %q", kn.Value)
			}
			seen[kn.Value] = true
			next := kn.Value
			if prefix != "" {
				next = prefix + "." + kn.Value
			}
			if err := flattenYAML(out, next, vn); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		if prefix == "" {
			return errors.New("yaml: top-level sequence is not a key-value map")
		}
		if len(n.Content) == 0 {
			out[prefix] = "empty_arr"
			return nil
		}
		out[prefix+".#len"] = "n:" + strconv.Itoa(len(n.Content))
		for i, sub := range n.Content {
			if err := flattenYAML(out, fmt.Sprintf("%s[%d]", prefix, i), sub); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		out[prefix] = n.Tag + ":" + n.Value
	default:
		return fmt.Errorf("yaml: unsupported node kind %d", n.Kind)
	}
	return nil
}

// parseINI parses strict .ini (properties=false) and Java .properties (properties=true) files.
// Any malformed line, duplicate key, or cross-key interpolation (${...} / %(...)s) fails closed with an error.
func parseINI(data []byte, properties bool) (map[string]string, error) {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	out := map[string]string{}
	section := ""
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || (properties && strings.HasPrefix(line, "!")) {
			continue
		}
		if properties {
			for strings.HasSuffix(line, `\`) && !hasEvenTrailingBackslashes(line) {
				line = strings.TrimSuffix(line, `\`)
				if i+1 >= len(lines) {
					break
				}
				i++
				line += strings.TrimLeft(lines[i], " \t")
			}
		}
		if !properties && strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("ini line %d: unclosed section header", i+1)
			}
			sec := strings.TrimSpace(line[1 : len(line)-1])
			if sec == "" {
				return nil, fmt.Errorf("ini line %d: empty section name", i+1)
			}
			section = sec
			continue
		}
		var k, v string
		var ok bool
		if properties {
			k, v, ok = splitProperty(line)
		} else {
			k, v, ok = strings.Cut(line, "=")
		}
		if !ok {
			return nil, fmt.Errorf("line %d: expected key=value", i+1)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			return nil, fmt.Errorf("line %d: empty key", i+1)
		}
		if strings.Contains(v, "${") || strings.Contains(v, "%(") {
			return nil, fmt.Errorf("line %d: parameter interpolation in %q is not statically sliceable", i+1, k)
		}
		fullKey := k
		if section != "" {
			fullKey = section + "." + k
		}
		if _, dup := out[fullKey]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", i+1, fullKey)
		}
		out[fullKey] = "s:" + v
	}
	return out, nil
}

func hasEvenTrailingBackslashes(s string) bool {
	n := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		n++
	}
	return n%2 == 0
}

func splitProperty(line string) (key, val string, ok bool) {
	escaped := false
	for i := 0; i < len(line); i++ {
		if escaped {
			escaped = false
			continue
		}
		if line[i] == '\\' {
			escaped = true
			continue
		}
		if line[i] == '=' || line[i] == ':' {
			return line[:i], line[i+1:], true
		}
	}
	return "", "", false
}

// parseEnv parses strict .env files (KEY=VALUE, optional leading `export `).
// Fails closed on unclosed quotes, malformed lines, duplicate keys, or shell variable/command expansion ($VAR, ${VAR}, $(...), `...`).
func parseEnv(data []byte) (map[string]string, error) {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	out := map[string]string{}
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") || strings.HasPrefix(line, "export\t") {
			line = strings.TrimSpace(line[len("export"):])
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("env line %d: expected KEY=VALUE", i+1)
		}
		k = strings.TrimSpace(k)
		if !validEnvKey(k) {
			return nil, fmt.Errorf("env line %d: invalid key %q", i+1, k)
		}
		v = strings.TrimSpace(v)
		val, err := parseEnvValue(v)
		if err != nil {
			return nil, fmt.Errorf("env line %d (%s): %w", i+1, k, err)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("env line %d: duplicate key %q", i+1, k)
		}
		out[k] = "s:" + val
	}
	return out, nil
}

func validEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func parseEnvValue(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	if v[0] == '\'' {
		if len(v) < 2 || v[len(v)-1] != '\'' {
			return "", errors.New("unclosed single quote")
		}
		inner := v[1 : len(v)-1]
		if strings.Contains(inner, "'") {
			return "", errors.New("unexpected single quote in value")
		}
		return inner, nil
	}
	if v[0] == '"' {
		if len(v) < 2 || v[len(v)-1] != '"' || !hasEvenTrailingBackslashes(v[:len(v)-1]) {
			return "", errors.New("unclosed double quote")
		}
		inner := v[1 : len(v)-1]
		if hasShellExpansion(inner) {
			return "", errors.New("shell variable/command expansion is not statically sliceable")
		}
		return inner, nil
	}
	// Strip trailing inline comment preceded by whitespace.
	if idx := strings.Index(v, " #"); idx >= 0 {
		v = strings.TrimSpace(v[:idx])
	}
	if hasShellExpansion(v) {
		return "", errors.New("shell variable/command expansion is not statically sliceable")
	}
	return v, nil
}

func hasShellExpansion(s string) bool {
	if strings.Contains(s, "`") || strings.Contains(s, "$(") || strings.Contains(s, "${") {
		return true
	}
	for i := 0; i+1 < len(s); i++ {
		if s[i] == '$' && (i == 0 || s[i-1] != '\\') {
			c := s[i+1]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' {
				return true
			}
		}
	}
	return false
}

func keysOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return isDescendant(a, b) || isDescendant(b, a)
}

func isDescendant(child, parent string) bool {
	if len(child) <= len(parent) || !strings.HasPrefix(child, parent) {
		return false
	}
	next := child[len(parent)]
	return next == '.' || next == '['
}

func envOverlap(envNorm, deltaNorm string) bool {
	if envNorm == deltaNorm {
		return true
	}
	return strings.HasPrefix(deltaNorm, envNorm+"_") || strings.HasPrefix(envNorm, deltaNorm+"_")
}

func normEnvName(k string) string {
	k = strings.TrimSuffix(k, ".#len")
	// Strip array indices like [0] and replace separators with '_'.
	var b strings.Builder
	b.Grow(len(k))
	inBrk := false
	for i := 0; i < len(k); i++ {
		c := k[i]
		if c == '[' {
			inBrk = true
			continue
		}
		if c == ']' {
			inBrk = false
			continue
		}
		if inBrk {
			continue
		}
		if c == '.' || c == '-' || c == '/' {
			b.WriteByte('_')
			continue
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Match decides whether a test unit with dynamic key-tracking metadata (envKeys, configKeys, wildcardEnv) must be KEPT
// when declarative config file configPath changed keys deltaKeys.
//
// Fail-closed contract:
//   - WildcardEnv == true -> KEEP (enumerated env/config, e.g. os.Environ(), conf.getAll())
//   - empty deltaKeys -> KEEP (unexpected empty delta)
//   - non-.env files (Format(configPath) != "env"): require at least one applicable configKeys entry (unscoped or
//     explicitly scoped to configPath); EnvKeys alone or ConfigKeys scoped only to other files FAIL CLOSED (KEEP)
//   - .env files (Format(configPath) == "env"): require at least one envKeys entry or applicable configKeys entry
//   - any key overlap (exact, ancestor section, or descendant, plus envKeys overlap as an extra conservative check) -> KEEP
//   - zero overlap with proven applicable tracked keys -> narrowable (keep=false)
func Match(configPath string, deltaKeys, envKeys, configKeys []string, wildcardEnv bool) (keep bool, reason string) {
	if wildcardEnv {
		return true, "record performed wildcard environment/config access"
	}
	if len(deltaKeys) == 0 {
		return true, "declarative config diff has no verifiable parameter delta"
	}

	type applicableKey struct {
		raw string
		key string
	}
	var applicableConfigKeys []applicableKey
	for _, ck := range configKeys {
		key := ck
		if f, scopedKey, scoped := strings.Cut(ck, ":"); scoped {
			if f != configPath {
				continue
			}
			key = scopedKey
		}
		if key == "" {
			continue
		}
		applicableConfigKeys = append(applicableConfigKeys, applicableKey{raw: ck, key: key})
	}

	isEnvFile := Format(configPath) == "env"
	if !isEnvFile && len(applicableConfigKeys) == 0 {
		return true, "record has no tracked config keys applicable to " + configPath
	}
	if isEnvFile && len(envKeys) == 0 && len(applicableConfigKeys) == 0 {
		return true, "record has no tracked environment or config parameter keys for " + configPath
	}

	deltaEnvNorms := make([]string, len(deltaKeys))
	for i, dk := range deltaKeys {
		deltaEnvNorms[i] = normEnvName(dk)
	}
	var hits []string
	addHit := func(k string) {
		if !slices.Contains(hits, k) {
			hits = append(hits, k)
		}
	}
	for _, ack := range applicableConfigKeys {
		for _, dk := range deltaKeys {
			if keysOverlap(ack.key, dk) {
				addHit(ack.raw)
				break
			}
		}
	}
	for _, ek := range envKeys {
		en := normEnvName(ek)
		for i, dk := range deltaKeys {
			if ek == dk || envOverlap(en, deltaEnvNorms[i]) {
				addHit(ek)
				break
			}
		}
	}
	if len(hits) > 0 {
		slices.Sort(hits)
		return true, "recorded parameter keys intersect changed config " + configPath + " (" + strings.Join(hits, ", ") + ")"
	}
	return false, ""
}
