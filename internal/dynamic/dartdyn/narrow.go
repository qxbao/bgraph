package dartdyn

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/classify"
	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

// Kind is how the Dart dynamic layer treats a changed file (docs/dynamic-layer.md §14.2).
type Kind byte

const (
	// KindLines: a modified Dart source file whose changes all lie strictly inside judgeable function/method bodies
	// (validated by BodyGuard and CompileCheck).
	KindLines Kind = 'L'
	// KindFile: a modified Dart test file (no body guard: the unit itself and any test that loaded it are kept;
	// unaffected widened units whose records omit it can be narrowed).
	KindFile Kind = 'F'
	// KindDoc: an unreferenced documentation file with no role.
	KindDoc Kind = 'D'
)

// Changed is one changed file as the Dart dynamic layer treats it.
type Changed struct {
	Path    string
	Kind    Kind
	Members []Span // KindLines: changed functions/methods (base spans)
	Shift   bool   // KindLines: some diff hunk changes line count (or is approximate)
	First   int    // KindLines: first base line (1-based) whose number may move
	Note    string // KindFile: note
}

// IsIntegrationTest reports whether unit t is a Flutter integration_test/ file (requires a device/emulator).
func IsIntegrationTest(t model.SelectedTest) bool {
	rel := relToProject(t.Project, t.Unit)
	return strings.HasPrefix(rel, "integration_test/")
}

// Narrowable reports whether the Dart dynamic layer handles selected unit t.
func Narrowable(t model.SelectedTest, unitEco string) bool {
	return unitEco == Eco && !t.Whole && !dart.IsWholeUnitID(t.Unit) && !IsIntegrationTest(t)
}

func isHookOrTestConfig(p string) bool {
	base := path.Base(p)
	if base == "flutter_test_config.dart" {
		return true
	}
	return p == "hook/build.dart" || p == "hook/link.dart" ||
		strings.HasSuffix(p, "/hook/build.dart") || strings.HasSuffix(p, "/hook/link.dart")
}

// underTestDir reports whether repo-relative p lies in a test/ directory (of the root package or of a nested one).
func underTestDir(p string) bool {
	return strings.HasPrefix(p, "test/") || strings.Contains(p, "/test/")
}

func docFile(c dynamic.Change) bool {
	return (classify.Doc(c.Path) || classify.Harmless(c.Path)) && !c.Referenced && !c.OtherRole && !c.Rule && !c.Declared &&
		!c.Global && !c.Claimed && c.BaseRole == "" && c.HeadRole == ""
}

func roleName(r model.Role) string {
	if r == "" {
		return "none"
	}
	return string(r)
}

