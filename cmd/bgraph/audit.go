package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/audit"
)

// Exit code of `bgraph audit` when a failed test lies outside the selection (or, with --strict, is unmapped).
const exitAuditMissed = 3

// maxListed caps the failures printed per section in text mode (JSON and the log are never capped).
const maxListed = 100

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// auditLogLine is one line of the --log file.
type auditLogLine struct {
	Time     string                 `json:"time"`
	Base     string                 `json:"base"`
	Head     string                 `json:"head"`
	Tree     string                 `json:"tree,omitempty"`
	Status   string                 `json:"status,omitempty"`
	Scope    bgraph.Tier            `json:"scope"`
	Selected int                    `json:"selected"`
	Total    int                    `json:"total"`
	Full     bool                   `json:"full"`
	Widening []bgraph.AuditWidening `json:"widening,omitempty"`
	Narrowed int                    `json:"narrowed,omitempty"`
	Failed   int                    `json:"failed"`
	Missed   []bgraph.FailedTest    `json:"missed"`
	Unmapped []bgraph.FailedTest    `json:"unmapped"`
	Warnings []string               `json:"warnings,omitempty"`
	Clean    bool                   `json:"clean"`
}

// runAudit implements `bgraph audit` (shadow mode): the full suite already ran; report failures the selection would
// have skipped. Exit codes: 0 clean, 3 missed failure (or unmapped with --strict), 1 error, 2 usage.
func runAudit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bgraph audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "directory inside the repo")
	stateDir := fs.String("state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
	var results multiFlag
	fs.Var(&results, "results", "test results file (repeatable): JUnit XML, VSTest TRX, Jest/Vitest JSON, Playwright JSON, go test -json")
	format := fs.String("format", audit.FormatAuto, "results format: "+strings.Join(audit.Formats, "|"))
	base := fs.String("base", "", "base ref (default: merge-base with origin/HEAD, origin/main, main, master)")
	head := fs.String("head", "", "target commit (default: working tree)")
	failed := fs.String("failed", "", "ids of test units that failed in the previous run, comma-separated")
	asJSON := fs.Bool("json", false, "in JSON")
	logPath := fs.String("log", "", "append one JSON line per run to this file and print the clean-run streak")
	strict := fs.Bool("strict", false, "also exit 3 when a failure cannot be mapped to a test file")
	recordResults := fs.Bool("record-results", false, "persist verified passing unit fingerprints (TASTING verifying traces) to the state directory for --reuse-passed")
	summary := fs.Bool("summary", false, "print aggregates over the --log file instead of auditing (no --results)")
	markdown := fs.Bool("markdown", false, "format --summary as GitHub-Flavored Markdown (for $GITHUB_STEP_SUMMARY)")
	gateSpec := fs.String("gate", "", "graduation gate for --summary, comma-separated (e.g. min_streak=50,max_missed=0,max_share=0.5)")
	var dyn dynamicFlag
	dyn.register(fs)
	skipNoop := fs.Bool("skip-noop", false, "skip provably comment/formatting-only edits (as bgraph.toml [precision] semantic_noop = true)")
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
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "audit: extra arguments: %v\n", fs.Args())
		return 2
	}
	if (*markdown || *gateSpec != "") && !*summary {
		fmt.Fprintln(stderr, "audit: --markdown and --gate require --summary")
		return 2
	}
	if *asJSON && *markdown {
		fmt.Fprintln(stderr, "audit --summary: --json and --markdown are mutually exclusive")
		return 2
	}
	if *summary {
		if *logPath == "" || len(results) > 0 {
			fmt.Fprintln(stderr, "audit --summary: needs --log FILE and no --results")
			return 2
		}
		return runAuditSummary(*logPath, *asJSON, *markdown, *gateSpec, stdout, stderr)
	}
	if len(results) == 0 {
		fmt.Fprintln(stderr, "audit: --results is required")
		return 2
	}
	if !slices.Contains(audit.Formats, *format) {
		fmt.Fprintf(stderr, "invalid --format: %q\n", *format)
		return 2
	}
	fail := func(err error) int { fmt.Fprintln(stderr, "error:", err); return 1 }

	var parsed []audit.Result
	for _, p := range results {
		r, err := audit.Parse(p, *format)
		if err != nil {
			return fail(err)
		}
		parsed = append(parsed, r)
	}

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, *root, bgraph.Options{StateDir: *stateDir, OneShot: true, Python: *python, Node: *nodeExe, Ruby: *rubyExe, PHP: *phpExe, Go: *goExe, Cargo: *cargoExe, Dart: *dartExe, Flutter: *flutterExe, Elixir: *elixirExe, TrustNativeEnv: *trust})
	if err != nil {
		return fail(err)
	}
	defer closeIndex(ix, stderr)

	b := *base
	if b == "" {
		d, err := ix.DefaultBase(ctx)
		if err != nil {
			fmt.Fprintln(stderr, "warning:", err, "→ treating as no base (running full)")
		}
		b = d // empty → full (no_base): every failure is covered
	}
	ch := bgraph.Change{Base: b, Head: *head, Worktree: *head == "", Dynamic: dyn.mode, SkipNoop: *skipNoop}
	if *failed != "" {
		ch.PreviouslyFailed = strings.Split(*failed, ",")
	}
	rep, err := ix.Audit(ctx, ch, parsed)
	if err != nil {
		return fail(err)
	}
	if *recordResults {
		n, rerr := ix.RecordAuditResults(ctx, ch, parsed)
		if rerr != nil {
			return fail(rerr)
		}
		if *asJSON {
			fmt.Fprintf(stderr, "recorded %d verified passing unit result(s) in result cache\n", n)
		} else {
			fmt.Fprintf(stdout, "recorded %d verified passing unit result(s) in result cache\n", n)
		}
	}
	ok := rep.Clean && (!*strict || len(rep.Unmapped) == 0)

	if *asJSON {
		for _, w := range rep.Warnings {
			fmt.Fprintln(stderr, "warning:", w)
		}
		if code := printJSON(stdout, stderr, rep); code != 0 {
			return code
		}
	} else {
		printAudit(stdout, rep, parsed)
	}
	if *logPath != "" {
		n, err := appendAuditLog(*logPath, auditLogLine{
			Time:     time.Now().UTC().Format(time.RFC3339),
			Base:     rep.Base,
			Head:     rep.Head,
			Tree:     rep.Tree,
			Status:   rep.Status,
			Scope:    rep.Scope,
			Selected: rep.Selected,
			Total:    rep.Total,
			Full:     rep.Full,
			Widening: rep.Widening,
			Narrowed: rep.Narrowed,
			Failed:   rep.Failed,
			Missed:   rep.Missed,
			Unmapped: rep.Unmapped,
			Warnings: rep.Warnings,
			Clean:    ok,
		})
		if err != nil {
			return fail(err)
		}
		if *asJSON {
			fmt.Fprintf(stderr, "clean shadow runs in a row: %d\n", n)
		} else {
			fmt.Fprintf(stdout, "clean shadow runs in a row: %d\n", n)
		}
	}
	if !ok {
		return exitAuditMissed
	}
	return 0
}

