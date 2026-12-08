package bgraph

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/dynamic/dartdyn"
	"github.com/qxbao/bgraph/internal/dynamic/dotnetdyn"
	"github.com/qxbao/bgraph/internal/dynamic/elixirdyn"
	"github.com/qxbao/bgraph/internal/dynamic/godyn"
	"github.com/qxbao/bgraph/internal/dynamic/jvmdyn"
	"github.com/qxbao/bgraph/internal/dynamic/nodedyn"
	"github.com/qxbao/bgraph/internal/dynamic/phpdyn"
	"github.com/qxbao/bgraph/internal/dynamic/pydyn"
	"github.com/qxbao/bgraph/internal/dynamic/rbdyn"
	"github.com/qxbao/bgraph/internal/dynamic/rustdyn"
	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/gitx"
	"github.com/qxbao/bgraph/internal/graph"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// DoctorReport is the diagnostic report returned by Index.Doctor (`bgraph doctor`).
type DoctorReport struct {
	OK         bool              `json:"ok"`
	Root       string            `json:"root"`
	Git        DoctorGit         `json:"git"`
	Config     DoctorConfig      `json:"config"`
	Cache      DoctorCache       `json:"cache"`
	Index      *DoctorIndex      `json:"index,omitempty"`
	Ecosystems []DoctorEcosystem `json:"ecosystems"`
	Dynamic    []DoctorDynamic   `json:"dynamic"`
	Issues     []string          `json:"issues"`
	Warnings   []string          `json:"warnings"`
}

// DoctorGit describes repository history and default-base health.
type DoctorGit struct {
	Head           string `json:"head,omitempty"`
	Unborn         bool   `json:"unborn,omitempty"`
	Shallow        bool   `json:"shallow"`
	DefaultBase    string `json:"default_base,omitempty"`
	DefaultBaseRef string `json:"default_base_ref,omitempty"`
	BaseError      string `json:"base_error,omitempty"`
}

// DoctorConfig describes bgraph.toml presence, validation, and rule diagnostics.
type DoctorConfig struct {
	Present       bool     `json:"present"`
	Path          string   `json:"path,omitempty"`
	Source        string   `json:"source"` // "none" | "tracked" | "local"
	Valid         bool     `json:"valid"`
	Error         string   `json:"error,omitempty"`
	Rules         int      `json:"rules"`
	Generated     int      `json:"generated"`
	Configs       int      `json:"configs"`
	Dynamics      int      `json:"dynamics"`
	RubyAutoload  int      `json:"ruby_autoload"`
	IndexExclude  int      `json:"index_exclude"`
	LockfileLevel string   `json:"lockfile_level,omitempty"`
	DynamicLayer  []string `json:"dynamic_layer,omitempty"`
	Issues        []string `json:"issues"`
	Warnings      []string `json:"warnings"`
}

// DoctorCache describes the durable SQLite scan cache and state directory.
type DoctorCache struct {
	StateDir string   `json:"state_dir,omitempty"`
	DBPath   string   `json:"db_path,omitempty"`
	DBExists bool     `json:"db_exists"`
	DBBytes  int64    `json:"db_bytes"`
	Warnings []string `json:"warnings"`
}

// DoctorIndex summarizes the working-tree dependency graph.
type DoctorIndex struct {
	Files      int   `json:"files"`
	Edges      int   `json:"edges"`
	TestUnits  int   `json:"test_units"`
	Unresolved int   `json:"unresolved"`
	ElapsedMS  int64 `json:"elapsed_ms"`
}

// DoctorEcosystem summarizes one detected language ecosystem in the working tree.
type DoctorEcosystem struct {
	Eco        string   `json:"eco"`
	Projects   int      `json:"projects"`
	TestUnits  int      `json:"test_units"`
	Runners    []string `json:"runners"`
	Edges      int      `json:"edges"`
	Unresolved int      `json:"unresolved"`
}

