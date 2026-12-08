package elixirdyn

import (
	"fmt"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/classify"
	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

// Kind classifies how the Elixir dynamic layer treats a changed file.
type Kind byte

const (
	// KindLines: a modified Elixir source file whose changes all lie strictly inside def/defp bodies
	// (validated by BodyGuard and Code.string_to_quoted/2 ParseCheck).
	KindLines Kind = 'L'
	// KindFile: a modified Elixir test file (no body guard: the unit itself and any test that loaded it are kept;
	// unaffected widened units whose records omit it can be narrowed).
	KindFile Kind = 'F'
	// KindDoc: an unreferenced documentation file with no role.
	KindDoc Kind = 'D'
)

// Changed is one changed file as the Elixir dynamic layer treats it.
type Changed struct {
	Path    string
	Kind    Kind
	Members []Span // KindLines: changed def/defp spans at base
	Shift   bool   // KindLines: some diff hunk changes line count
	First   int    // KindLines: first base line (1-based) whose number may move
	Note    string // KindFile: note
}

// PlainEdge reports whether e is a plain Elixir code edge that BEAM :cover and :code.all_loaded/0 observe
// (used with Graph.WalkTainted so any unit reached through a resource, template, rule, or contract edge is kept fail-closed).
func PlainEdge(e model.Edge) bool {
	switch e.Kind {
	case model.EdgeImport:
		return true
	case model.EdgeImplicit:
		return e.Spec == "test_helper.exs" || e.Spec == "test/support"
	}
	return false
}

// Narrowable reports whether the Elixir dynamic layer handles selected unit t.
func Narrowable(t model.SelectedTest, unitEco string) bool {
	return unitEco == Eco && !t.Whole && !elixir.IsWholeUnitID(t.Unit)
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

// Guard returns "" when the Elixir dynamic layer may narrow sel at all, otherwise the refusal reason,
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
			return nil, fmt.Sprintf("widening %s on %s (Elixir manifest, lockfile, configuration or rule)", w.Reason, w.Path)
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
			why = fmt.Sprintf("status %c (only modifications of existing files are observable: an addition can shadow a module, a deletion or rename changes loading)", c.Status)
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
			why = "claimed as a manifest, configuration, lockfile, template, priv asset or Erlang build input"
		case elixir.DynamicSource(c.Path):
			switch {
			case c.BaseRole == model.RoleTest && c.HeadRole == model.RoleTest:
				out = append(out, Changed{Path: c.Path, Kind: KindFile, Note: "test file"})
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
			why = "not an Elixir source file (.ex/.exs) nor an unreferenced documentation file"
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

// Params is everything Narrow needs besides the selection.
type Params struct {
	// Env returns the environment fingerprint for selected unit t at the base, or why there is none.
	Env     func(t model.SelectedTest) (string, string)
	Records []dynamic.Record
	Base    tree.Tree
	UnitEco map[string]string
	Changed []Changed
	// Tainted lists units reached from a changed file through a non-plain static edge (resource, template, rule, contract).
	Tainted map[string]bool
}

// Narrow applies the Elixir dynamic layer to sel: a narrowable ExUnit test file with a usable complete passing
// record is moved from Tests to Narrowed when it is not tainted and none of the changed files affected its
// recorded dependencies. Every other selected unit stays in Tests with a Dynamic explanation.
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
		case changedPaths[t.Unit]:
			keep = "the test file itself changed"
		case p.Tainted[t.Unit]:
			keep = "reached through a non-code dependency (resource, template, rule or contract) that BEAM coverage cannot judge"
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
			t.Dynamic = "kept by the Elixir dynamic layer: " + keep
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
				return fmt.Sprintf("loaded %s without :cover line coverage (cannot judge changed functions)", c.Path)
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
