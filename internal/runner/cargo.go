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

	"github.com/qxbao/bgraph/internal/eco/rust"
	"github.com/qxbao/bgraph/internal/model"
)

// cargoNote is attached to every plan that contains cargo commands.
const cargoNote = "cargo: running a subset with -p changes feature unification compared to a full workspace run"

// cargoCommands turns selected Cargo-target units into `cargo test` (or `cargo nextest run` when configured) commands,
// one per package and runner setup (plus a separate `cargo test --doc` command, because cargo cannot combine --doc with
// other target selectors and cargo-nextest does not execute doctests). Units are addressed by package name (-p) when the
// unit carries it, otherwise by --manifest-path. A unit narrowed by the Rust layer (ClassFilter) gets a command of its own
// with `-- --exact <name>...` (or `-E 'test(=fn1) | test(=fn2)'` under nextest; `--no-run` when no function is kept: the
// target still compiles); when that command line exceeds maxArgs(opt) the target runs whole with the others. [runner_args]
// go after the target selectors; their part after `--` (test-binary arguments) goes after `--exact <name>...` on a narrowed
// command.
func cargoCommands(tests []model.SelectedTest, opt Options) ([]Command, []string) {
	type pkgKey struct {
		dir, name, setup string
		nextest          bool
	}
	type filteredCmd struct {
		unit string
		cmd  Command
	}
	type group struct {
		flags    []string // "--lib", "--test", "a", ...
		doc      bool
		filtered []filteredCmd
		rArgs    []string
		rEnv     []string
	}
	groups := map[pkgKey]*group{}
	var keys []pkgKey
	var notes []string
	for _, t := range tests {
		dir, kind, name, ok := rust.ParseUnitID(t.Unit)
		if !ok {
			// An ID we cannot interpret: run the whole package rather than drop it.
			dir, kind = cleanProject(t.Project), ""
		}
		cdir := cleanProject(dir)
		useNextest := resolveRustNextest(t, cdir, opt)
		k := pkgKey{cdir, t.Package, setupKey(t), useNextest}
		g := groups[k]
		if g == nil {
			g = &group{rArgs: t.RunnerArgs, rEnv: t.RunnerEnv}
			groups[k] = g
			keys = append(keys, k)
		}
		if t.ClassFilter && ok && (kind == rust.KindLib || kind == rust.KindBin || kind == rust.KindTest) {
			sel := cargoPkgSel(k.dir, k.name)
			tf := cargoTargetFlag(kind, name)
			pre, post := cargoSplitArgs(g.rArgs)
			env := mergeEnv(g.rEnv)
			runName := "cargo"
			baseCmd := []string{"cargo", "test"}
			if k.nextest {
				runName = "nextest"
				baseCmd = []string{"cargo", "nextest", "run"}
			}
			if len(t.Classes) == 0 {
				argv := append(append(slices.Clone(baseCmd), sel...), tf...)
				argv = append(argv, "--no-run")
				argv = append(argv, pre...)
				g.filtered = append(g.filtered, filteredCmd{unit: t.Unit, cmd: Command{
					Runner:  runName,
					Project: k.dir,
					Argv:    argv,
					Env:     env,
					Note:    "Rust layer: no test function is affected; the target is still compiled",
				}})
				continue
			}
			if k.nextest {
				if expr, okExpr := nextestFilterExpr(t.Classes); okExpr {
					argv := append(append(slices.Clone(baseCmd), sel...), tf...)
					argv = append(argv, pre...)
					argv = append(argv, "-E", expr)
					if len(post) > 0 {
						argv = append(argv, "--")
						argv = append(argv, post...)
					}
					if len(strings.Join(argv, " ")) <= maxArgs(opt) {
						g.filtered = append(g.filtered, filteredCmd{unit: t.Unit, cmd: Command{
							Runner:  "nextest",
							Project: k.dir,
							Argv:    argv,
							Env:     slices.Clone(env),
							Note:    fmt.Sprintf("Rust layer: %d test functions", len(t.Classes)),
						}})
						continue
					}
				}
				notes = append(notes, fmt.Sprintf("nextest: the %d test functions kept by the Rust layer for %s do not fit on one command line: the whole target runs", len(t.Classes), t.Unit))
			} else {
				argv := append(append(slices.Clone(baseCmd), sel...), tf...)
				argv = append(argv, pre...)
				argv = append(argv, "--", "--exact")
				argv = append(argv, t.Classes...)
				argv = append(argv, post...)
				if len(strings.Join(argv, " ")) <= maxArgs(opt) {
					g.filtered = append(g.filtered, filteredCmd{unit: t.Unit, cmd: Command{
						Runner:  "cargo",
						Project: k.dir,
						Argv:    argv,
						Env:     slices.Clone(env),
						Note:    fmt.Sprintf("Rust layer: %d test functions", len(t.Classes)),
					}})
					continue
				}
				notes = append(notes, fmt.Sprintf("cargo: the %d test functions kept by the Rust layer for %s do not fit on one command line: the whole target runs", len(t.Classes), t.Unit))
			}
		}
		switch kind {
		case rust.KindLib:
			g.flags = append(g.flags, "--lib")
		case rust.KindDoc:
			g.doc = true
		case rust.KindBin:
			g.flags = append(g.flags, "--bin", name)
		case rust.KindTest:
			g.flags = append(g.flags, "--test", name)
		case rust.KindBench:
			g.flags = append(g.flags, "--bench", name)
		case rust.KindExample:
			g.flags = append(g.flags, "--example", name)
		default:
			g.flags = append(g.flags, "--all-targets")
			g.doc = true
		}
	}
	if !opt.failFast() {
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].dir != keys[j].dir {
				return keys[i].dir < keys[j].dir
			}
			if keys[i].name != keys[j].name {
				return keys[i].name < keys[j].name
			}
			if keys[i].nextest != keys[j].nextest {
				return !keys[i].nextest && keys[j].nextest
			}
			return keys[i].setup < keys[j].setup
		})
	}
	var cmds []Command
	for _, k := range keys {
		g := groups[k]
		env := mergeEnv(g.rEnv)
		sel := cargoPkgSel(k.dir, k.name)
		if len(g.flags) > 0 {
			runName := "cargo"
			baseCmd := []string{"cargo", "test"}
			if k.nextest {
				runName = "nextest"
				baseCmd = []string{"cargo", "nextest", "run"}
			}
			argv := append(baseCmd, sel...)
			argv = append(argv, dedupeFlags(g.flags)...)
			argv = append(argv, g.rArgs...)
			cmds = append(cmds, Command{Runner: runName, Project: k.dir, Argv: argv, Env: slices.Clone(env)})
		}
		if g.doc {
			// Fail-closed: cargo-nextest does not run doctests, so KindDoc ALWAYS runs via `cargo test --doc`.
			argv := append([]string{"cargo", "test"}, sel...)
			argv = append(argv, "--doc")
			argv = append(argv, cargoDocArgs(g.rArgs)...)
			docNote := "cargo cannot combine --doc with other target selectors"
			if k.nextest {
				docNote = "cargo nextest does not run doctests: running cargo test --doc"
			}
			cmds = append(cmds, Command{Runner: "cargo", Project: k.dir, Argv: argv, Env: slices.Clone(env), Note: docNote})
		}
		if !opt.failFast() {
			sort.Slice(g.filtered, func(i, j int) bool { return g.filtered[i].unit < g.filtered[j].unit })
		}
		for _, fc := range g.filtered {
			cmds = append(cmds, fc.cmd)
		}
	}
	return cmds, append(notes, cargoNote)
}