// DoctorDynamic summarizes probe readiness and record status for one dynamic-layer ecosystem.
type DoctorDynamic struct {
	Eco         string `json:"eco"`
	Enabled     bool   `json:"enabled"`
	ProbeOK     bool   `json:"probe_ok"`
	RecordReady bool   `json:"record_ready"`
	Executable  string `json:"executable,omitempty"`
	ProbeDetail string `json:"probe_detail,omitempty"`
	ProbeError  string `json:"probe_error,omitempty"`
	EnvError    string `json:"env_error,omitempty"`
	RecordIssue string `json:"record_issue,omitempty"`
	Store       string `json:"store,omitempty"`
	TestUnits   int    `json:"test_units"` // units of the ecosystem in the working tree
	// HeadTestUnits: units of the ecosystem at HEAD, the tree the record status is computed against (when it ran).
	HeadTestUnits int            `json:"head_test_units,omitempty"`
	Records       int            `json:"records"`
	Units         int            `json:"units"`
	CurrentEnv    int            `json:"current_env"`
	Usable        int            `json:"usable"`
	Unusable      map[string]int `json:"unusable,omitempty"`
	Reasons       map[string]int `json:"reasons,omitempty"`
	Warnings      []string       `json:"warnings,omitempty"`
}

// doctorProbeTimeout bounds each dynamic-layer toolchain probe of Doctor.
const doctorProbeTimeout = 30 * time.Second

