package elixirdyn

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed bgraph_ex_collect.exs
var collectScript []byte

// Unit is one Elixir ExUnit test file to record.
type Unit struct {
	ID         string   // repo-relative test file path (e.g. "test/math_test.exs")
	Project    string   // Mix project directory (repo-relative, "." at root)
	Runner     string   // RunnerMix ("mix")
	Files      []string // test file(s) of the unit
	StaticDeps []string // statically linked repo .ex/.exs files (kept in Deps fail-closed if omitted by :cover)
}

// RunOptions configures Collect.
type RunOptions struct {
	Elixir   string        // resolved elixir executable
	Mix      string        // resolved mix executable
	Root     string        // repository root on disk
	TmpDir   string        // parent directory for temporary collector files (empty → os.TempDir)
	Timeout  time.Duration // per-unit timeout (<= 0 → 10 minutes)
	Jobs     int           // parallel test processes (<= 0 → DefaultJobs)
	Env      []string      // extra KEY=VALUE environment entries
	Args     []string      // extra runner arguments ([runner_args])
	Progress func(done, total int, o Outcome)
}

// CollectorReport is the JSON output emitted by bgraph_ex_collect.exs for one isolated test run.
type CollectorReport struct {
	Collector       string             `json:"collector"`
	Nonce           string             `json:"nonce,omitempty"`
	Passed          bool               `json:"passed"`
	TestsRan        int                `json:"tests_ran"`
	TestsFailed     int                `json:"tests_failed"`
	TestsSkipped    int                `json:"tests_skipped"`
	AnotherCover    bool               `json:"another_cover,omitempty"`
	PortsOpened     []string           `json:"ports_opened,omitempty"`
	LoadedSources   []string           `json:"loaded_sources,omitempty"`
	UnmappedModules []string           `json:"unmapped_modules,omitempty"`
	LineCov         map[string][][]int `json:"line_cov,omitempty"` // abs/rel source path -> [[line, hits], ...]
	Incomplete      []string           `json:"incomplete,omitempty"`
}

// Outcome is the raw result of recording one Unit.
type Outcome struct {
	Unit      string
	Exit      int
	TimedOut  bool
	Err       string
	Elapsed   time.Duration
	Tail      string
	Report    *CollectorReport
	ReportErr string
	Nonce     string
}

// DefaultJobs returns the default recording concurrency (half the CPUs, at least 1).
func DefaultJobs() int { return max(1, runtime.NumCPU()/2) }

// Argv builds the isolated mix command for recording unit u using collectorScript.
func Argv(u Unit, opt RunOptions, scriptPath string) (exe string, args []string, relFile string, err error) {
	relFile = relToProject(u.Project, u.ID)
	if relFile == "" {
		return "", nil, "", fmt.Errorf("test file %s lies outside project %s", u.ID, u.Project)
	}
	if opt.Mix == "" {
		return "", nil, "", errors.New("mix executable not configured")
	}
	if err := validateArgs(opt.Args); err != nil {
		return "", nil, "", err
	}
	args = []string{"run", "--no-compile", "--no-start", scriptPath, "--", relFile}
	args = append(args, opt.Args...)
	return opt.Mix, args, relFile, nil
}

// validateArgs accepts only the mix test flags modeled by bgraph_ex_collect.exs (--include/--exclude/--only
// plus safe neutral formatting/execution flags) and rejects all other flags fail-closed so Record.Env never
// claims coverage for runner flags the collector did not apply.
func validateArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, val, hasEq := strings.Cut(a, "=")
		switch name {
		case "--include", "--exclude", "--only", "--slowest", "--max-failures", "--max-cases", "--seed", "--formatter", "--timeout":
			if hasEq {
				if val == "" {
					return fmt.Errorf("mix runner argument %q requires a non-empty value", a)
				}
				continue
			}
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return fmt.Errorf("mix runner argument %q requires a value", a)
			}
			i++
		case "--trace", "--color", "--no-color", "--warnings-as-errors":
			if hasEq {
				return fmt.Errorf("mix runner boolean flag %q does not accept a value", a)
			}
		case "--cover", "--export-coverage", "--no-compile", "--no-start", "--no-deps-check", "--no-elixir-version-check":
			return fmt.Errorf("runner argument %q conflicts with the Elixir :cover collector", a)
		default:
			return fmt.Errorf("unsupported mix runner argument %q for Elixir :cover collector (supported tag filters: --include, --exclude, --only)", a)
		}
	}
	return nil
}

