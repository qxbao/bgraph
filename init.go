package bgraph

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/qxbao/bgraph/internal/classify"
	"github.com/qxbao/bgraph/internal/contract"
	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/graph"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/rules"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

// InitOptions configures Index.Init (`bgraph init`).
type InitOptions struct {
	// Write writes the synthesized configuration to <root>/bgraph.toml. When false, Init performs a read-only preview.
	Write bool
	// Force allows overwriting an existing <root>/bgraph.toml when Write is true.
	Force bool
}

// InitHotspot describes one ranked widening hotspot in the repository along with a validated, zero-placeholder
// bgraph.toml snippet grounded in real repository files and project directories.
type InitHotspot struct {
	File       string `json:"file"`
	Line       int    `json:"line,omitempty"`
	Kind       string `json:"kind"` // "config" | "dynamic" | "generated" | "rule"
	Class      string `json:"class"`
	Scope      string `json:"scope,omitempty"`
	BlastUnits int    `json:"blast_units"`
	Detail     string `json:"detail,omitempty"`
	Snippet    string `json:"snippet"`
}

// InitReport is the synthesized configuration and diagnostic summary returned by Index.Init (`bgraph init`).
type InitReport struct {
	Root               string        `json:"root"`
	Path               string        `json:"path"`
	TOML               string        `json:"toml"`
	Written            bool          `json:"written"`
	Overwritten        bool          `json:"overwritten,omitempty"`
	Projects           int           `json:"projects"`
	TestUnits          int           `json:"test_units"`
	IndexExclude       []string      `json:"index_exclude"`
	NestedGlobalInputs string        `json:"nested_global_inputs,omitempty"`
	LockfileLevel      string        `json:"lockfile_level,omitempty"`
	RustRunner         string        `json:"rust_runner,omitempty"`
	Hotspots           []InitHotspot `json:"hotspots"`
	Doctor             DoctorReport  `json:"doctor"`
}

// candidateArtifactDirs are common generated build/framework/coverage output directories suitable for [index] exclude
// when present in the repository and containing no test units.
var candidateArtifactDirs = []string{
	"dist",
	"build",
	".next",
	"coverage",
	".nuxt",
	".output",
	".svelte-kit",
	".turbo",
	"storybook-static",
	"htmlcov",
}

const maxInitHotspots = 10