// Doctor inspects the repository, bgraph.toml rules, durable scan cache, ecosystem analyses, and all dynamic-layer probes.
func (ix *Index) Doctor(ctx context.Context) (DoctorReport, error) {
	rep := DoctorReport{
		OK:         true,
		Root:       ix.repo.Root,
		Config:     DoctorConfig{Source: "none", Valid: true, Issues: []string{}, Warnings: []string{}},
		Cache:      DoctorCache{StateDir: ix.stateDir, Warnings: []string{}},
		Ecosystems: []DoctorEcosystem{},
		Dynamic:    make([]DoctorDynamic, len(rules.DynamicEcosystems)),
		Issues:     []string{},
		Warnings:   []string{},
	}

	// 1. Git repository & base checks.
	if sh, err := ix.repo.IsShallow(ctx); err == nil {
		rep.Git.Shallow = sh
		if sh {
			rep.Warnings = append(rep.Warnings, "git: shallow clone; base commits may be missing and widen selections to full (use fetch-depth: 0 or git fetch --unshallow)")
		}
	}
	head, headErr := ix.repo.RevParse(ctx, "HEAD")
	if headErr != nil {
		rep.Git.Unborn = true
		rep.Warnings = append(rep.Warnings, "git: repository has no commits yet (HEAD is unborn)")
	} else {
		rep.Git.Head = head
		base, baseRef, berr := ix.defaultBaseWithRef(ctx)
		if berr != nil {
			rep.Git.BaseError = berr.Error()
			rep.Warnings = append(rep.Warnings, "git: "+berr.Error())
		} else {
			rep.Git.DefaultBase = base
			rep.Git.DefaultBaseRef = baseRef
		}
	}

	// 2. Working-tree snapshot & bgraph.toml loading.
	var wt tree.Tree
	var wtChanges []gitx.ChangedFile
	if !rep.Git.Unborn {
		ch, snapWT, err := ix.snapshotWorkingTree(ctx, head, nil)
		if err != nil {
			return rep, err
		}
		wt = snapWT
		wtChanges = ch.Files
	}
	rf, rulesKey, cfgErr := ix.inspectConfig(wt, wtChanges, &rep.Config)
	if cfgErr != nil {
		rep.Issues = append(rep.Issues, rep.Config.Issues...)
	}

	// 3. Working-tree ecosystem analysis & semantic bgraph.toml checks.
	unitCountsByEco := map[string]int{}
	if wt != nil {
		start := time.Now()
		if err := ix.cache.Prefetch(ctx, wt, withoutExcluded(wt.Files(), rf), 0); err != nil {
			return rep, err
		}
		ecos := Ecosystems(rf)
		analyses := make([]*eco.Analysis, 0, len(ecos))
		totalEdges := 0
		totalUnres := 0
		for _, e := range ecos {
			a, err := memoEco{Ecosystem: e, m: &ix.memo, rules: rulesKey}.Analyze(ctx, wt, ix.cache)
			if err != nil {
				ix.cache.Flush()
				return rep, err
			}
			analyses = append(analyses, a)
			totalEdges += len(a.Edges)

			realUnres := 0
			for _, u := range a.Unresolved {
				if configDiagnostic(u) {
					msg := fmt.Sprintf("bgraph.toml %s: %s", u.Spec, u.Detail)
					rep.Config.Warnings = append(rep.Config.Warnings, msg)
					continue
				}
				realUnres++
			}
			totalUnres += realUnres
			for _, u := range a.Tests {
				if !u.Whole {
					unitCountsByEco[e.Name()]++
				}
			}
			if len(a.Projects) > 0 || len(a.Tests) > 0 || len(a.Edges) > 0 || realUnres > 0 {
				var runners []string
				for _, u := range a.Tests {
					if u.Runner != "" && !slices.Contains(runners, u.Runner) {
						runners = append(runners, u.Runner)
					}
				}
				slices.Sort(runners)
				if runners == nil {
					runners = []string{}
				}
				rep.Ecosystems = append(rep.Ecosystems, DoctorEcosystem{
					Eco:        e.Name(),
					Projects:   len(a.Projects),
					TestUnits:  len(a.Tests),
					Runners:    runners,
					Edges:      len(a.Edges),
					Unresolved: realUnres,
				})
			}
		}
		ix.cache.Flush()

		dedupUnits := distinctUnits(analyses)
		rep.Index = &DoctorIndex{
			Files:      len(wt.Files()),
			Edges:      totalEdges,
			TestUnits:  len(dedupUnits),
			Unresolved: totalUnres,
			ElapsedMS:  time.Since(start).Milliseconds(),
		}

		if rf != nil {
			g := graph.Build(append(slices.Clip(analyses), eco.LinkAnalysis(wt))...)
			checkRuleSemantics(rf, wt, g, dedupUnits, &rep.Config)
			rep.Issues = append(rep.Issues, rep.Config.Issues...)
		}
		rep.Warnings = append(rep.Warnings, rep.Config.Warnings...)
	}

	// 4. Scan cache status (after Prefetch + Flush so scan.sqlite reflects current run).
	if ix.stateDir != "" {
		dbPath := filepath.Join(ix.stateDir, "scan.sqlite")
		rep.Cache.DBPath = dbPath
		if st, err := os.Stat(dbPath); err == nil && !st.IsDir() {
			rep.Cache.DBExists = true
			rep.Cache.DBBytes = st.Size()
			if wal, err := os.Stat(dbPath + "-wal"); err == nil && !wal.IsDir() {
				rep.Cache.DBBytes += wal.Size()
			}
		}
	}
	if cw := ix.Warnings(); len(cw) > 0 {
		rep.Cache.Warnings = cw
		for _, w := range cw {
			rep.Warnings = append(rep.Warnings, "cache: "+w)
		}
	}

	// 5. Dynamic-layer probe readiness & record status across all 7 ecosystems.
	// Warm the HEAD analysis once when needed so parallel DynamicStatusOf calls hit ix.memo without redoing work.
	canQueryHeadStatus := !rep.Git.Unborn && cfgErr == nil && ix.stateDir != ""
	if canQueryHeadStatus {
		needHead := false
		for _, e := range rules.DynamicEcosystems {
			store := dynamic.StorePath(ix.stateDir, e)
			_, stErr := os.Stat(store)
			enabled := rf != nil && slices.Contains(rf.Dynamic.Ecosystems, e)
			if stErr == nil || unitCountsByEco[e] > 0 || enabled {
				needHead = true
				break
			}
		}
		if needHead {
			if _, err := ix.analyzeRev(ctx, head); err != nil {
				// Every status query would redo (and fail) the same analysis: report it once and read the stores directly.
				canQueryHeadStatus = false
				rep.Warnings = append(rep.Warnings, "dynamic: HEAD analysis failed, record status read from the stores only: "+err.Error())
			}
		}
	}

	var wg sync.WaitGroup
	for i, ecoName := range rules.DynamicEcosystems {
		wg.Add(1)
		go func(idx int, e string) {
			defer wg.Done()
			rep.Dynamic[idx] = ix.doctorDynamicEco(ctx, e, rf, unitCountsByEco[e], canQueryHeadStatus)
		}(i, ecoName)
	}
	wg.Wait()

	for _, d := range rep.Dynamic {
		probeFailed := d.Enabled && !d.ProbeOK && d.ProbeError != ""
		if probeFailed {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("dynamic_layer: %s is enabled in bgraph.toml, but probe failed: %s", d.Eco, d.ProbeError))
		}
		if d.Enabled && d.ProbeOK && !d.RecordReady {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("dynamic_layer: %s is enabled in bgraph.toml, but `bgraph record` cannot run: %s", d.Eco, d.RecordIssue))
		}
		if !probeFailed && (d.Enabled || d.Records > 0) && d.EnvError != "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("dynamic (%s): environment not usable at HEAD: %s", d.Eco, d.EnvError))
		}
		for _, w := range d.Warnings {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("dynamic (%s): %s", d.Eco, w))
		}
	}

	rep.OK = len(rep.Issues) == 0
	return rep, nil
}