func resolveRustNextest(t model.SelectedTest, dir string, opt Options) bool {
	switch opt.RustRunner {
	case "nextest":
		return true
	case "cargo":
		return false
	case "auto":
		if t.Launcher == "nextest" {
			return true
		}
		return hasNextestConfigOnDisk(opt.Root, dir)
	default:
		return t.Launcher == "nextest"
	}
}

func hasNextestConfigOnDisk(root, dir string) bool {
	if root == "" {
		return false
	}
	for d := cleanProject(dir); ; d = path.Dir(d) {
		rel := ".config/nextest.toml"
		if d != "." && d != "" {
			rel = d + "/.config/nextest.toml"
		}
		if st, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err == nil && !st.IsDir() {
			return true
		}
		if d == "." || d == "/" || d == "" {
			break
		}
	}
	return false
}

// nextestFilterExpr builds a Nextest filterset expression `test(=fn1) | test(=fn2)`.
// Returns false if any test name contains whitespace, backslashes, quotes, filterset operators, or any other non-identifier
// character that could alter `cargo nextest`'s filterset parser (falling back fail-closed to running the whole target).
func nextestFilterExpr(fns []string) (string, bool) {
	if len(fns) == 0 {
		return "", false
	}
	parts := make([]string, len(fns))
	for i, fn := range fns {
		if fn == "" {
			return "", false
		}
		for _, r := range fn {
			if !isSafeNextestFuncChar(r) {
				return "", false
			}
		}
		parts[i] = "test(=" + fn + ")"
	}
	return strings.Join(parts, " | "), true
}

