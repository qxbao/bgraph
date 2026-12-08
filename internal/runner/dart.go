package runner

import (
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/model"
)

const integrationNote = "integration tests run the app on a device or emulator: pass -d <device> when more than one is available"

// dartCommands turns selected Dart units into commands, one per package directory (run there, paths relative to it):
//   - `dart test <files>` or `flutter test <files>`; a whole unit, a file outside the package or a command line over the
//     limit runs the package's whole suite (`dart test` / `flutter test` with no path);
//   - integration_test/ files of a Flutter package: a separate `flutter test <files>` (a whole `flutter test integration_test`
//     when the list is too long), which needs a device.
func dartCommands(tests []model.SelectedTest, opt Options) []Command {
	type pkgKey struct{ dir, setup string }
	type group struct {
		runner             string
		whole              bool
		files, integration []string
		rArgs, rEnv        []string
	}
	groups := map[pkgKey]*group{}
	var keys []pkgKey
	for _, t := range tests {
		dir := cleanProject(t.Project)
		k := pkgKey{dir, setupKey(t)}
		g := groups[k]
		if g == nil {
			g = &group{runner: dart.RunnerDart, rArgs: t.RunnerArgs, rEnv: t.RunnerEnv}
			groups[k] = g
			keys = append(keys, k)
		}
		if t.Runner == dart.RunnerFlutter {
			g.runner = dart.RunnerFlutter
		}
		if t.Whole || dart.IsWholeUnitID(t.Unit) {
			g.whole = true
			continue
		}
		files := t.Files
		if len(files) == 0 {
			files = []string{t.Unit}
		}
		for _, f := range files {
			rel, ok := relTo(dir, f)
			switch {
			case !ok:
				g.whole = true
			case strings.HasPrefix(rel, "integration_test/"):
				g.integration = append(g.integration, rel)
			default:
				g.files = append(g.files, rel)
			}
		}
	}
	if !opt.failFast() {
		slices.SortFunc(keys, func(a, b pkgKey) int {
			if a.dir != b.dir {
				return strings.Compare(a.dir, b.dir)
			}
			return strings.Compare(a.setup, b.setup)
		})
	}
	var cmds []Command
	for _, k := range keys {
		g := groups[k]
		// dart test and flutter test have no pass-through: every argument after `--` is a test path (package:args rest).
		// runner_args therefore all go before the test paths; a `--` among them only ends option parsing, and the paths
		// that follow stay paths.
		preDash, postDash := g.rArgs, []string(nil)
		env := mergeEnv(g.rEnv)
		prefix := append([]string{g.runner, "test"}, preDash...)
		wholeArgv := append(slices.Clone(prefix), postDash...)
		switch {
		case g.whole:
			cmds = append(cmds, Command{Runner: g.runner, Project: k.dir, Argv: wholeArgv, Env: slices.Clone(env),
				Note: "the test file set is not known file by file (or a file lies outside the package): running the whole package"})
		case len(g.files) > 0:
			argv := append(append(slices.Clone(prefix), dedupeOrder(g.files, opt.failFast())...), postDash...)
			c := Command{Runner: g.runner, Project: k.dir, Argv: argv, Env: slices.Clone(env)}
			if len(strings.Join(argv, " ")) > maxArgs(opt) {
				c.Argv, c.Note = wholeArgv, "the file list exceeds the command-line limit: running the whole package"
			}
			cmds = append(cmds, c)
		}
		if len(g.integration) > 0 {
			argv := append(append(append([]string{dart.RunnerFlutter, "test"}, preDash...), dedupeOrder(g.integration, opt.failFast())...), postDash...)
			c := Command{Runner: dart.RunnerFlutter, Project: k.dir, Argv: argv, Env: slices.Clone(env), Note: integrationNote}
			if len(strings.Join(argv, " ")) > maxArgs(opt) {
				c.Argv = append(append(append([]string{dart.RunnerFlutter, "test"}, preDash...), "integration_test"), postDash...)
				c.Note = "the file list exceeds the command-line limit: running every integration test; " + integrationNote
			}
			cmds = append(cmds, c)
		}
	}
	return cmds
}
