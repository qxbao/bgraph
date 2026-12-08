package runner

import (
	"fmt"
	"sort"
	"strings"

	"github.com/qxbao/bgraph/internal/eco/ruby"
	"github.com/qxbao/bgraph/internal/model"
)

// minitestLoader is what Rake::TestTask's default loader does: require every file given on the command line.
const minitestLoader = "ARGV.each { |f| require File.expand_path(f) }"

const rubyNote = "ruby: the selected files of a project run in one process (per batch): global state leaking between files that are not selected together is not modeled"

// rubyConfig splits a Ruby unit's Config ("<Gemfile>" or "<Gemfile>|<lib,test>", internal/eco/ruby) into the Gemfile and
// the -I directories.
func rubyConfig(c string) (gemfile string, libs []string) {
	g, l, _ := strings.Cut(c, "|")
	if l != "" {
		libs = strings.Split(l, ",")
	}
	return g, libs
}

// rubyCommands turns selected Ruby units into commands: one per (project, runner, Config), run in the project directory with
// file paths relative to it.
//   - rspec:    [bundle exec] rspec <files>              (whole project: [bundle exec] rspec)
//   - rails:    bin/rails test <files>                   (whole project: bin/rails test)
//   - minitest: [bundle exec] ruby -I<dir>... -e "ARGV.each { |f| require File.expand_path(f) }" <files>
//     (whole project: [bundle exec] rake test)
//   - rake:     [bundle exec] rake test                  (a whole-project unit)
//   - cucumber: [bundle exec] cucumber --require features <files> (whole project: [bundle exec] cucumber)
//
// `bundle exec` is used when the project has a Gemfile (at or above its directory).
func rubyCommands(tests []model.SelectedTest, opt Options) ([]Command, []string) {
	type key struct{ project, runner, config, setup string }
	groups := map[key][]model.SelectedTest{}
	var keys []key
	for _, t := range tests {
		k := key{cleanProject(t.Project), t.Runner, t.Config, setupKey(t)}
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
	notes := []string{rubyNote}
	for _, k := range keys {
		rArgs, rEnv := groups[k][0].RunnerArgs, groups[k][0].RunnerEnv
		gemfile, libs := rubyConfig(k.config)
		var bundle []string
		if gemfile != "" {
			bundle = []string{"bundle", "exec"}
		}
		var prefix, whole, suffix []string
		switch k.runner {
		case "rspec":
			prefix = append(append([]string(nil), bundle...), "rspec")
			whole = append(append([]string(nil), prefix...), rArgs...)
			suffix = rArgs
		case ruby.RunnerCucumber:
			base := append(append([]string(nil), bundle...), "cucumber")
			whole = append(append([]string(nil), base...), rArgs...)
			// Some Cucumber versions search for support relative to the selected
			// feature. Load the full conventional support tree in every batch.
			prefix = append(append([]string(nil), base...), "--require", "features")
			suffix = rArgs
		case "rails":
			prefix = []string{"bin/rails", "test"}
			whole = append(append([]string(nil), prefix...), rArgs...)
			suffix = rArgs
		case "minitest":
			prefix = append([]string(nil), bundle...)
			prefix = append(prefix, "ruby")
			for _, l := range libs {
				prefix = append(prefix, "-I"+l)
			}
			// Minitest's loader requires every argument after -e as a file, so runner_args are Ruby interpreter options before -e (rbdyn.Argv).
			prefix = append(prefix, rArgs...)
			prefix = append(prefix, "-e", minitestLoader)
			whole = append(append([]string(nil), bundle...), "rake", "test")
		default: // rake
			whole = append(append(append([]string(nil), bundle...), "rake", "test"), rArgs...)
		}
		var args []string
		all := prefix == nil
		for _, t := range groups[k] {
			if t.Whole {
				all = true
				continue
			}
			files := t.Files
			if len(files) == 0 {
				files = []string{t.Unit}
			}
			for _, f := range files {
				rel, ok := relTo(k.project, f)
				if !ok {
					all = true
					continue
				}
				args = append(args, safeArg(rel))
			}
		}
		if all || len(args) == 0 {
			wholeEnv := mergeEnv(rEnv)
			if k.runner == "minitest" && len(rArgs) > 0 {
				// Whole minitest falls back to `rake test`; pass RUBYOPT-compatible Ruby interpreter flags cleanly.
				ropts, dropped := minitestRubyOpt(rArgs)
				if len(ropts) > 0 {
					prev := ""
					for _, kv := range wholeEnv {
						if v, ok := strings.CutPrefix(kv, "RUBYOPT="); ok {
							prev = v
						}
					}
					wholeEnv = mergeEnv(wholeEnv, "RUBYOPT="+strings.TrimSpace(prev+" "+strings.Join(ropts, " ")))
				}
				if len(dropped) > 0 {
					notes = append(notes, fmt.Sprintf("%s/minitest: runner_args %v cannot be represented in RUBYOPT for whole-project rake test and were omitted", k.project, dropped))
				}
			}
			cmds = append(cmds, Command{Runner: k.runner, Project: k.project, Argv: append([]string(nil), whole...), Env: wholeEnv,
				Note: "the test file set is computed (or a file lies outside the project): running the whole project"})
			notes = append(notes, k.project+"/"+k.runner+": running the whole project suite")
			continue
		}
		c, n := batchWith(k.runner, k.project, prefix, dedupeOrder(args, opt.failFast()), suffix, rEnv, maxArgs(opt))
		cmds = append(cmds, c...)
		notes = append(notes, n...)
	}
	return cmds, notes
}

// minitestRubyOpt converts minitest runner_args (Ruby interpreter flags) into whitespace-free switches valid in CRuby's
// RUBYOPT environment variable, returning any unrepresentable entries in dropped.
func minitestRubyOpt(args []string) (kept, dropped []string) {
	hasSpace := func(s string) bool { return strings.ContainsAny(s, " \t\r\n\v\f") }
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" || hasSpace(a) {
			dropped = append(dropped, a)
			continue
		}
		if a == "-I" || a == "-r" || a == "-E" {
			if i+1 < len(args) && args[i+1] != "" && !hasSpace(args[i+1]) {
				kept = append(kept, a+args[i+1])
				i++
			} else if i+1 < len(args) {
				dropped = append(dropped, a+" "+args[i+1])
				i++
			} else {
				dropped = append(dropped, a)
			}
			continue
		}
		if a == "--encoding" || a == "--external-encoding" || a == "--internal-encoding" || a == "--enable" || a == "--disable" {
			if i+1 < len(args) && args[i+1] != "" && !hasSpace(args[i+1]) {
				kept = append(kept, a+"="+args[i+1])
				i++
			} else if i+1 < len(args) {
				dropped = append(dropped, a+" "+args[i+1])
				i++
			} else {
				dropped = append(dropped, a)
			}
			continue
		}
		if a == "-v" {
			// CRuby rejects -v in RUBYOPT ("invalid switch in RUBYOPT: -v"), while --verbose is permitted.
			kept = append(kept, "--verbose")
			continue
		}
		if a == "-e" && i+1 < len(args) {
			dropped = append(dropped, a+" "+args[i+1])
			i++
			continue
		}
		if a == "-d" || a == "-w" || a == "-W" || a == "-U" || a == "--verbose" || a == "--debug" ||
			a == "--yjit" || a == "--jit" || a == "--mjit" || a == "--rjit" ||
			(strings.HasPrefix(a, "-I") && len(a) > 2) ||
			(strings.HasPrefix(a, "-r") && len(a) > 2) ||
			(strings.HasPrefix(a, "-E") && len(a) > 2) ||
			(strings.HasPrefix(a, "-W") && len(a) > 2) ||
			(strings.HasPrefix(a, "-K") && len(a) > 2) ||
			strings.HasPrefix(a, "--encoding=") || strings.HasPrefix(a, "--external-encoding=") || strings.HasPrefix(a, "--internal-encoding=") ||
			strings.HasPrefix(a, "--enable=") || strings.HasPrefix(a, "--disable=") ||
			strings.HasPrefix(a, "--enable-") || strings.HasPrefix(a, "--disable-") ||
			strings.HasPrefix(a, "--warnings=") ||
			strings.HasPrefix(a, "--yjit-") || strings.HasPrefix(a, "--jit-") || strings.HasPrefix(a, "--mjit-") || strings.HasPrefix(a, "--rjit-") {
			kept = append(kept, a)
			continue
		}
		dropped = append(dropped, a)
	}
	return kept, dropped
}
