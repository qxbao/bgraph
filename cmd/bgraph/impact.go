package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/qxbao/bgraph"
)

func runImpact(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bgraph impact", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "directory inside the repo")
	stateDir := fs.String("state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
	rev := fs.String("rev", "", "commit or ref to simulate against (default: working tree)")
	status := fs.String("status", "M", "hypothetical change status for the listed files: M (modify), A (add) or D (delete)")
	order := fs.String("order", "", "test ordering mode: alpha or fail-fast (default: bgraph.toml [options] order or alpha)")
	fullThreshold := fs.Float64("full-threshold", 0, "selected/total unit ratio (0..1) above which preview commands fall back to the full suite (0 = off)")
	listDir := fs.String("list-dir", "", "directory to write runner list files to")
	buildDir := fs.String("build-dir", "", "configured CTest or Meson build directory")
	buildConfig := fs.String("build-config", "", "CMake build configuration for multi-config generators")
	noRunnerArgs := fs.Bool("no-runner-args", false, "do not apply [runner_args] and [runner_env] from bgraph.toml")
	asJSON := fs.Bool("json", false, "in JSON")

	var dyn dynamicFlag
	dyn.register(fs)
	var python, nodeExe, rubyExe, phpExe, goExe, cargoExe, dartExe, flutterExe, elixirExe string
	var trust bool
	fs.StringVar(&python, "python", "", "interpreter of the dynamic layer (overrides bgraph.toml [dynamic_layer] python)")
	fs.StringVar(&nodeExe, "node", "", "node executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] node)")
	fs.StringVar(&rubyExe, "ruby", "", "ruby executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] ruby)")
	fs.StringVar(&phpExe, "php", "", "php executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] php)")
	fs.StringVar(&goExe, "go", "", "go command of the dynamic layer (overrides bgraph.toml [dynamic_layer] go)")
	fs.StringVar(&cargoExe, "cargo", "", "cargo command of the dynamic layer (overrides bgraph.toml [dynamic_layer] cargo)")
	fs.StringVar(&dartExe, "dart", "", "dart executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] dart)")
	fs.StringVar(&flutterExe, "flutter", "", "flutter executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] flutter)")
	fs.StringVar(&elixirExe, "elixir", "", "elixir executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] elixir)")
	fs.BoolVar(&trust, "trust-native-env", false, "as bgraph.toml [dynamic_layer] trust_native_env = true")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, "impact needs at least one argument: <file>...")
		return 2
	}
	st := strings.ToUpper(strings.TrimSpace(*status))
	if st != "M" && st != "A" && st != "D" {
		fmt.Fprintf(stderr, "invalid --status: %q (want M, A or D)\n", *status)
		return 2
	}
	if _, ok := bgraph.NormalizeOrder(*order); !ok {
		fmt.Fprintf(stderr, "invalid --order: %q (want alpha or fail-fast)\n", *order)
		return 2
	}
	if math.IsNaN(*fullThreshold) || *fullThreshold < 0 || *fullThreshold > 1 {
		fmt.Fprintf(stderr, "invalid --full-threshold: %v (want 0..1)\n", *fullThreshold)
		return 2
	}

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, *root, bgraph.Options{
		StateDir:       *stateDir,
		OneShot:        true,
		Python:         python,
		Node:           nodeExe,
		Ruby:           rubyExe,
		PHP:            phpExe,
		Go:             goExe,
		Cargo:          cargoExe,
		Dart:           dartExe,
		Flutter:        flutterExe,
		Elixir:         elixirExe,
		TrustNativeEnv: trust,
	})
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer closeIndex(ix, stderr)

	res, err := ix.ImpactPreview(ctx, bgraph.ImpactOptions{
		Files:   fs.Args(),
		Status:  st,
		Rev:     *rev,
		Dynamic: dyn.mode,
		Order:   *order,
		CommandOptions: bgraph.CommandOptions{
			ListDir:       *listDir,
			FullThreshold: *fullThreshold,
			BuildDir:      *buildDir,
			BuildConfig:   *buildConfig,
			NoRunnerArgs:  *noRunnerArgs,
			Order:         *order,
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	if *asJSON {
		return printJSON(stdout, stderr, res)
	}
	printImpact(stdout, res)
	return 0
}

func printImpact(w io.Writer, res bgraph.ImpactResult) {
	fmt.Fprintf(w, "risk: %s (%s)\n", res.Risk, res.RiskReason)
	fmt.Fprintf(w, "scope: %s\n", res.Scope)
	if res.Rev != "" {
		fmt.Fprintf(w, "rev: %s\n", res.Rev)
	}
	var sim []string
	for _, c := range res.Changes {
		sim = append(sim, c.Status+" "+c.Path)
	}
	fmt.Fprintf(w, "simulated changes: %d (%s)\n", len(res.Changes), strings.Join(sim, ", "))
	fmt.Fprintf(w, "blast radius: %d/%d test units (%.1f%%)\n", res.SelectedTotal, res.TotalUnits, res.BlastShare*100)
	if len(res.Widening) > 0 {
		fmt.Fprintln(w, "\nwidenings:")
		for _, x := range res.Widening {
			fmt.Fprintf(w, "  - %s  %s  scope=%s %s\n", x.Reason, x.Path, x.Tier, x.Scope)
			if x.Detail != "" {
				fmt.Fprintf(w, "      %s\n", x.Detail)
			}
		}
	}
	if len(res.Unresolved) > 0 {
		fmt.Fprintf(w, "\nunresolved imports in scope: %d\n", len(res.Unresolved))
		for _, u := range res.Unresolved {
			fmt.Fprintf(w, "  %s:%d  %q  [%s]  scope=%s %s\n", u.File, u.Line, u.Spec, u.Class, u.ScopeTier, scopeDir(u.ScopeDir))
		}
	}
	if len(res.Hubs) > 0 {
		fmt.Fprintln(w, "\ntop bottleneck hubs:")
		for _, h := range res.Hubs {
			fmt.Fprintf(w, "  %s  (%d affected tests through hub, %d direct dependents)\n", h.Path, h.TestsThrough, h.DirectDependents)
		}
	}
	if len(res.Commands) > 0 {
		fmt.Fprintf(w, "\npreview commands: %d\n", len(res.Commands))
		for _, c := range res.Commands {
			fmt.Fprintf(w, "  %s\n", c.Shell)
		}
	}
}
