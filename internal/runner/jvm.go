package runner

import (
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/eco/jvm"
	"github.com/qxbao/bgraph/internal/model"
)

const (
	sbtNote  = "sbt: one sbt invocation compiles upstream dependsOn subprojects automatically and runs each selected <subproject>/test task"
	millNote = "mill: one Mill invocation compiles upstream moduleDeps automatically and runs each selected <module>.<test module> target"
)

// sbtCommands turns selected sbt units of one build into `sbt <subproject>/test ...` (or `sbt test` for a single-project or whole build).
// The tests of one call share their [runner_args] and [runner_env] (jvmCommands groups by setupKey): the args go before the
// tasks.
func sbtCommands(k jvmKey, tests []model.SelectedTest, opt Options) ([]Command, []string) {
	tool := launcher(k.root, k.wrapper, "sbt", ".bat")
	rArgs, rEnv := tests[0].RunnerArgs, tests[0].RunnerEnv
	prefix := append([]string{tool}, rArgs...)
	var tasks []string
	whole := false
	for _, t := range tests {
		if t.Whole {
			whole = true
			break
		}
		_, _, pp, ok := jvm.ParseUnitID(t.Unit)
		sub := strings.TrimPrefix(pp, ":")
		if !ok {
			sub = strings.TrimPrefix(t.Package, ":")
		}
		if strings.ContainsAny(sub, "/\n\r;\"") {
			whole = true
			break
		}
		if sub == "" {
			tasks = append(tasks, "test")
		} else {
			tasks = append(tasks, sub+"/test")
		}
	}
	if whole {
		return []Command{{
			Runner:  jvm.RunnerSbt,
			Project: k.root,
			Argv:    append(slices.Clone(prefix), "test"),
			Env:     mergeEnv(rEnv),
			Note:    "the subproject set of this sbt build is computed or cannot be passed individually: running the whole build",
		}}, []string{sbtNote}
	}
	cmds, bn := batchWith(jvm.RunnerSbt, k.root, prefix, dedupeOrder(tasks, opt.failFast()), nil, rEnv, maxArgs(opt))
	return cmds, append([]string{sbtNote}, bn...)
}

// millCommands turns selected Mill module units of one build into `mill <module>.<test module> ...` (or `mill __.test` when
// whole). Each unit lists the names of its module's test submodules in TestModules (test, it, tests...); a unit without any
// is not created by the analysis, and an old unit without the list falls back to `<module>.test`.
func millCommands(k jvmKey, tests []model.SelectedTest, opt Options) ([]Command, []string) {
	tool := launcher(k.root, k.wrapper, "mill", ".bat")
	rArgs, rEnv := tests[0].RunnerArgs, tests[0].RunnerEnv
	prefix := append([]string{tool}, rArgs...)
	var tasks []string
	whole := false
	for _, t := range tests {
		if t.Whole {
			whole = true
			break
		}
		_, _, pp, ok := jvm.ParseUnitID(t.Unit)
		mod := strings.ReplaceAll(strings.TrimPrefix(pp, ":"), ":", ".")
		if !ok {
			mod = t.Package
		}
		if mod == "" || strings.ContainsAny(mod, "/\n\r;\" ") {
			whole = true
			break
		}
		objs := t.TestModules
		if len(objs) == 0 {
			objs = []string{"test"}
		}
		for _, o := range objs {
			tasks = append(tasks, mod+"."+o)
		}
	}
	if whole {
		return []Command{{
			Runner:  jvm.RunnerMill,
			Project: k.root,
			Argv:    append(slices.Clone(prefix), "__.test"),
			Env:     mergeEnv(rEnv),
			Note:    "the module set of this Mill build is computed or root-scoped: running every test module",
		}}, []string{millNote}
	}
	// Mill reads every argument after the first task as that task's arguments (`mill app.test core.test` runs app.test with
	// the test filter "core.test"), so the tasks are separated with `+`. Each task is padded by the two characters its
	// separator adds while batching, so batches still respect the command-line limit.
	const pad = "\x00\x00"
	padded := make([]string, 0, len(tasks))
	for _, t := range dedupeOrder(tasks, opt.failFast()) {
		padded = append(padded, t+pad)
	}
	cmds, bn := batchWith(jvm.RunnerMill, k.root, prefix, padded, nil, rEnv, maxArgs(opt))
	for i := range cmds {
		argv := slices.Clone(cmds[i].Argv[:len(prefix)])
		for j, a := range cmds[i].Argv[len(prefix):] {
			if j > 0 {
				argv = append(argv, "+")
			}
			argv = append(argv, strings.TrimSuffix(a, pad))
		}
		cmds[i].Argv = argv
	}
	return cmds, append([]string{millNote}, bn...)
}
