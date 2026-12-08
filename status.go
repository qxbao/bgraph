package bgraph

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/rules"
)

// SupportedEcosystems lists all language ecosystems analyzed by bgraph, in analyzer order.
var SupportedEcosystems = []string{"node", "rust", "python", "dotnet", "jvm", "go", "php", "ruby", "swift", "cpp", "dart", "elixir", "zig"}

// dynamicStatusTimeout bounds the environment probes of one ecosystem in RepoStatus (the HEAD analysis is not counted).
var dynamicStatusTimeout = 30 * time.Second

// SuggestRule returns a bgraph.toml snippet ([[config]], [[dynamic]] or [[rule]]) that can narrow or acknowledge u,
// or "" when u is already a diagnostic on bgraph.toml itself.
func SuggestRule(u UnresolvedImport) string {
	return rules.Suggest(u)
}

// RepoConfigStatus describes the active bgraph.toml configuration (tracked or local).
type RepoConfigStatus struct {
	Present           bool     `json:"present"`
	Source            string   `json:"source,omitempty"` // "tracked" or "local"
	Valid             bool     `json:"valid"`
	Error             string   `json:"error,omitempty"`
	Rules             int      `json:"rules,omitempty"`
	Configs           int      `json:"configs,omitempty"`
	Dynamics          int      `json:"dynamics,omitempty"`
	Generated         int      `json:"generated,omitempty"`
	DynamicEcosystems []string `json:"dynamic_ecosystems,omitempty"`
}

// EcosystemSummary summarizes one ecosystem's working-tree analysis.
type EcosystemSummary struct {
	Eco        string   `json:"eco"`
	Projects   int      `json:"projects"`
	TestUnits  int      `json:"test_units"`
	Runners    []string `json:"runners"`
	Edges      int      `json:"edges"`
	Unresolved int      `json:"unresolved"`
}

// RepoStats summarizes aggregate working-tree graph statistics.
type RepoStats struct {
	Files      int   `json:"files"`
	Edges      int   `json:"edges"`
	Units      int   `json:"units"`
	Unresolved int   `json:"unresolved"`
	ElapsedMs  int64 `json:"elapsed_ms"`
}

// RepoStatus summarizes repository health, configuration, index statistics, detected ecosystems and dynamic-layer stores.
type RepoStatus struct {
	Root        string             `json:"root"`
	Head        string             `json:"head,omitempty"`
	Unborn      bool               `json:"unborn,omitempty"`
	DefaultBase string             `json:"default_base,omitempty"`
	StateDir    string             `json:"state_dir,omitempty"`
	MemoryOnly  bool               `json:"memory_only,omitempty"`
	Config      RepoConfigStatus   `json:"config"`
	Stats       RepoStats          `json:"stats"`
	Ecosystems  []EcosystemSummary `json:"ecosystems"`
	Dynamic     []DynamicStatus    `json:"dynamic"`
	Warnings    []string           `json:"warnings"`
}

// RepoStatus inspects the repository's git state, bgraph.toml configuration, working-tree index statistics,
// detected ecosystems/runners, cache warnings and relevant dynamic-layer stores.
func (ix *Index) RepoStatus(ctx context.Context) (RepoStatus, error) {
	return ix.RepoStatusFor(ctx, "")
}

