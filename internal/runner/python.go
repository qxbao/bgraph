package runner

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/qxbao/bgraph/internal/model"
)

// pytestNote is attached to every plan that uses an @argfile.
const pytestArgfileNote = "pytest: @<file> argument files need pytest >= 8.2 (the command line was too long for a direct list)"

// relFrom returns target (repo-relative) relative to the directory from (repo-relative), with ".." segments when needed.
func relFrom(from, to string) string {
	from, to = cleanProject(from), path.Clean(strings.ReplaceAll(to, "\\", "/"))
	if from == "." {
		return to
	}
	fp, tp := strings.Split(from, "/"), strings.Split(to, "/")
	if to == "." {
		tp = nil
	}
	i := 0
	for i < len(fp) && i < len(tp) && fp[i] == tp[i] {
		i++
	}
	parts := make([]string, 0, len(fp)-i+len(tp)-i)
	for j := i; j < len(fp); j++ {
		parts = append(parts, "..")
	}
	parts = append(parts, tp[i:]...)
	if len(parts) == 0 {
		return "."
	}
	return strings.Join(parts, "/")
}

// safeArg keeps a path from being read as an option or an @argfile.
func safeArg(p string) string {
	if strings.HasPrefix(p, "-") || strings.HasPrefix(p, "@") {
		return "./" + p
	}
	return p
}

// pythonExePrefix returns ["python"], ["uv", "run", "python"], or ["poetry", "run", "python"] according to the
// unit's configured launcher and Options.PythonLauncher.
func pythonExePrefix(unitLauncher string, opt Options) []string {
	l := unitLauncher
	if opt.PythonLauncher != "" {
		l = opt.PythonLauncher
	}
	switch l {
	case "uv":
		return []string{"uv", "run", "python"}
	case "poetry":
		return []string{"poetry", "run", "python"}
	default:
		return []string{"python"}
	}
}

// pythonCommands turns selected pytest, unittest, and Django units into commands: one per (project, runner, config, setup).
func pythonCommands(tests []model.SelectedTest, opt Options) ([]Command, []string, error) {
	type key struct{ runner, project, config, setup string }
	groups := map[key][]model.SelectedTest{}
	var keys []key
	for _, t := range tests {
		k := key{t.Runner, cleanProject(t.Project), t.Config, setupKey(t)}
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], t)
	}
	if !opt.failFast() {
		sort.Slice(keys, func(i, j int) bool {
			a, b := keys[i], keys[j]
			if a.project != b.project {
				return a.project < b.project
			}
			if a.runner != b.runner {
				return a.runner < b.runner
			}
			if a.config != b.config {
				return a.config < b.config
			}
			return a.setup < b.setup
		})
	}
	var cmds []Command
	var notes []string
	for _, k := range keys {
		var c []Command
		var n []string
		var err error
		switch k.runner {
		case "django":
			c, n = djangoCommands(k.project, k.config, groups[k], opt)
		case "unittest":
			c, n = unittestCommands(k.project, groups[k], opt)
		default:
			c, n, err = pytestCommands(k.project, k.config, k.setup, groups[k], opt)
		}
		if err != nil {
			return nil, nil, err
		}
		cmds = append(cmds, c...)
		notes = append(notes, n...)
	}
	return cmds, notes, nil
}

func pytestCommands(project, config, setup string, tests []model.SelectedTest, opt Options) ([]Command, []string, error) {
	rArgs, rEnv := tests[0].RunnerArgs, tests[0].RunnerEnv
	prefix := append(pythonExePrefix(tests[0].Launcher, opt), "-m", "pytest")
	if config != "" {
		prefix = append(prefix, "--rootdir", relFrom(project, path.Dir(config)), "-c", relFrom(project, config))
	} else {
		prefix = append(prefix, "--rootdir", ".")
	}
	var args []string
	whole := false
	for _, t := range tests {
		if t.Whole {
			whole = true
			continue
		}
		files := t.Files
		if len(files) == 0 {
			files = []string{t.Unit}
		}
		for _, f := range files {
			args = append(args, safeArg(relFrom(project, f)))
		}
	}
	if whole {
		return []Command{{Runner: "pytest", Project: project, Argv: append(slices.Clone(prefix), rArgs...), Env: mergeEnv(rEnv),
			Note: "test file set of the project is computed: running the whole project"}}, []string{project + "/pytest: running the whole project suite"}, nil
	}
	args = dedupeOrder(args, opt.failFast())
	max := maxArgs(opt)
	size := argLen(prefix) + argLen(args) + argLen(rArgs)
	if size > max && opt.ListDir != "" {
		if err := os.MkdirAll(opt.ListDir, 0o755); err != nil {
			return nil, nil, err
		}
		file := filepath.Join(opt.ListDir, "pytest-"+sanitize(project)+setupSlug(setup)+shardSlug(opt)+".txt")
		if err := os.WriteFile(file, []byte(strings.Join(args, "\n")+"\n"), 0o644); err != nil {
			return nil, nil, err
		}
		argv := append(append(slices.Clone(prefix), "@"+file), rArgs...)
		return []Command{{Runner: "pytest", Project: project, Argv: argv, Env: mergeEnv(rEnv), ListFile: file}}, []string{pytestArgfileNote}, nil
	}
	cmds, notes := batchWith("pytest", project, prefix, args, rArgs, rEnv, max)
	return cmds, notes, nil
}