func relToProject(project, id string) string {
	p := path.Clean(project)
	f := path.Clean(id)
	if p == "" || p == "." {
		if strings.HasPrefix(f, "../") || f == ".." || f == "." {
			return ""
		}
		return f
	}
	if !strings.HasPrefix(f, p+"/") {
		return ""
	}
	return strings.TrimPrefix(f, p+"/")
}

// Collect pre-compiles each Mix project once under MIX_ENV=test and then runs each Elixir test unit
// in its own isolated process tree with BEAM :cover enabled. Outcomes are returned in unit order.
// When ctx is cancelled while units run, ctx.Err() is returned alongside the outcomes of finished units.
func Collect(ctx context.Context, opt RunOptions, units []Unit) ([]Outcome, error) {
	if len(units) == 0 {
		return nil, nil
	}
	if opt.Mix == "" {
		return nil, errors.New("mix executable not configured")
	}
	if opt.TmpDir != "" {
		if err := os.MkdirAll(opt.TmpDir, 0o755); err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp(opt.TmpDir, "bgraph-elixirrecord-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	scriptPath := filepath.Join(dir, "bgraph_ex_collect.exs")
	if err := os.WriteFile(scriptPath, collectScript, 0o600); err != nil {
		return nil, err
	}

	jobs := opt.Jobs
	if jobs <= 0 {
		jobs = DefaultJobs()
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 10 * time.Minute
	}

	// Pre-compile each distinct Mix project sequentially so parallel test processes do not contend on _build/test locks.
	compileErrByProj := map[string]string{}
	seenProj := map[string]bool{}
	for _, u := range units {
		p := cleanProject(u.Project)
		if seenProj[p] {
			continue
		}
		seenProj[p] = true
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cerr := precompileProject(ctx, opt, p); cerr != "" {
			compileErrByProj[p] = cerr
		}
	}

	out := make([]Outcome, len(units))
	finished := make([]bool, len(units))
	var mu sync.Mutex
	done := 0
	idx := make(chan int)
	var wg sync.WaitGroup
	for range min(jobs, len(units)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				if ctx.Err() != nil {
					continue
				}
				u := units[i]
				var o Outcome
				if cerr := compileErrByProj[cleanProject(u.Project)]; cerr != "" {
					o = Outcome{Unit: u.ID, Exit: -1, Err: cerr}
				} else {
					o = runOne(ctx, opt, u, scriptPath, filepath.Join(dir, "u"+strconv.Itoa(i)))
				}
				mu.Lock()
				out[i] = o
				// A run that ends after ctx is done may have been killed by the cancellation: do not store it as finished.
				finished[i] = ctx.Err() == nil
				done++
				// Report only finished runs: a unit cut short by the cancellation is not stored, so it is not reported as failed.
				if opt.Progress != nil && finished[i] {
					opt.Progress(done, len(units), o)
				}
				mu.Unlock()
			}
		}()
	}
	for i := range units {
		if ctx.Err() != nil {
			break
		}
		select {
		case idx <- i:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(idx)
	wg.Wait()

	if err := ctx.Err(); err != nil {
		var partial []Outcome
		for i, ok := range finished {
			if ok {
				partial = append(partial, out[i])
			}
		}
		return partial, err
	}
	return out, nil
}

func precompileProject(ctx context.Context, opt RunOptions, project string) string {
	pctx, cancel := context.WithTimeout(ctx, opt.Timeout)
	defer cancel()
	workDir := opt.Root
	if project != "" && project != "." {
		workDir = filepath.Join(opt.Root, filepath.FromSlash(project))
	}
	cmd := exec.CommandContext(pctx, opt.Mix, "compile")
	cmd.Dir = workDir
	cmd.Env = buildEnv(opt.Elixir, opt.Env, nil)
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killTree(cmd) }
	cmd.WaitDelay = 5 * time.Second
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ""
		}
		return fmt.Sprintf("mix compile failed: %v (%s)", err, tailString(buf.String(), 600))
	}
	return ""
}