// Init synthesizes a validated, zero-placeholder starter bgraph.toml tailored to the repository, reusing Index.Doctor.
// When opt.Write is true, the generated configuration is written to <root>/bgraph.toml (refusing to overwrite an
// existing file unless opt.Force is true) and Index.Doctor is re-run to verify the written configuration.
func (ix *Index) Init(ctx context.Context, opt InitOptions) (InitReport, error) {
	cfgPath := filepath.Join(ix.repo.Root, rules.FileName)
	_, statErr := os.Stat(cfgPath)
	existed := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return InitReport{}, fmt.Errorf("%s: %w", rules.FileName, statErr)
	}
	if opt.Write && existed && !opt.Force {
		return InitReport{}, fmt.Errorf("%s already exists (use --force to overwrite)", rules.FileName)
	}

	doc, err := ix.Doctor(ctx)
	if err != nil {
		return InitReport{}, err
	}

	var wt tree.Tree
	var analyses []*eco.Analysis
	var allProjects []eco.Project
	var allUnits []model.TestUnit
	var allUnres []model.Unresolved
	if !doc.Git.Unborn {
		_, snapWT, err := ix.repo.Snapshot(ctx, doc.Git.Head)
		if err != nil {
			return InitReport{}, err
		}
		wt = snapWT
		if err := ix.cache.Prefetch(ctx, wt, wt.Files(), 0); err != nil {
			return InitReport{}, err
		}
		for _, e := range Ecosystems(nil) {
			a, err := memoEco{Ecosystem: e, m: &ix.memo, rules: ""}.Analyze(ctx, wt, ix.cache)
			if err != nil {
				ix.cache.Flush()
				return InitReport{}, err
			}
			analyses = append(analyses, a)
			allProjects = append(allProjects, a.Projects...)
			allUnits = append(allUnits, a.Tests...)
			allUnres = append(allUnres, a.Unresolved...)
		}
		ix.cache.Flush()
	}

	dedupUnits := selector.DedupUnits(allUnits)
	var g *graph.Graph
	if wt != nil {
		gAnalyses := append(slices.Clip(analyses), eco.LinkAnalysis(wt))
		if ca := contract.BuildAnalysis(wt, nil); ca != nil {
			gAnalyses = append(gAnalyses, ca)
		}
		g = graph.Build(gAnalyses...)
	}

	excludes := detectArtifactExcludes(ix.repo.Root, wt, g, analyses, allProjects, dedupUnits)
	nestedGlobal := ""
	if countUniqueProjectDirs(allProjects) > 1 || len(allProjects) > 1 {
		nestedGlobal = rules.NestedGlobalSubtree
	}
	lockLevel := ""
	if hasNodeLockfileForL2(ix.repo.Root, wt) {
		lockLevel = rules.LockL2
	}
	rustRunner := ""
	if hasNextestConfigRepo(ix.repo.Root, wt) {
		rustRunner = rules.RustRunnerAuto
	}

	hotspots := rankInitHotspots(wt, g, allProjects, dedupUnits, allUnres)
	tomlText := renderInitTOML(doc, len(allProjects), len(dedupUnits), excludes, nestedGlobal, rustRunner, lockLevel, hotspots)

	// Validate the synthesized configuration (both syntax and semantic rule checks) before returning or writing.
	parsed, err := rules.Parse(rules.FileName, []byte(tomlText))
	if err != nil {
		return InitReport{}, fmt.Errorf("internal: synthesized bgraph.toml failed validation: %w", err)
	}
	if wt != nil && g != nil {
		var check DoctorConfig
		checkRuleSemantics(parsed, wt, g, dedupUnits, &check)
		if len(check.Issues) > 0 {
			return InitReport{}, fmt.Errorf("internal: synthesized bgraph.toml has semantic issues: %s", strings.Join(check.Issues, "; "))
		}
	}

	rep := InitReport{
		Root:               ix.repo.Root,
		Path:               rules.FileName,
		TOML:               tomlText,
		Projects:           len(allProjects),
		TestUnits:          len(dedupUnits),
		IndexExclude:       excludes,
		NestedGlobalInputs: nestedGlobal,
		LockfileLevel:      lockLevel,
		RustRunner:         rustRunner,
		Hotspots:           hotspots,
		Doctor:             doc,
	}

	if opt.Write {
		if err := os.WriteFile(cfgPath, []byte(tomlText), 0o644); err != nil {
			return InitReport{}, fmt.Errorf("write %s: %w", rules.FileName, err)
		}
		rep.Written = true
		rep.Overwritten = existed
		postDoc, err := ix.Doctor(ctx)
		if err != nil {
			return InitReport{}, err
		}
		rep.Doctor = postDoc
	}
	return rep, nil
}

func countUniqueProjectDirs(projects []eco.Project) int {
	seen := map[string]bool{}
	for _, p := range projects {
		seen[p.Dir] = true
	}
	return len(seen)
}