// RepoStatusFor is like RepoStatus, optionally filtering Ecosystems and Dynamic to a single ecosystem name when ecoFilter != "".
func (ix *Index) RepoStatusFor(ctx context.Context, ecoFilter string) (RepoStatus, error) {
	if ecoFilter != "" && !slices.Contains(SupportedEcosystems, ecoFilter) {
		return RepoStatus{}, fmt.Errorf("unknown ecosystem %q (supported: %s)", ecoFilter, strings.Join(SupportedEcosystems, ", "))
	}
	st := RepoStatus{
		Root:       ix.repo.Root,
		StateDir:   ix.stateDir,
		MemoryOnly: ix.opt.MemoryOnly,
		Ecosystems: []EcosystemSummary{},
		Dynamic:    []DynamicStatus{},
		Warnings:   nonNilStrings(ix.Warnings()),
	}

	head, herr := ix.memo.revParse(ctx, ix.repo, "HEAD")
	if herr != nil {
		if ctx.Err() != nil {
			return st, ctx.Err()
		}
		// Only a branch with no commit yet is unborn; a HEAD that cannot be read (corrupt repository, dangling ref) is an error.
		if unborn, uerr := ix.repo.HeadUnborn(ctx); uerr != nil || !unborn {
			return st, herr
		}
		st.Unborn = true
		cfg, _ := inspectDiskConfig(ix.repo.Root)
		st.Config = cfg
		if ecoFilter != "" {
			st.Ecosystems = append(st.Ecosystems, EcosystemSummary{Eco: ecoFilter, Runners: []string{}})
		}
		for _, e := range rules.DynamicEcosystems {
			if ecoFilter != "" && e != ecoFilter {
				continue
			}
			enabled := slices.Contains(st.Config.DynamicEcosystems, e)
			if ix.stateDir == "" {
				if ecoFilter != "" || enabled {
					st.Dynamic = append(st.Dynamic, DynamicStatus{
						Eco: e, Enabled: enabled, Unusable: map[string]int{}, Reasons: map[string]int{}, EnvError: "no state directory",
					})
				}
				continue
			}
			store := dynamic.StorePath(ix.stateDir, e)
			_, statErr := os.Stat(store)
			if statErr != nil && ecoFilter == "" && !enabled {
				continue
			}
			var recs []dynamic.Record
			var warn []string
			if statErr == nil {
				recs, warn = dynamic.Load(store)
			}
			if len(recs) == 0 && ecoFilter == "" && !enabled {
				continue
			}
			st.Dynamic = append(st.Dynamic, storeOnlyDynamicStatus(e, store, enabled, 0, recs, warn, "HEAD is unborn"))
		}
		st.Warnings = nonNilStrings(ix.Warnings())
		return st, nil
	}

	st.Head = head
	if mb, err := ix.DefaultBase(ctx); err == nil {
		st.DefaultBase = mb
	}

	start := time.Now()
	change, wt, err := ix.snapshotWorkingTree(ctx, head, nil)
	if err != nil {
		return st, err
	}

	var rf *rules.File
	var rulesKey string
	if wt.Has(rules.FileName) {
		src := "tracked"
		if slices.ContainsFunc(change.Files, localRules) {
			src = "local"
		}
		b, rerr := wt.Read(rules.FileName)
		if rerr != nil {
			st.Config = RepoConfigStatus{Present: true, Source: src, Valid: false, Error: rerr.Error()}
		} else {
			st.Config, rf, rulesKey = parseConfigStatus(src, b)
		}
	} else {
		cfg, parsed := inspectDiskConfig(ix.repo.Root)
		st.Config = cfg
		if parsed != nil {
			rf = parsed
			if b, err := os.ReadFile(filepath.Join(ix.repo.Root, rules.FileName)); err == nil {
				rulesKey = string(b)
			}
		}
	}

	ecos := Ecosystems(rf)
	if err := ix.prefetchTree(ctx, wt, rf, ecos, rulesKey); err != nil {
		return st, err
	}
	analyses, err := ix.analyzeEcos(ctx, wt, ecos, rulesKey)
	ix.cache.Flush()
	if err != nil {
		return st, err
	}

	st.Stats.Files = len(wt.Files())
	wtRecordableUnits := map[string]int{}
	hasUnits := map[string]bool{}
	for i, a := range analyses {
		name := ecos[i].Name()
		st.Stats.Edges += len(a.Edges)
		st.Stats.Units += len(a.Tests)
		st.Stats.Unresolved += len(a.Unresolved)

		runners := []string{}
		for _, u := range a.Tests {
			hasUnits[name] = true
			if !u.Whole {
				wtRecordableUnits[name]++
			}
			if u.Runner != "" && !slices.Contains(runners, u.Runner) {
				runners = append(runners, u.Runner)
			}
		}
		slices.Sort(runners)

		detected := len(a.Projects) > 0 || len(a.Tests) > 0 || len(a.Edges) > 0 || len(a.Unresolved) > 0
		if ecoFilter != "" {
			if name == ecoFilter {
				st.Ecosystems = append(st.Ecosystems, EcosystemSummary{
					Eco:        name,
					Projects:   len(a.Projects),
					TestUnits:  len(a.Tests),
					Runners:    runners,
					Edges:      len(a.Edges),
					Unresolved: len(a.Unresolved),
				})
			}
		} else if detected {
			st.Ecosystems = append(st.Ecosystems, EcosystemSummary{
				Eco:        name,
				Projects:   len(a.Projects),
				TestUnits:  len(a.Tests),
				Runners:    runners,
				Edges:      len(a.Edges),
				Unresolved: len(a.Unresolved),
			})
		}
	}
	st.Stats.ElapsedMs = time.Since(start).Milliseconds()

	var headAnalyzed bool
	var headErr error
	var unevaluated []string
	for _, e := range rules.DynamicEcosystems {
		if ecoFilter != "" && e != ecoFilter {
			continue
		}
		enabled := rf != nil && slices.Contains(rf.Dynamic.Ecosystems, e)
		storePath := ""
		storeExists := false
		if ix.stateDir != "" {
			storePath = dynamic.StorePath(ix.stateDir, e)
			_, statErr := os.Stat(storePath)
			storeExists = statErr == nil
		}
		if ecoFilter == "" && !hasUnits[e] && !enabled && !storeExists {
			continue
		}
		if ix.stateDir == "" {
			st.Dynamic = append(st.Dynamic, DynamicStatus{
				Eco:       e,
				Enabled:   enabled,
				TestUnits: wtRecordableUnits[e],
				Unusable:  map[string]int{},
				Reasons:   map[string]int{},
				EnvError:  "no state directory",
			})
			continue
		}
		// The HEAD analysis DynamicStatusOf needs runs once, under the caller's context (it can take long on a large or
		// cold repository); the deadline below then bounds only what is left, the environment probes.
		if !headAnalyzed {
			headAnalyzed = true
			if _, err := ix.analyzeRev(ctx, head); err != nil {
				if ctx.Err() != nil {
					return st, ctx.Err()
				}
				headErr = err
			}
		}
		derr := headErr
		var ds DynamicStatus
		if derr == nil {
			pctx, cancel := context.WithTimeout(ctx, dynamicStatusTimeout)
			ds, derr = ix.DynamicStatusOf(pctx, e)
			cancel()
			if derr != nil && errors.Is(derr, context.DeadlineExceeded) && ctx.Err() == nil {
				derr = fmt.Errorf("environment probe timed out after %s", dynamicStatusTimeout)
			}
		}
		if derr != nil {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			var recs []dynamic.Record
			var warn []string
			if storeExists {
				recs, warn = dynamic.Load(storePath)
			}
			// The records were not checked against HEAD: usable is unknown, not 0.
			ds = storeOnlyDynamicStatus(e, storePath, enabled, wtRecordableUnits[e], recs, warn, "usable records not evaluated: "+derr.Error())
			ds.UsableUnknown = true
			unevaluated = append(unevaluated, fmt.Sprintf("dynamic %s: usable records not evaluated: %v", e, derr))
		}
		if ds.Unusable == nil {
			ds.Unusable = map[string]int{}
		}
		if ds.Reasons == nil {
			ds.Reasons = map[string]int{}
		}
		if st.Config.Valid {
			ds.Enabled = enabled
		}
		if ecoFilter == "" && ds.Records == 0 && ds.TestUnits == 0 && !ds.Enabled && !hasUnits[e] {
			continue
		}
		st.Dynamic = append(st.Dynamic, ds)
	}

	st.Warnings = append(nonNilStrings(ix.Warnings()), unevaluated...)
	return st, nil
}

