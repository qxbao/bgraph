package elixir

import (
	"path"
	"strings"
)

// Name is the ecosystem name.
const Name = "elixir"

// RunnerMix is the Mix / ExUnit test runner name.
const RunnerMix = "mix"

// AnalyzerVersion must be bumped whenever analysis rules change to invalidate cached snapshots.
const AnalyzerVersion = "elixir-2"

const wholePrefix = "<elixir-all-tests:"

// UnitID returns the stable test unit ID for a test file relFile inside project dir.
// For conventional ExUnit test files, the ID is the repo-relative path of the test file.
func UnitID(dir, relFile string) string {
	relFile = path.Clean(strings.ReplaceAll(relFile, "\\", "/"))
	if dir == "" || dir == "." {
		return relFile
	}
	return path.Join(path.Clean(strings.ReplaceAll(dir, "\\", "/")), relFile)
}

// WholeUnitID returns the opaque whole-suite unit ID for project dir (used when mix.exs cannot be read statically).
func WholeUnitID(dir string) string {
	dir = path.Clean(strings.ReplaceAll(dir, "\\", "/"))
	if dir == "" {
		dir = "."
	}
	return wholePrefix + dir + ">"
}

// IsWholeUnitID reports whether id is a whole-project unit ID produced by WholeUnitID.
func IsWholeUnitID(id string) bool {
	_, ok := ParseWholeUnitID(id)
	return ok
}

// DynamicSource reports whether p is an Elixir source file (.ex or .exs) observed by the BEAM :cover dynamic layer.
func DynamicSource(p string) bool {
	ext := path.Ext(p)
	return ext == ".ex" || ext == ".exs"
}

// ParseWholeUnitID extracts the project directory from a WholeUnitID.
func ParseWholeUnitID(id string) (string, bool) {
	s, ok := strings.CutPrefix(id, wholePrefix)
	if !ok || !strings.HasSuffix(s, ">") || len(s) < 2 {
		return "", false
	}
	return strings.TrimSuffix(s, ">"), true
}

// ParseUnitID parses an Elixir unit ID into its project/directory, test file path, and whole-suite flag.
// For a WholeUnitID, dir is the project directory, file is "", and whole is true.
// For a file-granular unit ID, dir is path.Dir(id), file is id, and whole is false.
func ParseUnitID(id string) (dir, file string, whole bool, ok bool) {
	if d, isWhole := ParseWholeUnitID(id); isWhole {
		return d, "", true, true
	}
	clean := path.Clean(strings.ReplaceAll(id, "\\", "/"))
	if clean == "" || clean == "." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || !strings.HasSuffix(clean, ".exs") {
		return "", "", false, false
	}
	return path.Dir(clean), clean, false, true
}

func joinDir(dir, rel string) string {
	if dir == "" || dir == "." {
		return path.Clean(rel)
	}
	return path.Join(dir, rel)
}