func printAudit(w io.Writer, rep bgraph.AuditReport, parsed []audit.Result) {
	fmt.Fprintf(w, "scope: %s\n", rep.Scope)
	if rep.Status != "" {
		fmt.Fprintf(w, "status: %s\n", rep.Status)
	}
	if rep.Base != "" {
		fmt.Fprintf(w, "base: %s\n", rep.Base)
	}
	sel := fmt.Sprint(rep.Selected)
	if rep.Full {
		sel = "all"
	}
	if rep.Total > 0 {
		sel += fmt.Sprintf(" of %d", rep.Total)
	}
	fmt.Fprintf(w, "results files: %d\nselected test units: %s\nfailed test cases: %d\n", len(parsed), sel, rep.Failed)
	section := func(title, hint string, list []bgraph.FailedTest) {
		if len(list) == 0 {
			return
		}
		fmt.Fprintf(w, "\n%s (%d): %s\n", title, len(list), hint)
		for i, f := range list {
			if i == maxListed {
				fmt.Fprintf(w, "  ... and %d more (use --json for the full list)\n", len(list)-i)
				break
			}
			name := f.File
			if name == "" {
				name = f.Unit
			}
			if name == "" {
				name = "(unknown file)"
			}
			tag := ""
			if f.Flaky {
				tag = "  [flaky"
				if f.FlakeReason != "" {
					tag += ": " + f.FlakeReason
				}
				tag += "]"
			}
			fmt.Fprintf(w, "  %s :: %s%s\n      %s\n", name, f.Test, tag, f.Reason)
		}
	}
	section("MISSED", "failed, but the selection would not have run them (unsafe miss, flaky or pre-existing failure: judge)", rep.Missed)
	section("unmapped", "failed, but not attributable to a known test file or unit", rep.Unmapped)
	for _, warn := range rep.Warnings {
		fmt.Fprintf(w, "\nwarning: %s\n", warn)
	}
	if rep.Clean {
		if len(rep.Warnings) > 0 {
			fmt.Fprintln(w, "\nno missed failure (all failed test cases were unmapped)")
		} else {
			fmt.Fprintln(w, "\nno missed failure")
		}
	}
}

// appendAuditLog appends line to the log and returns the number of consecutive clean lines at its tail (including line).
func appendAuditLog(path string, line auditLogLine) (int, error) {
	if line.Missed == nil {
		line.Missed = []bgraph.FailedTest{}
	}
	if line.Unmapped == nil {
		line.Unmapped = []bgraph.FailedTest{}
	}
	b, err := json.Marshal(line)
	if err != nil {
		return 0, err
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	// Make sure the new line starts on its own line even if the file lacks a trailing newline.
	if st, err := f.Stat(); err == nil && st.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, st.Size()-1); err == nil && last[0] != '\n' {
			b = append([]byte{'\n'}, b...)
		}
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		return 0, err
	}
	// Streak: scan the whole file (it is one short line per CI run); unparsable lines are ignored.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	runs, _, err := readAuditLog(f)
	return cleanStreak(runs), err
}

// readAuditLog parses the log; unparsable lines and lines without "clean" are counted in skipped, never an error.
func readAuditLog(r io.Reader) (runs []auditLogLine, skipped int, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var probe struct {
			Clean *bool `json:"clean"`
		}
		var l auditLogLine
		if json.Unmarshal(sc.Bytes(), &probe) != nil || probe.Clean == nil || json.Unmarshal(sc.Bytes(), &l) != nil {
			skipped++
			continue
		}
		runs = append(runs, l)
	}
	return runs, skipped, sc.Err()
}

func cleanStreak(runs []auditLogLine) int {
	n := 0
	for _, r := range runs {
		if r.Clean {
			n++
		} else {
			n = 0
		}
	}
	return n
}
