package runner

import (
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco/zig"
	"github.com/qxbao/bgraph/internal/model"
)

// zigCommands turns selected Zig units into runnable commands, grouped by project directory (and runner arguments):
//   - an opaque project unit (`zig:<dir>::all`) emits one `zig build test` and nothing else for the project;
//   - build-wired units emit one `zig build <step>` per distinct step (`test` for the default step; a unit whose root is
//     declared by several addTest targets lists every step it needs, separated by spaces, in Package);
//   - standalone or build-free test roots (`zig-test`) emit `zig test <rel-file>`. They are not dropped when the project
//     also runs `zig build test`: bgraph does not know whether that step runs them, so such a file may run twice.
//
// [runner_args] go after the step or the file (`zig build test <args>`, `zig test <file> <args>`), [runner_env] into Env.
func zigCommands(tests []model.SelectedTest, opt Options) []Command {
	type groupKey struct{ dir, setup string }
	type group struct {
		whole       bool
		buildSteps  []string
		testFiles   []string
		rArgs, rEnv []string
	}
	groups := map[groupKey]*group{}
	var keys []groupKey
	for _, t := range tests {
		dir := cleanProject(t.Project)
		k := groupKey{dir, setupKey(t)}
		g := groups[k]
		if g == nil {
			g = &group{rArgs: t.RunnerArgs, rEnv: t.RunnerEnv}
			groups[k] = g
			keys = append(keys, k)
		}
		unitDir, target, ok := zig.ParseUnitID(t.Unit)
		if t.Whole || !ok || unitDir != dir || target == "" {
			g.whole = true
			continue
		}
		switch t.Runner {
		case zig.RunnerZigBuild:
			steps := strings.Fields(t.Package)
			if len(steps) == 0 {
				steps = []string{"test"}
			}
			g.buildSteps = append(g.buildSteps, steps...)
		case zig.RunnerZigTest:
			file := target
			if t.Package != "" {
				file = t.Package
			}
			g.testFiles = append(g.testFiles, file)
		default:
			g.whole = true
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
	for _, k := range keys {
		g := groups[k]
		env := mergeEnv(g.rEnv)
		cmd := func(runner string, note string, argv ...string) Command {
			return Command{Runner: runner, Project: k.dir, Argv: append(argv, g.rArgs...), Env: slices.Clone(env), Note: note}
		}
		if g.whole {
			cmds = append(cmds, cmd(zig.RunnerZigBuild,
				"build.zig test targets could not be determined statically: running the whole project test step",
				"zig", "build", "test"))
			continue
		}
		// `test` first, then the named steps in order.
		steps := dedupe(g.buildSteps)
		slices.SortStableFunc(steps, func(a, b string) int {
			switch {
			case a == b:
				return 0
			case a == "test":
				return -1
			case b == "test":
				return 1
			}
			return strings.Compare(a, b)
		})
		for _, s := range steps {
			cmds = append(cmds, cmd(zig.RunnerZigBuild, "", "zig", "build", s))
		}
		for _, f := range dedupeOrder(g.testFiles, opt.failFast()) {
			cmds = append(cmds, cmd(zig.RunnerZigTest, "", "zig", "test", f))
		}
	}
	return cmds
}