func detectArtifactExcludes(root string, wt tree.Tree, g *graph.Graph, analyses []*eco.Analysis, projects []eco.Project, units []model.TestUnit) []string {
	bases := []string{"."}
	for _, pr := range projects {
		if pr.Dir != "" && pr.Dir != "." && !slices.Contains(bases, pr.Dir) {
			bases = append(bases, pr.Dir)
		}
	}
	sort.Strings(bases)

	var wtFiles []string
	if wt != nil {
		wtFiles = wt.Files()
	}

	// Fail-closed guard: never auto-exclude a directory that contains nested subprojects, test units, files depended on
	// via direct or EdgePattern globs (g.HasDependents), global widening inputs (Dockerfile, Makefile, .env...),
	// manifests/configs/lockfiles, or tracked source/script files (especially ambiguous directories such as `build/`).
	dirUnsafeToExclude := func(dir, cand string) bool {
		for _, pr := range projects {
			if pr.Dir != "." && eco.Within(pr.Dir, dir) {
				return true
			}
		}
		for _, u := range units {
			if selector.RuleTargetMatches(u, dir) {
				return true
			}
			for _, f := range u.Files {
				if eco.Within(f, dir) {
					return true
				}
			}
		}
		for _, a := range analyses {
			for _, ed := range a.Edges {
				if eco.Within(ed.To, dir) || eco.Within(ed.From, dir) {
					return true
				}
			}
		}
		for _, f := range wtFiles {
			if !eco.Within(f, dir) {
				continue
			}
			if g != nil {
				if g.HasDependents(f) {
					return true
				}
				switch g.Role(f) {
				case model.RoleTest, model.RoleManifest, model.RoleConfig, model.RoleLock:
					return true
				}
			}
			if _, isGlob := classify.Global(f); isGlob {
				return true
			}
			if cand == "build" && !classify.Harmless(f) {
				return true
			}
			if isHandwrittenSourceOrScript(f) {
				return true
			}
		}
		return false
	}

	dirExists := func(rel string) bool {
		if wt != nil && wt.IsDir(rel) {
			return true
		}
		st, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		return err == nil && st.IsDir()
	}

	out := []string{}
	seen := map[string]bool{}
	for _, base := range bases {
		for _, cand := range candidateArtifactDirs {
			rel := cand
			if base != "." {
				rel = base + "/" + cand
			}
			if seen[rel] || !dirExists(rel) || dirUnsafeToExclude(rel, cand) {
				continue
			}
			pat := escapeInitGlob(rel) + "/**"
			if pat == rules.FileName {
				continue
			}
			seen[rel] = true
			out = append(out, pat)
		}
	}
	sort.Strings(out)
	return out
}

func isHandwrittenSourceOrScript(p string) bool {
	if strings.HasSuffix(p, ".d.ts") || strings.HasSuffix(p, ".d.mts") || strings.HasSuffix(p, ".d.cts") {
		return false
	}
	switch path.Ext(p) {
	case ".go", ".rs", ".py", ".pyi", ".rb", ".rake", ".java", ".kt", ".kts", ".scala", ".groovy",
		".cs", ".fs", ".vb", ".php", ".swift", ".zig", ".ex", ".exs", ".dart",
		".c", ".cc", ".cpp", ".cxx", ".h", ".hh", ".hpp",
		".ts", ".tsx", ".mts", ".cts", ".vue", ".svelte",
		".sh", ".bash", ".zsh", ".ps1", ".bat", ".cmd":
		return true
	}
	return false
}

