package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/evalkit"
	"github.com/qxbao/bgraph/internal/model"
)

// Evaluation of the Rust (E1) and Dart/Flutter (E2) dynamic layers (docs/evaluation.md, "Rust and Dart dynamic layers"):
//
//	bgraph-eval rustdyn|dartdyn t2    [--repos a,b] [--shard K/N] [--mutants id,...] [--rerecord] [--jobs N] [--out DIR]
//	bgraph-eval rustdyn|dartdyn t2    --render --from a/t2.json,b/t2.json --out DIR   (merge shards)
//	bgraph-eval rustdyn|dartdyn guard [--repos a,b] [--commits 300] [--out DIR]
//
// t2 reads the static oracle of the same manifest (`bgraph-eval t2 --ecosystem rust|dart --manifest
// evalkit/manifest/t2-<eco>-dyn.json --dir <t2>` first) and exits 3 when the layer drops a red test. The clones are made from
// the static checkouts under --t2 when present, else from the manifest's remote. Toolchains come from PATH or --cargo,
// --dart, --flutter.
func cmdLayerDyn(ctx context.Context, eco string, args []string) (int, error) {
	if len(args) == 0 {
		return 2, fmt.Errorf("%sdyn: want t2 | guard", eco)
	}
	sub := args[0]
	fs := flag.NewFlagSet(eco+"dyn "+sub, flag.ExitOnError)
	t2 := fs.String("t2", filepath.Join(evalkit.EvalDir(), "t2", eco+"-dyn"), "the static T2 set of the manifest (oracle.jsonl, checkouts; read only)")
	manifest := fs.String("manifest", "evalkit/manifest/t2-"+eco+"-dyn.json", "T2 manifest")
	work := fs.String("work", filepath.Join(evalkit.EvalDir(), "t2", eco+"-dyn-eval"), "clones, state and caches of this evaluation")
	repos := fs.String("repos", "", "repos (name or directory, comma-separated; default all)")
	mutants := fs.String("mutants", "", "t2: only these mutant IDs")
	shard := fs.String("shard", "", "t2: K/N, only the killed mutants whose index mod N is K-1")
	jobs := fs.Int("jobs", 0, "record parallelism (0: the layer's default)")
	rerecord := fs.Bool("rerecord", false, "t2: record again even if usable records of the current environment exist")
	cargo := fs.String("cargo", "", "rust: cargo executable (default: PATH)")
	dartExe := fs.String("dart", "", "dart: dart executable (default: PATH)")
	flutter := fs.String("flutter", "", "dart: flutter executable (default: PATH)")
	commits := fs.Int("commits", 300, "guard: first-parent commits per repo, ending at R")
	render := fs.Bool("render", false, "only render the report from --from (t2: comma-separated t2.json files; guard: <out>/guard.json)")
	from := fs.String("from", "", "t2 --render: the t2.json files to merge")
	out := fs.String("out", filepath.Join(evalkit.EvalDir(), "t2", eco+"-dyn-eval", "out"), "report directory")
	fs.Parse(args[1:])

	var narrowable func(model.SelectedTest) bool
	var run func(context.Context, evalkit.DynEvalConfig, map[string]bool) evalkit.DynT2Result
	switch eco {
	case "rust":
		narrowable, run = evalkit.RustDynNarrowable, evalkit.RunRustDynT2
	case "dart":
		narrowable, run = evalkit.DartDynNarrowable, evalkit.RunDartDynT2
	default:
		return 2, fmt.Errorf("no dynamic-layer evaluation for %q", eco)
	}
	if *render {
		return renderLayerDyn(sub, *from, *out)
	}
	k, n, err := evalkit.ParseShard(*shard)
	if err != nil {
		return 2, err
	}
	man, err := evalkit.LoadT2Manifest(*manifest)
	if err != nil {
		return 2, err
	}
	if err := evalkit.SetupHermeticEnv(filepath.Join(*work, "gitcfg")); err != nil {
		return 1, err
	}
	lg := logger(*out)
	var picked []evalkit.T2Repo
	for _, r := range man.Repos {
		if *repos == "" || containsFold(splitList(*repos), r.Name, r.Dir) {
			picked = append(picked, r)
		}
	}
	if len(picked) == 0 {
		return 2, fmt.Errorf("no repo of %s matches --repos %q", *manifest, *repos)
	}
	if err := os.MkdirAll(*work, 0o755); err != nil {
		return 1, err
	}
	opts := bgraph.Options{Cargo: *cargo, Dart: *dartExe, Flutter: *flutter}
	cfgOf := func(r evalkit.T2Repo) evalkit.DynEvalConfig {
		return evalkit.DynEvalConfig{T2: evalkit.T2Config{Dir: *t2, Manifest: man, Log: lg}, Repo: r, Work: *work, Jobs: *jobs,
			Rerecord: *rerecord, Shard: k, Shards: n, Opts: opts}
	}
	switch sub {
	case "t2":
		var only map[string]bool
		if *mutants != "" {
			only = map[string]bool{}
			for _, id := range splitList(*mutants) {
				only[id] = true
			}
		}
		var all []evalkit.DynT2Result
		viol, errs := 0, 0
		for _, r := range picked {
			res := run(ctx, cfgOf(r), only)
			if res.Error != "" {
				lg("%s: %s", r.Name, res.Error)
				errs++
			}
			viol += res.Violations()
			all = append(all, res)
			if err := evalkit.WriteDynJSON(*out, "t2.json", all); err != nil {
				return 1, err
			}
			if ctx.Err() != nil {
				return 1, ctx.Err()
			}
		}
		md := evalkit.DynT2Markdown(all)
		os.WriteFile(filepath.Join(*out, "t2.md"), []byte(md), 0o644)
		fmt.Print(md)
		switch {
		case viol > 0:
			return 3, nil
		case errs > 0:
			return 1, nil
		}
	case "guard":
		var all []evalkit.DynGuardResult
		for _, r := range picked {
			cfg := cfgOf(r)
			if err := cfg.DynClone(ctx, r.R); err != nil {
				return 1, fmt.Errorf("%s: %w", r.Name, err)
			}
			res, err := evalkit.RunDynGuardRate(ctx, eco, r.Name, filepath.Join(*work, r.Dir), filepath.Join(*work, "guard-state", r.Dir), r.R,
				*commits, narrowable, lg)
			if err != nil {
				return 1, fmt.Errorf("%s: %w", r.Name, err)
			}
			all = append(all, res)
			if err := evalkit.WriteDynJSON(*out, "guard.json", all); err != nil {
				return 1, err
			}
		}
		md := evalkit.DynGuardMarkdown(all)
		os.WriteFile(filepath.Join(*out, "guard.md"), []byte(md), 0o644)
		fmt.Print(md)
	default:
		return 2, fmt.Errorf("%sdyn: unknown subcommand %q (t2 | guard)", eco, sub)
	}
	return 0, nil
}