func (ix *Index) inspectConfig(wt tree.Tree, wtChanges []gitx.ChangedFile, out *DoctorConfig) (*rules.File, string, error) {
	var raw []byte
	var err error
	if wt != nil && wt.Has(rules.FileName) {
		out.Present = true
		out.Path = rules.FileName
		if slices.ContainsFunc(wtChanges, localRules) {
			out.Source = "local"
		} else {
			out.Source = "tracked"
		}
		raw, err = wt.Read(rules.FileName)
		if err != nil {
			out.Valid = false
			out.Error = err.Error()
			out.Issues = append(out.Issues, "bgraph.toml: "+err.Error())
			return nil, "", err
		}
	} else {
		raw, err = os.ReadFile(filepath.Join(ix.repo.Root, rules.FileName))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, "", nil
			}
			out.Present = true
			out.Path = rules.FileName
			out.Source = "local"
			out.Valid = false
			out.Error = err.Error()
			out.Issues = append(out.Issues, "bgraph.toml: "+err.Error())
			return nil, "", err
		}
		out.Present = true
		out.Path = rules.FileName
		out.Source = "local"
	}

	rf, err := rules.Parse(rules.FileName, raw)
	if err != nil {
		out.Valid = false
		out.Error = err.Error()
		out.Issues = append(out.Issues, "bgraph.toml: invalid configuration (selections widen to full): "+err.Error())
		return nil, "", err
	}
	out.Valid = true
	out.Rules = len(rf.Rules)
	out.Generated = len(rf.Generated)
	out.Configs = len(rf.Configs)
	out.Dynamics = len(rf.Dynamics)
	out.RubyAutoload = len(rf.RubyAutoload)
	out.IndexExclude = len(rf.Index.Exclude)
	out.LockfileLevel = rf.LockLevel()
	if len(rf.Dynamic.Ecosystems) > 0 {
		out.DynamicLayer = slices.Clone(rf.Dynamic.Ecosystems)
	}
	return rf, string(raw), nil
}

