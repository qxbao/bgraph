package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/qxbao/bgraph"
)

// runDoctor implements `bgraph doctor`: inspect git repository state, bgraph.toml validity and rule targets, SQLite scan
// cache health, detected ecosystems, and dynamic-layer probe/record readiness.
func runDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bgraph doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "directory inside the repo")
	stateDir := fs.String("state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
	python := fs.String("python", "", "interpreter of the dynamic layer (overrides bgraph.toml [dynamic_layer] python)")
	nodeExe := fs.String("node", "", "node executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] node)")
	rubyExe := fs.String("ruby", "", "ruby executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] ruby)")
	phpExe := fs.String("php", "", "php executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] php)")
	goExe := fs.String("go", "", "go command of the dynamic layer (overrides bgraph.toml [dynamic_layer] go)")
	cargoExe := fs.String("cargo", "", "cargo command of the dynamic layer (overrides bgraph.toml [dynamic_layer] cargo)")
	dartExe := fs.String("dart", "", "dart executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] dart)")
	flutterExe := fs.String("flutter", "", "flutter executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] flutter)")
	elixirExe := fs.String("elixir", "", "elixir executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] elixir)")
	trust := fs.Bool("trust-native-env", false, "as bgraph.toml [dynamic_layer] trust_native_env = true")
	asJSON := fs.Bool("json", false, "in JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "doctor: extra arguments: %v\n", fs.Args())
		return 2
	}

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, *root, bgraph.Options{
		StateDir: *stateDir, OneShot: true, Python: *python, Node: *nodeExe, Ruby: *rubyExe, PHP: *phpExe, Go: *goExe, Cargo: *cargoExe, Dart: *dartExe, Flutter: *flutterExe, Elixir: *elixirExe, TrustNativeEnv: *trust,
	})
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer ix.Close()

	rep, err := ix.Doctor(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	code := 0
	if *asJSON {
		code = printJSON(stdout, stderr, rep)
	} else {
		printDoctor(stdout, rep)
	}
	if code == 0 && !rep.OK {
		code = 1 // issues found: let scripts and CI fail on a broken setup without parsing the report
	}
	return code
}

func printDoctor(w io.Writer, rep bgraph.DoctorReport) {
	status := "ok"
	if !rep.OK {
		status = fmt.Sprintf("issues found (%d)", len(rep.Issues))
	}
	fmt.Fprintf(w, "status: %s\nroot: %s\n", status, rep.Root)

	// Git section.
	fmt.Fprintln(w, "\ngit:")
	if rep.Git.Unborn {
		fmt.Fprintln(w, "  head: (unborn — no commits)")
	} else {
		fmt.Fprintf(w, "  head: %s\n", rep.Git.Head)
	}
	fmt.Fprintf(w, "  shallow: %v\n", rep.Git.Shallow)
	switch {
	case rep.Git.DefaultBase != "":
		fmt.Fprintf(w, "  default base: %s (via %s)\n", rep.Git.DefaultBase, rep.Git.DefaultBaseRef)
	case rep.Git.BaseError != "":
		fmt.Fprintf(w, "  default base: unavailable (%s)\n", rep.Git.BaseError)
	}

	// Configuration section.
	fmt.Fprintln(w, "\nconfig:")
	switch {
	case !rep.Config.Present:
		fmt.Fprintln(w, "  bgraph.toml: not present (using defaults)")
	case !rep.Config.Valid:
		fmt.Fprintf(w, "  bgraph.toml: INVALID (%s)\n    %s\n", rep.Config.Source, rep.Config.Error)
	default:
		fmt.Fprintf(w, "  bgraph.toml: valid (%s; rules=%d, generated=%d, configs=%d, dynamics=%d, ruby_autoload=%d, index_exclude=%d, lockfile=%s)\n",
			rep.Config.Source, rep.Config.Rules, rep.Config.Generated, rep.Config.Configs, rep.Config.Dynamics,
			rep.Config.RubyAutoload, rep.Config.IndexExclude, rep.Config.LockfileLevel)
		if len(rep.Config.DynamicLayer) > 0 {
			fmt.Fprintf(w, "  dynamic_layer ecosystems: %s\n", strings.Join(rep.Config.DynamicLayer, ", "))
		}
	}

	// Cache section.
	fmt.Fprintln(w, "\ncache:")
	if rep.Cache.StateDir == "" {
		fmt.Fprintln(w, "  state dir: (memory-only)")
	} else {
		fmt.Fprintf(w, "  state dir: %s\n", rep.Cache.StateDir)
		if rep.Cache.DBExists {
			fmt.Fprintf(w, "  scan db: %s (%s)\n", rep.Cache.DBPath, formatBytes(rep.Cache.DBBytes))
		} else {
			fmt.Fprintf(w, "  scan db: %s (not created)\n", rep.Cache.DBPath)
		}
	}

	// Index & ecosystems section.
	if rep.Index != nil {
		fmt.Fprintf(w, "\nindex:\n  files: %d, edges: %d, test units: %d, unresolved: %d (%dms)\n",
			rep.Index.Files, rep.Index.Edges, rep.Index.TestUnits, rep.Index.Unresolved, rep.Index.ElapsedMS)
		if len(rep.Ecosystems) == 0 {
			fmt.Fprintln(w, "  ecosystems: none detected")
		} else {
			fmt.Fprintln(w, "  ecosystems:")
			for _, e := range rep.Ecosystems {
				runners := "-"
				if len(e.Runners) > 0 {
					runners = strings.Join(e.Runners, ", ")
				}
				fmt.Fprintf(w, "    %-8s projects=%d  units=%d (%s)  edges=%d  unresolved=%d\n",
					e.Eco, e.Projects, e.TestUnits, runners, e.Edges, e.Unresolved)
			}
		}
	}

	// Dynamic layer section.
	fmt.Fprintln(w, "\ndynamic layer:")
	for _, d := range rep.Dynamic {
		enabled := "off"
		if d.Enabled {
			enabled = "on"
		}
		probe := "unavailable"
		switch {
		case d.ProbeOK && d.RecordReady:
			probe = "ready"
			if d.ProbeDetail != "" {
				probe += " (" + d.ProbeDetail + ")"
			}
			if d.EnvError != "" {
				probe += "; env error: " + d.EnvError
			}
		case d.ProbeOK && !d.RecordReady:
			probe = "probe ok, record unavailable: " + d.RecordIssue
			if d.ProbeDetail != "" {
				probe = "probe ok (" + d.ProbeDetail + "), record unavailable: " + d.RecordIssue
			}
			if d.EnvError != "" {
				probe += "; env error: " + d.EnvError
			}
		case d.ProbeError != "":
			probe = "missing (" + d.ProbeError + ")"
		}
		fmt.Fprintf(w, "  %-8s enabled=%-3s  records=%d/%d usable (units %d/%d)  %s\n",
			d.Eco, enabled, d.Usable, d.Records, d.Units, d.TestUnits, probe)
	}

	if len(rep.Issues) > 0 {
		fmt.Fprintln(w, "\nissues:")
		for _, iss := range rep.Issues {
			fmt.Fprintf(w, "  - %s\n", iss)
		}
	}
	if len(rep.Warnings) > 0 {
		fmt.Fprintln(w, "\nwarnings:")
		for _, warn := range rep.Warnings {
			fmt.Fprintf(w, "  - %s\n", warn)
		}
	}
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