func inspectDiskConfig(root string) (RepoConfigStatus, *rules.File) {
	b, err := os.ReadFile(filepath.Join(root, rules.FileName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return RepoConfigStatus{Present: false, Valid: true}, nil
		}
		return RepoConfigStatus{Present: true, Source: "local", Valid: false, Error: err.Error()}, nil
	}
	cfg, rf, _ := parseConfigStatus("local", b)
	return cfg, rf
}

func parseConfigStatus(source string, data []byte) (RepoConfigStatus, *rules.File, string) {
	rf, err := rules.Parse(rules.FileName, data)
	if err != nil {
		return RepoConfigStatus{Present: true, Source: source, Valid: false, Error: err.Error()}, nil, ""
	}
	return RepoConfigStatus{
		Present:           true,
		Source:            source,
		Valid:             true,
		Rules:             len(rf.Rules),
		Configs:           len(rf.Configs),
		Dynamics:          len(rf.Dynamics),
		Generated:         len(rf.Generated),
		DynamicEcosystems: slices.Clone(rf.Dynamic.Ecosystems),
	}, rf, string(data)
}

func storeOnlyDynamicStatus(eco, store string, enabled bool, testUnits int, recs []dynamic.Record, warn []string, envErr string) DynamicStatus {
	ds := DynamicStatus{
		Eco:       eco,
		Enabled:   enabled,
		Store:     store,
		Records:   len(recs),
		TestUnits: testUnits,
		Unusable:  map[string]int{},
		Reasons:   map[string]int{},
		EnvError:  envErr,
		Warnings:  warn,
	}
	units := map[string]bool{}
	for _, r := range recs {
		units[r.Unit] = true
		if !r.Complete {
			for _, why := range strings.Split(r.Incomplete, "; ") {
				ds.Reasons[reasonKey(why)]++
			}
		}
	}
	ds.Units = len(units)
	return ds
}

func nonNilStrings(ss []string) []string {
	if ss == nil {
		return []string{}
	}
	return ss
}