func checkRuleSemantics(rf *rules.File, wt tree.Tree, g *graph.Graph, units []model.TestUnit, out *DoctorConfig) {
	files := wt.Files()
	for _, r := range rf.Rules {
		if r.AffectsNone {
			rejected := 0
			first := ""
			for _, f := range files {
				matched := false
				for _, p := range r.Paths {
					if p.Match(f) {
						matched = true
						break
					}
				}
				if matched && g.IsNode(f) {
					if rejected == 0 {
						first = f
					}
					rejected++
				}
			}
			if rejected > 0 {
				out.Warnings = append(out.Warnings, fmt.Sprintf("bgraph.toml rule #%d: affects = \"none\" matches %d graph node(s) (e.g. %s) where it is ignored (rule_rejected)", r.Index+1, rejected, first))
			}
			continue
		}
		for _, target := range r.Affects {
			if !slices.ContainsFunc(units, func(u model.TestUnit) bool { return selector.RuleTargetMatches(u, target) }) {
				out.Issues = append(out.Issues, fmt.Sprintf("bgraph.toml rule #%d: affects target %q matches no test unit (widens selection to full when triggered)", r.Index+1, target))
			}
		}
	}
	for _, c := range rf.Configs {
		if !wt.Has(c.File) {
			out.Warnings = append(out.Warnings, fmt.Sprintf("bgraph.toml config #%d: file %q does not exist (stale declaration)", c.Index+1, c.File))
		}
	}
	for i, d := range rf.Dynamics {
		prefix := fmt.Sprintf("bgraph.toml [[dynamic]] #%d ", i+1)
		if slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, prefix) }) {
			continue
		}
		if !wt.Has(d.File) {
			out.Warnings = append(out.Warnings, fmt.Sprintf("bgraph.toml [[dynamic]] #%d file = %q: file does not exist (stale declaration)", i+1, d.File))
		} else if path.Ext(d.File) != ".py" && !doctorRubyFile(wt, d.File) {
			out.Warnings = append(out.Warnings, fmt.Sprintf("bgraph.toml [[dynamic]] #%d file = %q: is neither a Python nor a Ruby file (declaration has no effect)", i+1, d.File))
		}
	}
	for i, gen := range rf.Generated {
		owner := path.Clean(strings.ReplaceAll(gen.Owner, "\\", "/"))
		if owner != "." && !wt.IsDir(owner) {
			out.Warnings = append(out.Warnings, fmt.Sprintf("bgraph.toml generated #%d: owner directory %q does not exist", i+1, gen.Owner))
		}
	}
}

func doctorRubyFile(t tree.Tree, p string) bool {
	switch path.Ext(p) {
	case ".rb", ".rake", ".ru", ".gemspec":
		return true
	case "":
	default:
		return false
	}
	switch path.Base(p) {
	case "Gemfile", "Rakefile", "rakefile":
		return true
	}
	switch path.Base(path.Dir(p)) {
	case "bin", "exe", "libexec":
	default:
		return false
	}
	src, err := t.Read(p)
	if err != nil || !strings.HasPrefix(string(src), "#!") {
		return false
	}
	line, _, _ := strings.Cut(string(src), "\n")
	return strings.Contains(line, "ruby")
}

