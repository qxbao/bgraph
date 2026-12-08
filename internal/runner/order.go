package runner

import (
	"path"
	"sort"

	"github.com/qxbao/bgraph/internal/eco/jvm"
	"github.com/qxbao/bgraph/internal/eco/rust"
	"github.com/qxbao/bgraph/internal/eco/zig"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
)

func (o Options) failFast() bool {
	ord, ok := rules.NormalizeOrder(o.Order)
	return ok && ord == rules.OrderFailFast
}

func dedupeOrder(in []string, preserve bool) []string {
	if !preserve {
		return dedupe(in)
	}
	m := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !m[s] {
			m[s] = true
			out = append(out, s)
		}
	}
	return out
}

// orderCommandsFailFast stably reorders emitted commands across ecosystems by the earliest index in tests
// belonging to each command's (runnerFamily, project) group, preserving intra-group command order.
func orderCommandsFailFast(cmds []Command, tests []model.SelectedTest) []Command {
	if len(cmds) <= 1 || len(tests) == 0 {
		return cmds
	}
	type rankKey struct{ runner, project string }
	best := make(map[rankKey]int, len(tests))
	record := func(r, p string, idx int) {
		k := rankKey{r, cleanProject(p)}
		if prev, ok := best[k]; !ok || idx < prev {
			best[k] = idx
		}
	}
	for idx, t := range tests {
		switch t.Runner {
		case "dotnet":
			record("dotnet", ".", idx)
			if t.Package != "" {
				record("dotnet", t.Package, idx)
			}
			record("dotnet", t.Project, idx)
		case "cargo":
			dir, _, _, ok := rust.ParseUnitID(t.Unit)
			if !ok {
				dir = t.Project
			}
			record("cargo", dir, idx)
		case jvm.RunnerMaven, jvm.RunnerGradle, jvm.RunnerSbt, jvm.RunnerMill:
			bf, _ := jvm.ParseLaunchConfig(t.Config)
			root := "."
			if bf != "" {
				root = path.Dir(bf)
			}
			record(t.Runner, root, idx)
		case zig.RunnerZigBuild, zig.RunnerZigTest:
			record(zig.RunnerZigBuild, t.Project, idx)
			record(zig.RunnerZigTest, t.Project, idx)
		default:
			record(t.Runner, t.Project, idx)
		}
	}

	type indexedCmd struct {
		cmd  Command
		rank int
		orig int
	}
	wrapped := make([]indexedCmd, len(cmds))
	for i, c := range cmds {
		rk := len(tests) + i
		if r, ok := best[rankKey{c.Runner, cleanProject(c.Project)}]; ok {
			rk = r
		} else if c.Runner == "dotnet" && len(c.Argv) >= 3 {
			// Match `dotnet test <proj>` or `dotnet test --project <proj>` specifically to its unit rank!
			projArg := c.Argv[2]
			if projArg == "--project" && len(c.Argv) >= 4 {
				projArg = c.Argv[3]
			}
			if r2, ok2 := best[rankKey{"dotnet", cleanProject(projArg)}]; ok2 {
				rk = r2
			}
		}
		wrapped[i] = indexedCmd{cmd: c, rank: rk, orig: i}
	}
	// Refine dotnet per-project rank even when Project == ".".
	for i := range wrapped {
		c := wrapped[i].cmd
		if c.Runner == "dotnet" && len(c.Argv) >= 3 {
			projArg := c.Argv[2]
			if projArg == "--project" && len(c.Argv) >= 4 {
				projArg = c.Argv[3]
			}
			if r2, ok2 := best[rankKey{"dotnet", cleanProject(projArg)}]; ok2 {
				wrapped[i].rank = r2
			}
		}
	}
	sort.SliceStable(wrapped, func(i, j int) bool {
		if wrapped[i].rank != wrapped[j].rank {
			return wrapped[i].rank < wrapped[j].rank
		}
		return wrapped[i].orig < wrapped[j].orig
	})
	out := make([]Command, len(cmds))
	for i, w := range wrapped {
		out[i] = w.cmd
	}
	return out
}

func ensureSelectionOrdered(sel model.Selection, opt Options) model.Selection {
	if !opt.failFast() {
		return sel
	}
	if sel.Order != rules.OrderFailFast && len(sel.Tests) > 1 {
		sel.Tests = selector.OrderSelectedFailFast(sel.Tests, nil)
		sel.Order = rules.OrderFailFast
	}
	return sel
}