func runOne(ctx context.Context, opt RunOptions, u Unit, scriptPath, unitTmp string) Outcome {
	t0 := time.Now()
	o := Outcome{Unit: u.ID, Exit: -1, Nonce: randomNonce()}
	if err := os.MkdirAll(unitTmp, 0o700); err != nil {
		o.Err = err.Error()
		o.Elapsed = time.Since(t0)
		return o
	}
	outPath := filepath.Join(unitTmp, "report.json")
	exe, args, relFile, err := Argv(u, opt, scriptPath)
	if err != nil {
		o.Err = err.Error()
		o.Elapsed = time.Since(t0)
		return o
	}
	workDir := opt.Root
	if p := cleanProject(u.Project); p != "." {
		workDir = filepath.Join(opt.Root, filepath.FromSlash(p))
	}
	// Resolve symlinks on BGRAPH_EX_ROOT (e.g. macOS /var -> /private/var) so Elixir's Path.expand
	// matches Erlang :compile_info[:source] realpaths consistently with RepoRel.
	canonRoot := opt.Root
	if abs, aerr := filepath.Abs(canonRoot); aerr == nil {
		canonRoot = abs
	}
	if ev, serr := filepath.EvalSymlinks(canonRoot); serr == nil {
		canonRoot = ev
	}

	rctx, cancel := context.WithTimeout(ctx, opt.Timeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, exe, args...)
	cmd.Dir = workDir
	cmd.Env = buildEnv(opt.Elixir, opt.Env, []string{
		"BGRAPH_EX_OUT=" + outPath,
		"BGRAPH_EX_ROOT=" + canonRoot,
		"BGRAPH_EX_TEST_FILE=" + relFile,
		"BGRAPH_EX_PROJECT=" + cleanProject(u.Project),
		"BGRAPH_EX_COLLECTOR=" + CollectorID,
		"BGRAPH_EX_NONCE=" + o.Nonce,
	})
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killTree(cmd) }
	cmd.WaitDelay = 5 * time.Second

	var combined bytes.Buffer
	cmd.Stdout, cmd.Stderr = &combined, &combined
	runErr := cmd.Run()
	o.Elapsed = time.Since(t0)
	o.Tail = tailString(combined.String(), 4000)

	if runErr != nil {
		if rctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			o.TimedOut = true
		} else {
			var ee *exec.ExitError
			if errors.As(runErr, &ee) {
				o.Exit = ee.ExitCode()
			} else if ctx.Err() == nil {
				o.Err = runErr.Error()
			}
		}
	} else {
		o.Exit = 0
	}

	if ctx.Err() != nil && !o.TimedOut && o.Exit < 0 {
		return o
	}

	raw, rerr := os.ReadFile(outPath)
	if rerr != nil {
		o.ReportErr = "missing collector report"
		return o
	}
	var rep CollectorReport
	if jerr := json.Unmarshal(raw, &rep); jerr != nil {
		o.ReportErr = fmt.Sprintf("unreadable collector report: %v", jerr)
		return o
	}
	o.Report = &rep
	return o
}

func buildEnv(elixirExe string, userEnv, extra []string) []string {
	env := slices.Clone(os.Environ())
	if elixirExe != "" {
		binDir := filepath.Dir(elixirExe)
		env = prependPath(env, binDir)
	}
	env = setEnvKV(env, "MIX_ENV", "test")
	env = append(env, userEnv...)
	env = append(env, extra...)
	return env
}

func prependPath(env []string, dir string) []string {
	sep := string(os.PathListSeparator)
	for i, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if k == "PATH" || (runtime.GOOS == "windows" && strings.EqualFold(k, "PATH")) {
			env[i] = k + "=" + dir + sep + v
			return env
		}
	}
	return append(env, "PATH="+dir)
}

func setEnvKV(env []string, key, val string) []string {
	for i, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && (k == key || (runtime.GOOS == "windows" && strings.EqualFold(k, key))) {
			env[i] = key + "=" + val
			return env
		}
	}
	return append(env, key+"="+val)
}

func randomNonce() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func tailString(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[len(s)-maxBytes:]
}