func (ix *Index) doctorDynamicEco(ctx context.Context, e string, rf *rules.File, wtUnits int, canQueryHeadStatus bool) DoctorDynamic {
	// The probes get a deadline of their own (a hung interpreter must not stall doctor); the HEAD status query below does not
	// share it, since it may analyze HEAD and its environment probes carry their own timeouts.
	pctx, cancel := context.WithTimeout(ctx, doctorProbeTimeout)
	defer cancel()

	d := DoctorDynamic{
		Eco:       e,
		Enabled:   rf != nil && slices.Contains(rf.Dynamic.Ecosystems, e),
		TestUnits: wtUnits,
	}
	var hint statusHint
	if ix.stateDir != "" {
		d.Store = dynamic.StorePath(ix.stateDir, e)
	}

	// Probe toolchain & collector readiness.
	pyCfg, nodeCfg, _ := ix.dynamicConfig(rf)
	switch e {
	case "python":
		exe, err := pydyn.ResolvePython(ix.repo.Root, pyCfg)
		if err != nil {
			d.ProbeError = err.Error()
		} else {
			d.Executable = exe
			if in, err := ix.probes.Get(pctx, exe, ix.repo.Root, ix.tmpDir()); err != nil {
				d.ProbeError = err.Error()
			} else {
				d.ProbeOK = true
				d.RecordReady = true
				for _, l := range in.Lines {
					if impl, ok := strings.CutPrefix(l, "implementation="); ok {
						fs := strings.Fields(impl)
						if len(fs) >= 2 {
							d.ProbeDetail = fs[0] + " " + fs[1]
						} else {
							d.ProbeDetail = impl
						}
						break
					}
				}
			}
		}
	case "node":
		exe, err := nodedyn.ResolveNode(ix.repo.Root, nodeCfg)
		if err != nil {
			d.ProbeError = err.Error()
		} else {
			d.Executable = exe
			if lines, err := ix.nodeProbes.Get(pctx, exe, ix.repo.Root); err != nil {
				d.ProbeError = err.Error()
			} else {
				d.ProbeOK = true
				d.RecordReady = true
				if len(lines) > 0 {
					d.ProbeDetail = lines[0]
				}
			}
		}
	case jvmdyn.Eco:
		home, err := jvmdyn.JavaHome(nil)
		if err != nil {
			d.ProbeError = err.Error()
		} else {
			// Say where the home came from: JavaHome falls back to the home of `java` on PATH when JAVA_HOME is unset.
			src := "java on PATH → " + home
			if os.Getenv("JAVA_HOME") != "" {
				src = "JAVA_HOME=" + home
			}
			ext := ""
			if runtime.GOOS == "windows" {
				ext = ".exe"
			}
			javaBin := filepath.Join(home, "bin", "java"+ext)
			if st, err := os.Stat(javaBin); err != nil || st.IsDir() {
				if err != nil {
					d.ProbeError = fmt.Sprintf("%s: %v", src, err)
				} else {
					d.ProbeError = fmt.Sprintf("%s: %s is a directory", src, javaBin)
				}
			} else {
				d.Executable = javaBin
				d.ProbeOK = true
				d.ProbeDetail = src
				stJavac, errJavac := os.Stat(filepath.Join(home, "bin", "javac"+ext))
				stJar, errJar := os.Stat(filepath.Join(home, "bin", "jar"+ext))
				if errJavac == nil && !stJavac.IsDir() && errJar == nil && !stJar.IsDir() {
					d.RecordReady = true
				} else {
					d.RecordIssue = "javac/jar missing under " + filepath.Join(home, "bin") + " (JDK required to compile the JVM recording agent)"
				}
			}
		}
	case dotnetdyn.Eco:
		if exe, err := exec.LookPath("dotnet"); err != nil {
			d.ProbeError = err.Error()
		} else {
			d.Executable = exe
			if sdk, err := dotnetdyn.SDK(pctx, ix.repo.Root, nil); err != nil {
				d.ProbeError = err.Error()
			} else {
				d.ProbeOK = true
				d.RecordReady = true
				hint.dotnetSDK = sdk // the status query reuses it instead of running dotnet again
				if len(sdk) > 0 {
					d.ProbeDetail = "dotnet " + strings.TrimPrefix(sdk[0], "--version ")
				}
			}
		}
	case rbdyn.Eco:
		exe, err := ix.rubyExe(rf)
		if err != nil {
			d.ProbeError = err.Error()
		} else {
			d.Executable = exe
			if desc, err := ix.rubyProbes.Get(pctx, exe); err != nil {
				d.ProbeError = err.Error()
			} else {
				d.ProbeOK = true
				d.RecordReady = true
				d.ProbeDetail = desc
			}
		}
	case phpdyn.Eco:
		exe, probe, err := ix.phpProbe(pctx, rf)
		if err != nil {
			d.ProbeError = err.Error()
		} else {
			d.Executable = exe
			d.ProbeOK = true
			d.ProbeDetail = "PHP " + probe.Version
			if probe.Xdebug != "" {
				d.ProbeDetail += " (Xdebug " + probe.Xdebug + ")"
			}
			if why := phpdyn.Check(probe); why != "" {
				d.RecordIssue = why
			} else {
				d.RecordReady = true
			}
		}
	case godyn.Eco:
		exe, probe, err := ix.goProbe(pctx, rf, nil)
		if err != nil {
			d.ProbeError = err.Error()
		} else {
			d.Executable = exe
			d.ProbeOK = true
			d.RecordReady = true
			d.ProbeDetail = strings.TrimSpace(probe.Get("GOVERSION") + " " + probe.Get("GOOS") + "/" + probe.Get("GOARCH"))
		}
	case rustdyn.Eco:
		exe, probe, err := ix.rustProbe(pctx, rf, nil)
		if err != nil {
			d.ProbeError = err.Error()
		} else {
			d.Executable = exe
			d.ProbeOK = true
			d.ProbeDetail = strings.TrimSpace("cargo " + probe.CargoVersion + " " + probe.Host)
			if why := rustdyn.Check(probe); why != "" {
				d.RecordIssue = why
			} else {
				d.RecordReady = true
			}
		}
	case dartdyn.Eco:
		exe, err := ix.dartExe(rf)
		if err != nil {
			d.ProbeError = err.Error()
			break
		}
		d.Executable = exe
		probe, err := ix.dartProbes.GetDart(pctx, exe)
		if err != nil {
			d.ProbeError = err.Error()
			break
		}
		d.ProbeOK = true
		d.RecordReady = true
		d.ProbeDetail = probe.Version
		// Flutter is needed only by Flutter packages; its absence is a record issue for them, not a probe failure.
		if fexe, ferr := ix.flutterExe(rf); ferr != nil {
			d.ProbeDetail += " (flutter: " + ferr.Error() + ")"
		} else if fp, ferr := ix.dartProbes.GetFlutter(pctx, fexe); ferr != nil {
			d.ProbeDetail += " (flutter: " + ferr.Error() + ")"
		} else {
			d.ProbeDetail += " | " + fp.Version
		}
	case elixirdyn.Eco:
		exe, probe, err := ix.elixirProbe(pctx, rf)
		if err != nil {
			d.ProbeError = err.Error()
		} else {
			d.Executable = exe
			d.ProbeOK = true
			d.ProbeDetail = "Elixir " + probe.ElixirVersion
			if probe.OTPVersion != "" {
				d.ProbeDetail += " (OTP " + probe.OTPVersion + ")"
			}
			if probe.MixExe == "" {
				d.RecordIssue = "mix executable not found (required for recording)"
			} else {
				d.RecordReady = true
			}
		}
	}

	// Populate DynamicStatus counts when records or test units exist (or when enabled).
	loadStoreFallback := func() {
		recs, warns := dynamic.Load(d.Store)
		d.Records = len(recs)
		d.Warnings = append(d.Warnings, warns...)
		seen := map[string]bool{}
		for _, r := range recs {
			seen[r.Unit] = true
		}
		d.Units = len(seen)
	}
	if d.Store != "" {
		_, storeErr := os.Stat(d.Store)
		if canQueryHeadStatus && (storeErr == nil || wtUnits > 0 || d.Enabled) {
			if st, err := ix.dynamicStatusOf(ctx, e, hint); err == nil {
				d.HeadTestUnits = st.TestUnits
				d.Records = st.Records
				d.Units = st.Units
				d.CurrentEnv = st.CurrentEnv
				d.Usable = st.Usable
				d.EnvError = st.EnvError
				if len(st.Unusable) > 0 {
					d.Unusable = st.Unusable
				}
				if len(st.Reasons) > 0 {
					d.Reasons = st.Reasons
				}
				if len(st.Warnings) > 0 {
					d.Warnings = st.Warnings
				}
			} else {
				d.Warnings = append(d.Warnings, "HEAD status unavailable: "+err.Error())
				if storeErr == nil {
					loadStoreFallback()
				}
			}
		} else if storeErr == nil {
			loadStoreFallback()
		}
	}
	return d
}