// unittestCommands: `[uv run | poetry run] python -m unittest <dotted.module>...`, falling back to
// `[uv run | poetry run] python -m unittest discover` on Whole units or paths that cannot be expressed as dotted modules.
func unittestCommands(project string, tests []model.SelectedTest, opt Options) ([]Command, []string) {
	rArgs, rEnv := tests[0].RunnerArgs, tests[0].RunnerEnv
	prefix := append(pythonExePrefix(tests[0].Launcher, opt), "-m", "unittest")
	discover := func(note string) ([]Command, []string) {
		argv := append(append(slices.Clone(prefix), "discover"), rArgs...)
		return []Command{{Runner: "unittest", Project: project, Argv: argv, Env: mergeEnv(rEnv), Note: note}},
			[]string{fmt.Sprintf("%s/unittest: running unittest discover", project)}
	}
	var modules []string
	for _, t := range tests {
		if t.Whole {
			return discover("test file set of the project is computed: running unittest discover")
		}
		files := t.Files
		if len(files) == 0 {
			files = []string{t.Unit}
		}
		for _, f := range files {
			rel := relFrom(project, f)
			mod, ok := dottedPythonModule(rel)
			if !ok {
				return discover("a test file cannot be addressed as a dotted module from the project root: running unittest discover")
			}
			modules = append(modules, mod)
		}
	}
	cmds, notes := batchWith("unittest", project, prefix, dedupe(modules), rArgs, rEnv, maxArgs(opt))
	return cmds, notes
}

func dottedPythonModule(rel string) (string, bool) {
	if strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") || !strings.HasSuffix(rel, ".py") {
		return "", false
	}
	trimmed := strings.TrimSuffix(rel, ".py")
	if trimmed == "__init__" {
		return "", false
	}
	trimmed = strings.TrimSuffix(trimmed, "/__init__")
	parts := strings.Split(trimmed, "/")
	for _, part := range parts {
		if !validPyIdent(part) {
			return "", false
		}
	}
	return strings.Join(parts, "."), true
}

var pyKeywords = map[string]bool{
	"False": true, "None": true, "True": true, "and": true, "as": true, "assert": true, "async": true,
	"await": true, "break": true, "class": true, "continue": true, "def": true, "del": true, "elif": true,
	"else": true, "except": true, "finally": true, "for": true, "from": true, "global": true, "if": true,
	"import": true, "in": true, "is": true, "lambda": true, "nonlocal": true, "not": true, "or": true,
	"pass": true, "raise": true, "return": true, "try": true, "while": true, "with": true, "yield": true,
}

func validPyIdent(s string) bool {
	if s == "" || pyKeywords[s] {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if r != '_' && !unicode.IsLetter(r) {
				return false
			}
			continue
		}
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// djangoCommands: `[uv run | poetry run] python tests/runtests.py <labels>` (Django's own layout) or
// `[uv run | poetry run] python manage.py test <labels>`; labels are dotted module paths relative to the directory
// the driver imports from.
func djangoCommands(project, driver string, tests []model.SelectedTest, opt Options) ([]Command, []string) {
	rArgs, rEnv := tests[0].RunnerArgs, tests[0].RunnerEnv
	exe := pythonExePrefix(tests[0].Launcher, opt)
	var prefix []string
	base := project
	if path.Base(driver) == "manage.py" {
		prefix = append(exe, relFrom(project, driver), "test")
	} else {
		prefix = append(exe, relFrom(project, driver))
		if path.Base(driver) == "runtests.py" {
			base = path.Dir(driver)
		}
	}
	var labels []string
	for _, t := range tests {
		if t.Whole {
			return []Command{{Runner: "django", Project: project, Argv: append(slices.Clone(prefix), rArgs...), Env: mergeEnv(rEnv),
					Note: "test file set of the project is computed: running the whole suite"}},
				[]string{fmt.Sprintf("%s/django: running the whole suite", project)}
		}
		files := t.Files
		if len(files) == 0 {
			files = []string{t.Unit}
		}
		for _, f := range files {
			rel := relFrom(base, f)
			if strings.HasPrefix(rel, "../") || !strings.HasSuffix(rel, ".py") {
				return []Command{{Runner: "django", Project: project, Argv: append(slices.Clone(prefix), rArgs...), Env: mergeEnv(rEnv),
						Note: "a test file lies outside the label root: running the whole suite"}},
					[]string{fmt.Sprintf("%s/django: running the whole suite", project)}
			}
			labels = append(labels, strings.ReplaceAll(strings.TrimSuffix(rel, ".py"), "/", "."))
		}
	}
	cmds, notes := batchWith("django", project, prefix, dedupeOrder(labels, opt.failFast()), rArgs, rEnv, maxArgs(opt))
	return cmds, notes
}
