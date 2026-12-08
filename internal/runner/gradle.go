package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/qxbao/bgraph/internal/eco/jvm"
	"github.com/qxbao/bgraph/internal/model"
)

const (
	gradleNote = "gradle: a remote build cache already avoids re-running unchanged tests; here the value is skipping configuration and compilation of unaffected projects. " +
		"A project without a `test` task (no java plugin) makes `:<project>:test` fail"
)

// gradleCommands: `gradlew :a:test :b:test` in the build directory.
func gradleCommands(k jvmKey, tests []model.SelectedTest, opt Options) ([]Command, []string) {
	rArgs, rEnv := tests[0].RunnerArgs, tests[0].RunnerEnv
	tool := launcher(k.root, k.wrapper, "gradle", ".bat")
	var tasks []string
	filters := map[string][]string{}
	var notes []string
	for _, t := range tests {
		_, _, pp, ok := jvm.ParseUnitID(t.Unit)
		if !ok {
			pp = t.Package
		}
		task := pp + ":test"
		if pp == "" || pp == ":" {
			pp, task = ":", ":test"
		}
		switch {
		case t.ClassFilter && opt.ListDir == "":
			notes = append(notes, "gradle: the dynamic class layer narrowed "+pp+" but a class filter needs an init script (--list-dir): running all its tests")
		case t.ClassFilter && len(t.Classes) == 0:
			// The class layer kept no class: compile the tests, run nothing (docs/dynamic-layer.md §9.1).
			task = strings.TrimSuffix(task, "test") + "testClasses"
		case t.ClassFilter:
			filters[pp] = append(filters[pp], t.Classes...)
		}
		tasks = append(tasks, task)
	}
	prefix := []string{tool}
	initFile := ""
	if len(filters) > 0 {
		file, err := gradleFilterScript(opt.ListDir, k.root, k.setup, shardSlug(opt), filters)
		if err != nil {
			return nil, []string{"gradle: cannot write the class filter init script: " + err.Error()}
		}
		initFile = file
		prefix = append(prefix, "-I", file)
	}
	// --tests is an option of the Test task, not of Gradle: it must follow each test task it applies to (before the first
	// task Gradle rejects it, and after a task it binds to that task only). Gradle ANDs command-line --tests patterns with
	// the build-script includes of the class filter init script (ClassTestSelectionMatcher.matchesIncludeTest), so the
	// user's filter and the class layer's narrowing combine as an intersection.
	userTests, rArgs := gradleUserTests(rArgs)
	prefix = append(prefix, rArgs...)
	orderedTasks := dedupeOrder(tasks, opt.failFast())
	if len(userTests) > 0 {
		cmds, bn := gradleBatchWithTaskOptions(k.root, prefix, orderedTasks, userTests, rEnv, maxArgs(opt))
		for i := range cmds {
			if initFile != "" {
				cmds[i].ListFile = initFile
			}
		}
		return cmds, append(append([]string{gradleNote}, notes...), bn...)
	}
	cmds, bn := batchWith(jvm.RunnerGradle, k.root, prefix, orderedTasks, nil, rEnv, maxArgs(opt))
	for i := range cmds {
		if initFile != "" {
			cmds[i].ListFile = initFile
		}
	}
	return cmds, append(append([]string{gradleNote}, notes...), bn...)
}

// gradleUserTests removes the --tests options (--tests X, --tests=X) from runner_args and returns them as `--tests X` pairs.
func gradleUserTests(args []string) (opts, rest []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--tests" && i+1 < len(args):
			opts = append(opts, "--tests", args[i+1])
			i++
		case strings.HasPrefix(a, "--tests="):
			opts = append(opts, "--tests", strings.TrimPrefix(a, "--tests="))
		default:
			rest = append(rest, a)
		}
	}
	return opts, rest
}

// gradleBatchWithTaskOptions is batchWith for Gradle tasks that carry the user's --tests options: each test task is followed
// by them (testClasses tasks take no --tests), and a task never leaves its options behind in another batch.
func gradleBatchWithTaskOptions(root string, prefix, tasks, testsOpts, env []string, max int) ([]Command, []string) {
	var groups [][]string
	var cur []string
	base := argLen(prefix)
	size := base
	for _, task := range tasks {
		item := []string{task}
		if strings.HasSuffix(task, ":test") {
			item = append(item, testsOpts...)
		}
		n := argLen(item)
		if len(cur) > 0 && size+n > max {
			groups = append(groups, cur)
			cur, size = nil, base
		}
		cur = append(cur, item...)
		size += n
	}
	if len(cur) > 0 {
		groups = append(groups, cur)
	}
	merged := mergeEnv(env)
	cmds := make([]Command, 0, len(groups))
	for i, g := range groups {
		c := Command{Runner: jvm.RunnerGradle, Project: root, Argv: append(slices.Clone(prefix), g...), Env: slices.Clone(merged)}
		if len(groups) > 1 {
			c.Batch, c.Batches = i+1, len(groups)
			c.Note = "batched: session-scoped fixtures re-run in every batch; exit codes must be merged (take the largest error code)"
		}
		cmds = append(cmds, c)
	}
	var notes []string
	if len(groups) > 1 {
		notes = append(notes, fmt.Sprintf("%s/%s: split into %d batches because the command line exceeds %d characters; batching changes session-scoped fixtures and how exit codes are merged", root, jvm.RunnerGradle, len(groups), max))
	}
	return cmds, notes
}

// gradleFilterScript writes an init script that restricts the Test tasks of each narrowed project to its kept classes and
// their nested classes (docs/dynamic-layer.md §9.6), with failOnNoMatchingTests = false (a kept type of a changed test file may be
// no test class).
func gradleFilterScript(dir, root, setup, shardSuffix string, filters map[string][]string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("// bgraph: test classes kept by the dynamic class layer (docs/dynamic-layer.md §9.6)\ndef bgraphFilters = [\n")
	paths := make([]string, 0, len(filters))
	for p := range filters {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		var qs []string
		for _, c := range dedupe(filters[p]) {
			qs = append(qs, groovyString(c), groovyString(c+"$*"))
		}
		fmt.Fprintf(&b, "  %s: [%s],\n", groovyString(p), strings.Join(qs, ", "))
	}
	b.WriteString("]\nallprojects { p ->\n  def f = bgraphFilters[p.path]\n  if (f != null) {\n    p.tasks.withType(Test).configureEach { t ->\n" +
		"      t.filter.failOnNoMatchingTests = false\n      f.each { t.filter.includeTestsMatching(it) }\n    }\n  }\n}\n")
	file := filepath.Join(dir, "gradle-classes-"+sanitize(root)+setupSlug(setup)+shardSuffix+".gradle")
	return file, os.WriteFile(file, []byte(b.String()), 0o644)
}

// groovyString quotes s as a single-quoted Groovy string (no interpolation).
func groovyString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(s) + "'"
}
