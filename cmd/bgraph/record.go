package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/rules"
)

// runRecord implements `bgraph record` (docs/dynamic-layer.md §4, §8): run every test file (Python, Node) in its own process (tree)
// with the collector and store what it loaded/opened. Exit codes: 0 done (even when some units failed or are incomplete), 1 error, 2 usage.
func runRecord(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bgraph record", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "directory inside the repo")
	stateDir := fs.String("state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
	python := fs.String("python", "", "interpreter (overrides bgraph.toml [dynamic_layer] python; default python on PATH)")
	nodeExe := fs.String("node", "", "node executable (overrides bgraph.toml [dynamic_layer] node; default node on PATH)")
	rubyExe := fs.String("ruby", "", "ruby executable (overrides bgraph.toml [dynamic_layer] ruby; default ruby on PATH)")
	phpExe := fs.String("php", "", "php executable, with Xdebug 3 (overrides bgraph.toml [dynamic_layer] php; default php on PATH)")
	goExe := fs.String("go", "", "go command (overrides bgraph.toml [dynamic_layer] go; default go on PATH)")
	cargoExe := fs.String("cargo", "", "cargo command (overrides bgraph.toml [dynamic_layer] cargo; default cargo on PATH)")
	dartExe := fs.String("dart", "", "dart executable (overrides bgraph.toml [dynamic_layer] dart; default dart on PATH)")
	flutterExe := fs.String("flutter", "", "flutter executable (overrides bgraph.toml [dynamic_layer] flutter; default flutter on PATH)")
	elixirExe := fs.String("elixir", "", "elixir executable (overrides bgraph.toml [dynamic_layer] elixir; default elixir on PATH)")
	ecoName := fs.String("eco", "", "record only this ecosystem: python, node, jvm, dotnet, ruby, php, go, rust, dart or elixir (default: [dynamic_layer] ecosystems, else every one with test units)")
	buildArgs := fs.String("build-args", "", "jvm: extra Maven/Gradle arguments of the recording build; dotnet: extra dotnet build/test arguments (e.g. -c Release); go: extra go list / go test -c build flags; rust: extra cargo test --no-run build flags (e.g. --features ...); space-separated")
	keepLogs := fs.Bool("keep-logs", false, "jvm: keep the collector logs (debugging)")
	trust := fs.Bool("trust-native-env", false, "as bgraph.toml [dynamic_layer] trust_native_env = true")
	units := fs.String("units", "", "only the test units (files) matching this glob")
	shard := fs.String("shard", "", "record only shard I/N (1-based) of sorted test units per ecosystem (e.g. 1/4)")
	jobs := fs.Int("jobs", 0, "units run in parallel (default: half the CPUs for Python, a quarter for Node; jvm and dotnet: parallel test JVMs or test hosts, default min(4, CPUs/2))")
	timeout := fs.Duration("timeout", 10*time.Minute, "per-unit timeout (a unit that times out gets an incomplete record)")
	allowDirty := fs.Bool("allow-dirty", false, "record a working tree that differs from HEAD")
	resume := fs.Bool("resume", false, "python, node, ruby, php, go, rust, dart, elixir: do not run again the units or test functions whose stored record is still current (same environment, passed, dependencies unchanged); an interrupted recording stores what finished, so --resume continues it")
	out := fs.String("out", "", "write the records to this JSONL file instead of the state directory (import elsewhere with `bgraph dynamic import`)")
	quiet := fs.Bool("quiet", false, "no per-unit progress")
	asJSON := fs.Bool("json", false, "print the summary in JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "record: extra arguments: %v\n", fs.Args())
		return 2
	}
	shardIdx, shardTotal, err := bgraph.ParseShard(*shard)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 2
	}
	// Ctrl+C, SIGTERM, SIGHUP (terminal closed) and SIGQUIT cancel the recording: the unit process trees are killed and the
	// records of the units that finished are stored (Index.Record) before exiting. Uncaught, they would end bgraph and leave the
	// unit processes (in process groups of their own on Unix) running.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	ix, err := bgraph.Open(ctx, *root, bgraph.Options{StateDir: *stateDir, Python: *python, Node: *nodeExe, Ruby: *rubyExe, PHP: *phpExe, Go: *goExe, Cargo: *cargoExe, Dart: *dartExe, Flutter: *flutterExe, Elixir: *elixirExe, TrustNativeEnv: *trust})
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer closeIndex(ix, stderr)
	opt := bgraph.RecordOptions{Eco: *ecoName, Units: *units, Jobs: *jobs, Timeout: *timeout, AllowDirty: *allowDirty, Out: *out,
		BuildArgs: strings.Fields(*buildArgs), KeepLogs: *keepLogs, Resume: *resume, ShardIndex: shardIdx, ShardTotal: shardTotal}
	if !*quiet {
		opt.Progress = func(done, total int, r bgraph.DynamicRecord, elapsed time.Duration, tail string) {
			state := "complete"
			switch {
			case !r.Pass && !r.Complete:
				state = "failed, incomplete: " + r.Incomplete
			case !r.Pass:
				state = "failed"
			case !r.Complete:
				state = "incomplete: " + r.Incomplete
			}
			fmt.Fprintf(stderr, "[%d/%d] %s  %s  (%d deps, %s)\n", done, total, r.Unit, state, len(r.Deps), elapsed.Round(time.Millisecond))
			if !r.Pass && tail != "" {
				lines := strings.Split(strings.TrimSpace(tail), "\n")
				if len(lines) > 5 {
					lines = lines[len(lines)-5:]
				}
				for _, l := range lines {
					fmt.Fprintf(stderr, "      | %s\n", strings.TrimRight(l, "\r"))
				}
			}
		}
	}
	sum, err := ix.Record(ctx, opt)
	if err != nil {
		if sum.Recorded > 0 && ctx.Err() != nil {
			hint := ""
			if slices.Contains(sum.Ecos, "go") || *ecoName == "go" {
				hint = " (continue with --resume)"
			}
			fmt.Fprintf(stderr, "interrupted: %d records of the finished units stored in %s%s\n", sum.Recorded, sum.Store, hint)
		}
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	for _, w := range sum.Warnings {
		fmt.Fprintln(stderr, "warning:", w)
	}
	if *asJSON {
		return printJSON(stdout, stderr, sum)
	}
	fmt.Fprintf(stdout, "commit: %s\nunits: %d\nrecorded: %d\ncomplete (and passed): %d\nincomplete: %d\nfailed: %d\nstore: %s\nelapsed: %s\n",
		sum.Commit, sum.Units, sum.Recorded, sum.Complete, sum.Incomplete, sum.Failed, sum.Store, sum.Elapsed.Round(time.Millisecond))
	if sum.Reused > 0 {
		fmt.Fprintf(stdout, "reused (record still current, not run): %d\n", sum.Reused)
	}
	if len(sum.Toolchain) > 0 {
		fmt.Fprintln(stdout, "native toolchain addons loaded (accepted, docs/dynamic-layer.md §8.3):")
		for _, k := range bgraph.SortedReasons(sum.Toolchain) {
			fmt.Fprintf(stdout, "  %4d  %s\n", sum.Toolchain[k], k)
		}
	}
	if len(sum.Reasons) > 0 {
		fmt.Fprintln(stdout, "incomplete reasons:")
		for _, k := range bgraph.SortedReasons(sum.Reasons) {
			fmt.Fprintf(stdout, "  %4d  %s\n", sum.Reasons[k], k)
		}
	}
	for _, s := range sum.Skipped {
		fmt.Fprintf(stdout, "skipped: %s\n", s)
	}
	return 0
}

// runDynamic implements `bgraph dynamic import FILE`, `bgraph dynamic merge FILE... -o OUT`, and `bgraph dynamic status`.
func runDynamic(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: bgraph dynamic import [--root DIR] [--state-dir DIR] FILE | bgraph dynamic merge -o OUT [--json] FILE [FILE ...] | bgraph dynamic status [--root DIR] [--state-dir DIR] [--eco python|node|jvm|dotnet|ruby|php|go|rust|dart|elixir] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env] [--json]")
		return 2
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("bgraph dynamic "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var root, stateDir, outFile *string
	var python, nodeExe, rubyExe, phpExe, goExe, cargoExe, dartExe, flutterExe, elixirExe, ecoName *string
	var asJSON, trust *bool
	switch sub {
	case "import":
		root = fs.String("root", ".", "directory inside the repo")
		stateDir = fs.String("state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
	case "merge":
		outFile = fs.String("o", "", "output JSONL file path for merged dynamic records (required)")
		fs.StringVar(outFile, "out", "", "alias for -o")
		asJSON = fs.Bool("json", false, "in JSON")
	case "status":
		root = fs.String("root", ".", "directory inside the repo")
		stateDir = fs.String("state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
		python = fs.String("python", "", "interpreter (overrides bgraph.toml [dynamic_layer] python)")
		nodeExe = fs.String("node", "", "node executable (overrides bgraph.toml [dynamic_layer] node)")
		rubyExe = fs.String("ruby", "", "ruby executable (overrides bgraph.toml [dynamic_layer] ruby)")
		phpExe = fs.String("php", "", "php executable (overrides bgraph.toml [dynamic_layer] php)")
		goExe = fs.String("go", "", "go command (overrides bgraph.toml [dynamic_layer] go)")
		cargoExe = fs.String("cargo", "", "cargo command (overrides bgraph.toml [dynamic_layer] cargo)")
		dartExe = fs.String("dart", "", "dart executable (overrides bgraph.toml [dynamic_layer] dart)")
		flutterExe = fs.String("flutter", "", "flutter executable (overrides bgraph.toml [dynamic_layer] flutter)")
		elixirExe = fs.String("elixir", "", "elixir executable (overrides bgraph.toml [dynamic_layer] elixir)")
		ecoName = fs.String("eco", "", "only this ecosystem (python, node, jvm, dotnet, ruby, php, go, rust, dart or elixir); default: every one with records or test units; JSON: an object with --eco, else an array")
		trust = fs.Bool("trust-native-env", false, "as bgraph.toml [dynamic_layer] trust_native_env = true")
		asJSON = fs.Bool("json", false, "in JSON")
	default:
		fmt.Fprintf(stderr, "dynamic: unknown subcommand %q (import, merge, status)\n", sub)
		return 2
	}
	if sub == "merge" {
		// Accept both `merge -o OUT FILE...` and `merge FILE... -o OUT`.
		rest = reorderMergeArgs(rest)
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if sub == "merge" {
		if *outFile == "" || fs.NArg() == 0 {
			fmt.Fprintln(stderr, "usage: bgraph dynamic merge -o OUT [--json] FILE [FILE ...]")
			return 2
		}
		n, warn, err := bgraph.MergeRecordFiles(fs.Args(), *outFile)
		for _, w := range warn {
			fmt.Fprintln(stderr, "warning:", w)
		}
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		if *asJSON {
			return printJSON(stdout, stderr, struct {
				Files    int      `json:"files"`
				Records  int      `json:"records"`
				Out      string   `json:"out"`
				Warnings []string `json:"warnings,omitempty"`
			}{Files: fs.NArg(), Records: n, Out: *outFile, Warnings: warn})
		}
		fmt.Fprintf(stdout, "merged %d records from %d files into %s\n", n, fs.NArg(), *outFile)
		return 0
	}
	if (sub == "import" && fs.NArg() != 1) || (sub == "status" && fs.NArg() != 0) {
		fmt.Fprintf(stderr, "dynamic %s: wrong arguments: %v\n", sub, fs.Args())
		return 2
	}
	opt := bgraph.Options{StateDir: *stateDir}
	if python != nil {
		opt.Python, opt.Node, opt.Ruby, opt.PHP, opt.Go, opt.Cargo, opt.Dart, opt.Flutter, opt.Elixir, opt.TrustNativeEnv = *python, *nodeExe, *rubyExe, *phpExe, *goExe, *cargoExe, *dartExe, *flutterExe, *elixirExe, *trust
	}
	ctx := context.Background()
	ix, err := bgraph.Open(ctx, *root, opt)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer closeIndex(ix, stderr)
	if sub == "import" {
		n, warn, err := ix.ImportRecords(fs.Arg(0))
		for _, w := range warn {
			fmt.Fprintln(stderr, "warning:", w)
		}
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		fmt.Fprintf(stdout, "imported %d records\n", n)
		return 0
	}
	ecos := []string{*ecoName}
	if *ecoName == "" {
		ecos = rules.DynamicEcosystems
	}
	var sts []bgraph.DynamicStatus
	for _, e := range ecos {
		st, err := ix.DynamicStatusOf(ctx, e)
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		if *ecoName == "" && st.Records == 0 && st.TestUnits == 0 && !st.Enabled {
			continue
		}
		for _, w := range st.Warnings {
			fmt.Fprintln(stderr, "warning:", w)
		}
		sts = append(sts, st)
	}
	if *asJSON {
		if *ecoName != "" {
			return printJSON(stdout, stderr, sts[0])
		}
		if sts == nil {
			sts = []bgraph.DynamicStatus{}
		}
		return printJSON(stdout, stderr, sts)
	}
	for i, st := range sts {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		printStatus(stdout, st)
	}
	return 0
}

func printStatus(stdout io.Writer, st bgraph.DynamicStatus) {
	enabled := "no"
	if st.Enabled {
		enabled = "yes"
	}
	fmt.Fprintf(stdout, "%s: %s\nenabled: %s\nrecords: %d (units %d of %d test units)\ncurrent environment: %d records\nusable at HEAD: %d\n",
		st.Eco, st.Store, enabled, st.Records, st.Units, st.TestUnits, st.CurrentEnv, st.Usable)
	if st.EnvError != "" {
		fmt.Fprintf(stdout, "environment: %s (no record is usable)\n", st.EnvError)
	}
	if len(st.Unusable) > 0 {
		fmt.Fprintln(stdout, "not usable at HEAD:")
		for _, k := range bgraph.SortedReasons(st.Unusable) {
			fmt.Fprintf(stdout, "  %4d  %s\n", st.Unusable[k], k)
		}
	}
	if len(st.Reasons) > 0 {
		fmt.Fprintln(stdout, "incomplete reasons:")
		for _, k := range bgraph.SortedReasons(st.Reasons) {
			fmt.Fprintf(stdout, "  %4d  %s\n", st.Reasons[k], k)
		}
	}
}

// reorderMergeArgs moves recognized flags (-o, --out, --json, -h, --help) ahead of positional FILE arguments so both
// `bgraph dynamic merge -o OUT FILE...` and `bgraph dynamic merge FILE... -o OUT` work cleanly.
func reorderMergeArgs(args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i:]...)
			break
		}
		switch {
		case a == "-o" || a == "--out":
			flags = append(flags, a)
			if i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		case strings.HasPrefix(a, "-o=") || strings.HasPrefix(a, "--out="),
			a == "--json" || a == "-json" || strings.HasPrefix(a, "--json=") || strings.HasPrefix(a, "-json="),
			a == "-h" || a == "--help" || a == "-help":
			flags = append(flags, a)
		default:
			pos = append(pos, a)
		}
	}
	return append(flags, pos...)
}