// Guard returns "" when the Dart dynamic layer may narrow sel at all (docs/dynamic-layer.md §14.2), otherwise the reason,
// along with the classification of each changed file.
func Guard(sel model.Selection, changes []dynamic.Change, base, head tree.Tree) ([]Changed, string) {
	if sel.Scope == model.TierFull {
		return nil, "the selection is full (never narrowed)"
	}
	for _, w := range sel.Widening {
		switch {
		case w.Tier == model.TierFull || w.Reason == model.ReasonGlobalInput:
			return nil, fmt.Sprintf("widening %s on %s is global or full", w.Reason, w.Path)
		case w.Eco == Eco && (w.Reason == model.ReasonManifestChanged || w.Reason == model.ReasonLockChanged ||
			w.Reason == model.ReasonTestConfig || w.Reason == model.ReasonConfigIsCode || w.Reason == model.ReasonUserRule):
			return nil, fmt.Sprintf("widening %s on %s (Dart manifest, lockfile, configuration or rule)", w.Reason, w.Path)
		}
	}
	if len(changes) == 0 || len(changes) != len(sel.Changed) {
		return nil, "the change set is not classified"
	}
	if base == nil || head == nil {
		return nil, "no base or head tree"
	}
	var out []Changed
	for _, c := range changes {
		var why string
		switch {
		case c.Status != 'M':
			why = fmt.Sprintf("status %c (only modifications of existing files are observable: an addition can shadow a file, a deletion or rename changes loading)", c.Status)
		case c.OldMode != c.NewMode:
			why = fmt.Sprintf("mode changed %s -> %s", c.OldMode, c.NewMode)
		case c.NewMode != "100644" && c.NewMode != "100755":
			why = "mode " + c.NewMode + " is not a regular file"
		case c.Linked:
			why = "read through a symbolic link (the recorded path may be the link's)"
		case c.Global:
			why = "global input"
		case c.Declared:
			why = "named by a bgraph.toml [[config]] or [[dynamic]] declaration"
		case c.Rule:
			why = "named by a bgraph.toml [[rule]] (its targets are not narrowed)"
		case c.Claimed:
			why = "claimed as a manifest, configuration, lockfile or build input"
		case dart.DynamicSource(c.Path):
			switch {
			case dart.IsGeneratedName(c.Path):
				why = "generated Dart file"
			case isHookOrTestConfig(c.Path):
				why = "native-assets hook or flutter_test_config.dart (applies to every test)"
			case c.BaseRole == model.RoleTest && c.HeadRole == model.RoleTest:
				out = append(out, Changed{Path: c.Path, Kind: KindFile, Note: "test file"})
			case !c.Referenced && underTestDir(c.Path):
				// Analyzer and code-generator tests read .dart fixtures as text: such a file is never executed, so no
				// record can show that a test depends on it.
				why = "Dart file under test/ that no file imports (tests may read it as data)"
			case c.BaseRole == model.RoleSource && c.HeadRole == model.RoleSource:
				b, err1 := base.Read(c.Path)
				h, err2 := head.Read(c.Path)
				if err1 != nil || err2 != nil {
					why = "cannot read both versions"
					break
				}
				spans, shift, first, bw := BodyGuard(c.Path, b, h)
				if bw != "" {
					why = bw
					break
				}
				out = append(out, Changed{Path: c.Path, Kind: KindLines, Members: spans, Shift: shift, First: first})
			default:
				why = fmt.Sprintf("role %s/%s at base/head is not source or test", roleName(c.BaseRole), roleName(c.HeadRole))
			}
		case docFile(c):
			out = append(out, Changed{Path: c.Path, Kind: KindDoc})
		default:
			why = "not a Dart source file (.dart) nor an unreferenced documentation file (assets, fixtures, native sources and configs refuse)"
		}
		if why != "" {
			if !strings.HasPrefix(why, c.Path) {
				why = c.Path + ": " + why
			}
			return nil, why
		}
	}
	return out, ""
}

// PlainEdge reports whether a static graph edge is one that Dart VM / Flutter line coverage records judge:
// a direct Dart import/export/part directive, or the structural export-namespace edge. Every other edge
// (fixture_data, pattern/glob, Flutter assets/host inputs, native assets hooks, runner deps, or edges from
// another ecosystem) means a test may observe a changed file as data or outside VM coverage, so the unit is
// tainted and kept.
func PlainEdge(e model.Edge) bool {
	isDartNode := func(n string) bool {
		return dart.DynamicSource(n) || strings.HasPrefix(n, "<dart-exports:")
	}
	switch e.Kind {
	case model.EdgeImport, model.EdgeReExport, model.EdgeInclude:
		return isDartNode(e.From) && isDartNode(e.To)
	case model.EdgeImplicit:
		return e.Spec == "Dart export directives"
	}
	return false
}

// Params is everything Narrow needs besides the selection.
type Params struct {
	// Env returns the environment fingerprint for selected unit t at the base, or why there is none.
	Env     func(t model.SelectedTest) (string, string)
	Records []dynamic.Record
	Base    tree.Tree
	UnitEco map[string]string
	Changed []Changed
	// Tainted: units the static graph reaches from a changed file through an edge PlainEdge rejects (always kept).
	Tainted map[string]bool
}

