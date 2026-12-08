package runner

import (
	"fmt"
	"sort"
	"strings"

	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/model"
)

// goNote is attached to every plan that contains go commands.
const goNote = "go: one `go test` per module, run in the module directory with package paths relative to it (a go.work above it still applies); go test has no argument file, so long lists are split into batches"

// goArgsSeps are the tokens after which `go test` passes every argument to the test binary (cmd/go testflag.go: -args and
// --args, and a `--` terminator, which go test keeps with the arguments that follow it). Package paths must come before them.
var goArgsSeps = []string{"-args", "--args", "--"}

// goRunFilter returns the -run value that runs exactly the given top-level test functions ("^$": none, the package is still
// compiled and vetted).
func goRunFilter(names []string) string {
	if len(names) == 0 {
		return "^$"
	}
	return "^(" + strings.Join(names, "|") + ")$"
}

// goCommands turns selected Go package units into `go test ./<rel> ...` commands, one group per module (Project). A unit whose ID
// cannot be interpreted, or that lies outside its module directory, makes the module run whole (`go test ./...`). A unit narrowed
// by the Go layer (ClassFilter) gets a command of its own with `-run '^(A|B)$'` (`-run '^$'` when no function is kept: the
// package still compiles and vets); when that command line is too long the unit runs whole with the others.
func goCommands(tests []model.SelectedTest, opt Options) ([]Command, []string) {
	type modKey struct{ mod, setup string }
	type modGroup struct {
		pkgs     []string
		whole    bool
		filtered []Command
		rArgs    []string
		rEnv     []string
	}
	groups := map[modKey]*modGroup{}
	var keys []modKey
	var notes []string
	for _, t := range tests {
		mod := cleanProject(t.Project)
		k := modKey{mod, setupKey(t)}
		g, exists := groups[k]
		if !exists {
			g = &modGroup{rArgs: t.RunnerArgs, rEnv: t.RunnerEnv}
			groups[k] = g
			keys = append(keys, k)
		}
		dir, ok := golang.ParseUnitID(t.Unit)
		rel := ""
		if ok {
			rel, ok = relDir(mod, dir)
		}
		if !ok {
			g.whole = true
			continue
		}
		if t.ClassFilter {
			preArgs, postArgs := splitAtToken(g.rArgs, goArgsSeps...)
			argv := make([]string, 0, 5+len(preArgs)+len(postArgs))
			argv = append(argv, "go", "test")
			argv = append(argv, preArgs...)
			argv = append(argv, "-run", goRunFilter(t.Classes), rel)
			argv = append(argv, postArgs...)
			if len(strings.Join(argv, " ")) <= maxArgs(opt) {
				note := fmt.Sprintf("Go layer: %d test functions", len(t.Classes))
				if len(t.Classes) == 0 {
					note = "Go layer: no test function is affected; the package is still compiled and vetted"
				}
				g.filtered = append(g.filtered, Command{Runner: golang.Runner, Project: mod, Argv: argv, Env: mergeEnv(g.rEnv), Note: note})
				continue
			}
			notes = append(notes, fmt.Sprintf("go: the %d test functions kept by the Go layer for %s do not fit on one command line: the whole package runs", len(t.Classes), t.Unit))
		}
		g.pkgs = append(g.pkgs, rel)
	}
	if !opt.failFast() {
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].mod != keys[j].mod {
				return keys[i].mod < keys[j].mod
			}
			return keys[i].setup < keys[j].setup
		})
	}
	var cmds []Command
	for _, k := range keys {
		g := groups[k]
		preArgs, postArgs := splitAtToken(g.rArgs, goArgsSeps...)
		prefix := append([]string{"go", "test"}, preArgs...)
		if g.whole {
			argv := append(append([]string(nil), prefix...), "./...")
			argv = append(argv, postArgs...)
			cmds = append(cmds, Command{Runner: golang.Runner, Project: k.mod, Argv: argv, Env: mergeEnv(g.rEnv),
				Note: "a selected unit could not be placed in the module: running the whole module"})
			continue
		}
		if len(g.pkgs) > 0 {
			c, n := batchWith(golang.Runner, k.mod, prefix, dedupeOrder(g.pkgs, opt.failFast()), postArgs, g.rEnv, maxArgs(opt))
			cmds = append(cmds, c...)
			notes = append(notes, n...)
		}
		cmds = append(cmds, g.filtered...)
	}
	return cmds, append(notes, goNote)
}

// relDir returns the package directory dir as a `go test` argument relative to the module directory mod ("." or "./a/b").
func relDir(mod, dir string) (string, bool) {
	if dir == mod {
		return ".", true
	}
	rel, ok := relTo(mod, dir)
	if !ok || rel == "" || rel == "." {
		return "", false
	}
	return "./" + rel, true
}