// renderLayerDyn re-renders a report: t2 from the t2.json files in from (comma-separated, e.g. one per shard), guard from
// <out>/guard.json.
func renderLayerDyn(sub, from, out string) (int, error) {
	switch sub {
	case "t2":
		var all []evalkit.DynT2Result
		for _, f := range splitList(from) {
			b, err := os.ReadFile(f)
			if err != nil {
				return 2, err
			}
			var part []evalkit.DynT2Result
			if err := json.Unmarshal(b, &part); err != nil {
				return 2, fmt.Errorf("%s: %w", f, err)
			}
			all = append(all, part...)
		}
		if err := evalkit.WriteDynJSON(out, "t2.json", all); err != nil {
			return 1, err
		}
		md := evalkit.DynT2Markdown(all)
		os.WriteFile(filepath.Join(out, "t2.md"), []byte(md), 0o644)
		fmt.Print(md)
		for _, r := range all {
			if r.Violations() > 0 {
				return 3, nil
			}
		}
	case "guard":
		b, err := os.ReadFile(filepath.Join(out, "guard.json"))
		if err != nil {
			return 2, err
		}
		var all []evalkit.DynGuardResult
		if err := json.Unmarshal(b, &all); err != nil {
			return 2, err
		}
		md := evalkit.DynGuardMarkdown(all)
		os.WriteFile(filepath.Join(out, "guard.md"), []byte(md), 0o644)
		fmt.Print(md)
	default:
		return 2, fmt.Errorf("unknown subcommand %q (t2 | guard)", sub)
	}
	return 0, nil
}