func isSafeNextestFuncChar(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	switch r {
	case '_', ':', '#':
		return true
	}
	return r > 0x7f && (unicode.IsLetter(r) || unicode.IsDigit(r))
}

// cargoSplitArgs splits runner_args at the first `--`: cargo arguments before it, test-binary arguments (without the `--`)
// after it.
func cargoSplitArgs(args []string) (pre, post []string) {
	if i := slices.Index(args, "--"); i >= 0 {
		return args[:i:i], args[i+1:]
	}
	return args, nil
}

// cargoTargetFlags are cargo's target selectors; cargo rejects them next to --doc ("Can't mix --doc with other target
// selecting options"). The singular ones take an optional target name.
var cargoTargetFlags = map[string]bool{
	"--lib": false, "--bins": false, "--tests": false, "--examples": false, "--benches": false, "--all-targets": false, "--doc": false,
	"--bin": true, "--test": true, "--example": true, "--bench": true,
}

// cargoDocArgs drops target selectors (and their names) from runner_args before `--`, for the `cargo test --doc` command.
func cargoDocArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...)
		}
		name, _, inline := strings.Cut(a, "=")
		named, ok := cargoTargetFlags[name]
		if !ok {
			out = append(out, a)
			continue
		}
		if named && !inline && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
		}
	}
	return out
}
func cargoPkgSel(dir, name string) []string {
	if name == "" {
		return []string{"--manifest-path", manifestPath(dir)}
	}
	return []string{"-p", name}
}

func cargoTargetFlag(kind, name string) []string {
	switch kind {
	case rust.KindLib:
		return []string{"--lib"}
	case rust.KindBin:
		return []string{"--bin", name}
	case rust.KindTest:
		return []string{"--test", name}
	}
	return nil
}

func manifestPath(dir string) string {
	if dir == "." {
		return "Cargo.toml"
	}
	return dir + "/Cargo.toml"
}

// dedupeFlags sorts the target selectors (lib first, then bin/test/bench/example groups by name) and drops duplicates.
func dedupeFlags(flags []string) []string {
	type sel struct{ flag, name string }
	var sels []sel
	for i := 0; i < len(flags); i++ {
		if flags[i] == "--lib" || flags[i] == "--all-targets" {
			sels = append(sels, sel{flags[i], ""})
			continue
		}
		sels = append(sels, sel{flags[i], flags[i+1]})
		i++
	}
	order := map[string]int{"--all-targets": 0, "--lib": 1, "--bin": 2, "--test": 3, "--bench": 4, "--example": 5}
	sort.Slice(sels, func(i, j int) bool {
		if order[sels[i].flag] != order[sels[j].flag] {
			return order[sels[i].flag] < order[sels[j].flag]
		}
		return sels[i].name < sels[j].name
	})
	var out []string
	for i, s := range sels {
		if i > 0 && s == sels[i-1] {
			continue
		}
		out = append(out, s.flag)
		if s.name != "" {
			out = append(out, s.name)
		}
	}
	return out
}
