package runner

import (
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/model"
)

// elixirCommands turns selected Elixir ExUnit test units into `mix test` commands, grouped by Mix project directory and
// runner setup ([runner_args]/[runner_env]); each runs inside its project directory (e.g. `.` or `apps/core`), with paths
// relative to it:
//   - conventional file units: `mix test [runner_args] <rel files...>`, split into batches when exceeding MaxArgChars;
//   - whole-project units (opaque mix.exs) or files outside the project directory: whole-project `mix test [runner_args]`.
//
// mix test has no pass-through: its options and the test paths share one command line, so runner_args go before the paths.
func elixirCommands(tests []model.SelectedTest, opt Options) ([]Command, []string) {
	type groupKey struct{ dir, setup string }
	type group struct {
		whole       bool
		files       []string
		rArgs, rEnv []string
	}
	groups := map[groupKey]*group{}
	var keys []groupKey
	for _, t := range tests {
		k := groupKey{cleanProject(t.Project), setupKey(t)}
		g := groups[k]
		if g == nil {
			g = &group{rArgs: t.RunnerArgs, rEnv: t.RunnerEnv}
			groups[k] = g
			keys = append(keys, k)
		}
		if t.Whole || elixir.IsWholeUnitID(t.Unit) {
			g.whole = true
			continue
		}
		files := t.Files
		if len(files) == 0 {
			files = []string{t.Unit}
		}
		for _, f := range files {
			rel, ok := relTo(k.dir, f)
			if !ok {
				g.whole = true
				continue
			}
			g.files = append(g.files, rel)
		}
	}
	if !opt.failFast() {
		slices.SortFunc(keys, func(a, b groupKey) int {
			if a.dir != b.dir {
				return strings.Compare(a.dir, b.dir)
			}
			return strings.Compare(a.setup, b.setup)
		})
	}
	var cmds []Command
	var notes []string
	for _, k := range keys {
		g := groups[k]
		prefix := append([]string{"mix", "test"}, g.rArgs...)
		if g.whole || len(g.files) == 0 {
			cmds = append(cmds, Command{
				Runner:  elixir.RunnerMix,
				Project: k.dir,
				Argv:    slices.Clone(prefix),
				Env:     mergeEnv(g.rEnv),
				Note:    "the test file set is not known file by file (or a file lies outside the project): running the whole Mix project",
			})
			continue
		}
		c, n := batchWith(elixir.RunnerMix, k.dir, prefix, dedupeOrder(g.files, opt.failFast()), nil, g.rEnv, maxArgs(opt))
		cmds = append(cmds, c...)
		notes = append(notes, n...)
	}
	return cmds, notes
}