// Narrow applies the Dart dynamic layer to sel (docs/dynamic-layer.md §14): a narrowable Dart/Flutter test file with a
// usable complete passing record is moved from Tests to Narrowed when none of the changed files was executed (or loaded for
// KindFile) by the recorded run. Every other selected unit stays in Tests with a Dynamic explanation.
func Narrow(sel model.Selection, p Params) model.Selection {
	hasCandidate := slices.ContainsFunc(sel.Tests, func(t model.SelectedTest) bool { return Narrowable(t, p.UnitEco[t.Unit]) })
	if !hasCandidate {
		return sel
	}
	changedPaths := map[string]bool{}
	for _, c := range p.Changed {
		changedPaths[c.Path] = true
	}
	always := dynamic.AlwaysRun(sel)
	baseOID := func(f string) string {
		if p.Base == nil || !p.Base.Has(f) {
			return ""
		}
		return p.Base.Key(f)
	}

	out := sel
	out.Tests = nil
	out.Narrowed = slices.Clone(sel.Narrowed)
	for _, t := range sel.Tests {
		if !Narrowable(t, p.UnitEco[t.Unit]) {
			out.Tests = append(out.Tests, t)
			continue
		}
		keep := ""
		files := t.Files
		if len(files) == 0 {
			files = []string{t.Unit}
		}
		var rec dynamic.Record
		switch {
		case dynamic.AlwaysRunUnit(always, t.Unit):
			keep = "always run (previously failed or new)"
		case p.Tainted[t.Unit]:
			keep = "static graph reaches it through a non-import edge (fixture data, pattern or build input)"
		case changedPaths[t.Unit]:
			keep = "the test file itself changed"
		default:
			env, envWhy := p.Env(t)
			if env == "" {
				if envWhy == "" {
					envWhy = "no environment fingerprint"
				}
				keep = envWhy
				break
			}
			var ok bool
			var others int
			rec, ok, others = dynamic.Pick(p.Records, Eco, t.Unit, env)
			switch {
			case !ok && others > 0:
				keep = fmt.Sprintf("no record for the current environment (%d for other environments)", others)
			case !ok:
				keep = "no record"
			default:
				dp := dynamic.Params{Eco: Eco, Collector: CollectorID, Env: env, BaseOID: baseOID}
				if why := dynamic.Usable(rec, files, dp); why != "" {
					keep = "record not usable: " + why
				} else {
					keep = keepReason(rec, p.Changed)
				}
			}
		}
		if keep != "" {
			t.Dynamic = "kept by the Dart dynamic layer: " + keep
			out.Tests = append(out.Tests, t)
			continue
		}
		out.Narrowed = append(out.Narrowed, model.NarrowedTest{
			Unit:     t.Unit,
			Recorded: rec.Recorded,
			Commit:   rec.Commit,
			Reason: fmt.Sprintf("record by %s: none of the %d changed files affected any of its %d recorded dependencies",
				rec.Collector, len(p.Changed), len(rec.Deps)),
		})
	}
	if len(out.Tests) == 0 && out.Scope != model.TierFull {
		out.Scope = model.TierNone
	}
	if out.IndexStats != nil {
		st := make(map[string]int, len(out.IndexStats)+1)
		for k, v := range out.IndexStats {
			st[k] = v
		}
		st["narrowed"] = len(out.Narrowed)
		out.IndexStats = st
	}
	return out
}

// keepReason reports why a usable record requires keeping its test unit, or "" when the change cannot affect it.
func keepReason(rec dynamic.Record, changed []Changed) string {
	for _, c := range changed {
		if _, loaded := rec.Deps[c.Path]; !loaded {
			continue
		}
		switch c.Kind {
		case KindDoc:
			return "depends on the changed file " + c.Path
		case KindFile:
			return fmt.Sprintf("loaded the changed file %s (%s)", c.Path, c.Note)
		case KindLines:
			if len(c.Members) == 0 && !c.Shift {
				continue // same-line comment/whitespace edit only
			}
			tbl, ok := rec.LineCov[c.Path]
			if !ok {
				return fmt.Sprintf("loaded %s without line coverage (cannot judge changed functions)", c.Path)
			}
			exec, unexec, valid := ParseLineCov(tbl)
			if !valid {
				return fmt.Sprintf("line coverage of %s is malformed", c.Path)
			}
			for _, s := range c.Members {
				if anyLineIn(exec, s.From, s.To) {
					return fmt.Sprintf("executed the changed %s (%s:%d)", s.What, c.Path, s.From)
				}
				if !anyLineIn(unexec, s.From, s.To) {
					return fmt.Sprintf("no instrumented line in the changed %s (%s:%d-%d)", s.What, c.Path, s.From, s.To)
				}
			}
			if c.Shift && anyLineAtOrAfter(exec, c.First) {
				return fmt.Sprintf("executed lines in %s at or below the first moved line %d: the change shifts line numbers", c.Path, c.First)
			}
		}
	}
	return ""
}