func escapeInitGlob(s string) string {
	var b strings.Builder
	for _, c := range s {
		if strings.ContainsRune(`*?[]{}\`, c) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func hasNodeLockfileForL2(root string, wt tree.Tree) bool {
	isL2Lock := func(p string) bool {
		if strings.Contains("/"+p, "/node_modules/") {
			return false
		}
		switch path.Base(p) {
		case "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml":
			return true
		}
		return false
	}
	if wt != nil {
		for _, f := range wt.Files() {
			if isL2Lock(f) {
				return true
			}
		}
	}
	for _, name := range []string{"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml"} {
		if st, err := os.Stat(filepath.Join(root, name)); err == nil && !st.IsDir() {
			return true
		}
	}
	return false
}

func hasNextestConfigRepo(root string, wt tree.Tree) bool {
	if wt != nil {
		for _, f := range wt.Files() {
			if path.Base(f) == "nextest.toml" && path.Base(path.Dir(f)) == ".config" {
				return true
			}
		}
	}
	st, err := os.Stat(filepath.Join(root, ".config", "nextest.toml"))
	return err == nil && !st.IsDir()
}

type hotspotGroupKey struct {
	kind string
	file string
}

type hotspotGroup struct {
	key       hotspotGroupKey
	line      int
	class     string
	scopeTier model.Tier
	scopeDir  string
	detail    string
	replaces  []string
	seeds     []string
}

func rankInitHotspots(wt tree.Tree, g *graph.Graph, projects []eco.Project, units []model.TestUnit, unres []model.Unresolved) []InitHotspot {
	if wt == nil || len(unres) == 0 {
		return []InitHotspot{}
	}
	fileToUnits := map[string][]string{}
	for _, u := range units {
		for _, f := range u.Files {
			fileToUnits[f] = append(fileToUnits[f], u.ID)
		}
	}

	groups := map[hotspotGroupKey]*hotspotGroup{}
	var order []hotspotGroupKey

	for _, u := range unres {
		if u.ScopeTier == model.TierNone || u.File == rules.FileName {
			continue
		}
		if strings.HasPrefix(u.Detail, model.ReasonConfigIsCode+":") {
			cfgFile, rest, ok := strings.Cut(u.Spec, ": ")
			if !ok {
				continue
			}
			cfgKey, _, _ := strings.Cut(rest, " ")
			if !wt.Has(cfgFile) || !slices.Contains(rules.ConfigKeys, cfgKey) {
				continue
			}
			gk := hotspotGroupKey{kind: "config", file: cfgFile}
			a := groups[gk]
			if a == nil {
				a = &hotspotGroup{
					key:       gk,
					class:     model.ReasonConfigIsCode,
					scopeTier: u.ScopeTier,
					scopeDir:  u.ScopeDir,
					detail:    u.Detail,
				}
				groups[gk] = a
				order = append(order, gk)
			}
			if !slices.Contains(a.replaces, cfgKey) {
				a.replaces = append(a.replaces, cfgKey)
			}
			if u.File != "" && !slices.Contains(a.seeds, u.File) {
				a.seeds = append(a.seeds, u.File)
			}
			continue
		}

		if u.Class == model.UnresolvedDynamic && wt.Has(u.File) && (path.Ext(u.File) == ".py" || doctorRubyFile(wt, u.File)) {
			gk := hotspotGroupKey{kind: "dynamic", file: u.File}
			a := groups[gk]
			if a == nil {
				a = &hotspotGroup{
					key:       gk,
					line:      u.Line,
					class:     string(u.Class),
					scopeTier: u.ScopeTier,
					scopeDir:  u.ScopeDir,
					detail:    u.Detail,
					seeds:     []string{u.File},
				}
				groups[gk] = a
				order = append(order, gk)
			}
			continue
		}

		if strings.HasPrefix(u.Detail, model.ReasonGeneratedOutput+":") {
			owner := cleanOwnerDir(wt, projects, u.ScopeDir, u.File)
			if owner == "" {
				continue
			}
			gk := hotspotGroupKey{kind: "generated", file: owner}
			a := groups[gk]
			if a == nil {
				a = &hotspotGroup{
					key:       gk,
					line:      u.Line,
					class:     model.ReasonGeneratedOutput,
					scopeTier: u.ScopeTier,
					scopeDir:  owner,
					detail:    u.Detail,
				}
				groups[gk] = a
				order = append(order, gk)
			}
			if u.File != "" && !slices.Contains(a.seeds, u.File) {
				a.seeds = append(a.seeds, u.File)
			}
			continue
		}

		if !wt.Has(u.File) {
			continue
		}
		gk := hotspotGroupKey{kind: "rule", file: u.File}
		a := groups[gk]
		if a == nil {
			a = &hotspotGroup{
				key:       gk,
				line:      u.Line,
				class:     string(u.Class),
				scopeTier: u.ScopeTier,
				scopeDir:  u.ScopeDir,
				detail:    u.Detail,
				seeds:     []string{u.File},
			}
			groups[gk] = a
			order = append(order, gk)
		}
	}

	blastCount := func(a *hotspotGroup) int {
		if len(units) == 0 {
			return 0
		}
		if a.scopeTier == model.TierFull || a.scopeDir == "" || a.scopeDir == "." {
			return len(units)
		}
		hit := map[string]bool{}
		for _, tu := range units {
			if selector.RuleTargetMatches(tu, a.scopeDir) {
				hit[tu.ID] = true
			}
		}
		if g != nil && len(a.seeds) > 0 {
			seeds := make([]graph.Seed, 0, len(a.seeds))
			for _, s := range a.seeds {
				seeds = append(seeds, graph.Seed{Path: s})
			}
			for reached := range g.Walk(seeds) {
				for _, id := range fileToUnits[reached] {
					hit[id] = true
				}
			}
		}
		return len(hit)
	}

	out := []InitHotspot{}
	for _, gk := range order {
		a := groups[gk]
		snippet := buildZeroPlaceholderSnippet(wt, projects, units, a)
		if snippet == "" {
			continue
		}
		parsed, err := rules.Parse(rules.FileName, []byte(snippet))
		if err != nil {
			continue
		}
		if g != nil {
			var check DoctorConfig
			checkRuleSemantics(parsed, wt, g, units, &check)
			if len(check.Issues) > 0 {
				continue
			}
		}
		out = append(out, InitHotspot{
			File:       a.key.file,
			Line:       a.line,
			Kind:       a.key.kind,
			Class:      a.class,
			Scope:      a.scopeDir,
			BlastUnits: blastCount(a),
			Detail:     a.detail,
			Snippet:    snippet,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].BlastUnits != out[j].BlastUnits {
			return out[i].BlastUnits > out[j].BlastUnits
		}
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Kind < out[j].Kind
	})
	if len(out) > maxInitHotspots {
		out = out[:maxInitHotspots]
	}
	return out
}

func cleanOwnerDir(wt tree.Tree, projects []eco.Project, scopeDir, file string) string {
	for _, cand := range []string{scopeDir, nearestProjDir(projects, file), path.Dir(file)} {
		if cand == "" {
			continue
		}
		c := path.Clean(strings.ReplaceAll(cand, "\\", "/"))
		if c == "." || (c != ".." && !strings.HasPrefix(c, "../") && wt.IsDir(c)) {
			return c
		}
	}
	return ""
}

func nearestProjDir(projects []eco.Project, file string) string {
	if pr, ok := eco.NearestProject(projects, file); ok {
		return pr.Dir
	}
	return ""
}

func realRuleTargetDir(projects []eco.Project, units []model.TestUnit, scopeDir, file string) string {
	matchesAny := func(d string) bool {
		if d == "" {
			return false
		}
		return slices.ContainsFunc(units, func(u model.TestUnit) bool { return selector.RuleTargetMatches(u, d) })
	}
	for _, cand := range []string{scopeDir, nearestProjDir(projects, file), path.Dir(file), "."} {
		c := path.Clean(strings.ReplaceAll(cand, "\\", "/"))
		if c == ".." || strings.HasPrefix(c, "../") {
			continue
		}
		if matchesAny(c) {
			return c
		}
	}
	return ""
}

func buildZeroPlaceholderSnippet(wt tree.Tree, projects []eco.Project, units []model.TestUnit, a *hotspotGroup) string {
	switch a.key.kind {
	case "config":
		if len(a.replaces) == 0 {
			return ""
		}
		reps := slices.Clone(a.replaces)
		sort.Strings(reps)
		return fmt.Sprintf("[[config]]\nfile = %s\nreplaces = %s\nreason = %s",
			tomlQuote(a.key.file), tomlStringArray(reps),
			tomlQuote("computed runner config keys in "+a.key.file+" resolve within existing workspace packages"))
	case "dynamic":
		ext := "*.py"
		if doctorRubyFile(wt, a.key.file) {
			ext = "*.rb"
		}
		baseDir := cleanOwnerDir(wt, projects, a.scopeDir, a.key.file)
		loadGlob := "**/" + ext
		if baseDir != "" && baseDir != "." {
			loadGlob = escapeInitGlob(baseDir) + "/**/" + ext
		}
		var b strings.Builder
		b.WriteString("[[dynamic]]\n")
		b.WriteString("file = " + tomlQuote(a.key.file) + "\n")
		if a.line > 0 {
			b.WriteString(fmt.Sprintf("lines = [%d]\n", a.line))
		}
		b.WriteString("loads = " + tomlStringArray([]string{loadGlob}) + "\n")
		b.WriteString("reason = " + tomlQuote("dynamic loader in "+a.key.file+" only loads modules matching "+loadGlob))
		return b.String()
	case "generated":
		owner := a.key.file
		escOwner := escapeInitGlob(owner)
		outGlob := "dist/**"
		srcGlob := "src/**"
		if owner != "." {
			outGlob = escOwner + "/dist/**"
			if wt.IsDir(owner + "/src") {
				srcGlob = escOwner + "/src/**"
			} else {
				srcGlob = escOwner + "/**"
			}
		} else if !wt.IsDir("src") {
			srcGlob = "**/*"
		}
		return fmt.Sprintf("[[generated]]\nowner = %s\noutputs = %s\nsources = %s",
			tomlQuote(owner), tomlStringArray([]string{outGlob}), tomlStringArray([]string{srcGlob}))
	case "rule":
		escFile := escapeInitGlob(a.key.file)
		target := realRuleTargetDir(projects, units, a.scopeDir, a.key.file)
		if target == "" {
			return fmt.Sprintf("[[rule]]\npaths = %s\naffects = \"all\"\nreason = %s",
				tomlStringArray([]string{escFile}),
				tomlQuote("unresolved import in "+a.key.file+" requires full verification"))
		}
		targetExpr := target
		if target != "." && strings.ContainsAny(target, `*?[]{}\`) {
			targetExpr = escapeInitGlob(target) + "/**"
		}
		return fmt.Sprintf("[[rule]]\npaths = %s\naffects = %s\nreason = %s",
			tomlStringArray([]string{escFile}),
			tomlStringArray([]string{targetExpr}),
			tomlQuote("scope unresolved imports in "+a.key.file+" to project "+target))
	}
	return ""
}

func renderInitTOML(
	doc DoctorReport,
	projects, testUnits int,
	excludes []string,
	nestedGlobal, rustRunner, lockLevel string,
	hotspots []InitHotspot,
) string {
	var b strings.Builder
	b.WriteString("# Generated by `bgraph init` — validated starter configuration.\n")
	if len(doc.Ecosystems) > 0 {
		names := make([]string, 0, len(doc.Ecosystems))
		for _, e := range doc.Ecosystems {
			names = append(names, fmt.Sprintf("%s (%d units)", e.Eco, e.TestUnits))
		}
		b.WriteString(fmt.Sprintf("# Detected: %s across %d project(s), %d total test unit(s).\n",
			strings.Join(names, ", "), projects, testUnits))
	} else {
		b.WriteString(fmt.Sprintf("# Detected: %d project(s), %d test unit(s).\n", projects, testUnits))
	}

	b.WriteString("\n[options]\n")
	b.WriteString(fmt.Sprintf("max_changed = %d\n", rules.DefaultMaxChanged))
	if nestedGlobal != "" {
		b.WriteString("nested_global_inputs = " + tomlQuote(nestedGlobal) + "\n")
	}
	if rustRunner != "" {
		b.WriteString("rust_runner = " + tomlQuote(rustRunner) + "\n")
	}

	if len(excludes) > 0 {
		b.WriteString("\n[index]\n")
		b.WriteString("exclude = " + tomlStringArray(excludes) + "\n")
		b.WriteString("reason = " + tomlQuote("generated build and coverage artifacts contain no test units") + "\n")
	}

	if lockLevel != "" {
		b.WriteString("\n[lockfile]\n")
		b.WriteString("level = " + tomlQuote(lockLevel) + "\n")
	}

	if len(hotspots) > 0 {
		b.WriteString("\n# Top unresolved widening hotspots (ranked by affected test-unit blast radius).\n")
		b.WriteString("# Review and uncomment declarations below after verifying each narrowing assertion:\n")
		for _, h := range hotspots {
			loc := h.File
			if h.Line > 0 {
				loc = fmt.Sprintf("%s:%d", h.File, h.Line)
			}
			b.WriteString(fmt.Sprintf("\n# %s [%s] — blast radius: %d test unit(s)\n", loc, h.Class, h.BlastUnits))
			for _, ln := range strings.Split(h.Snippet, "\n") {
				b.WriteString("# " + ln + "\n")
			}
		}
	}
	return b.String()
}

func tomlQuote(s string) string {
	return strconv.Quote(s)
}

func tomlStringArray(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}
