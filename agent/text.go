package agent

import (
	"fmt"
	"slices"
	"strings"

	"github.com/qxbao/bgraph"
)

// Text is the human-readable summary of the result.
func (o AffectedOutput) Text() string {
	var b strings.Builder
	switch o.Scope {
	case bgraph.TierFull:
		b.WriteString("SCOPE: FULL - run the ENTIRE test suite; the selection could not be narrowed (see widening below).\n")
	case bgraph.TierNone:
		b.WriteString("scope: none - no test is affected.\n")
	default:
		fmt.Fprintf(&b, "scope: %s\n", o.Scope)
	}
	if o.Base != "" {
		fmt.Fprintf(&b, "base: %s\n", o.Base)
	}
	if o.Risk != "" {
		fmt.Fprintf(&b, "risk: %s\n", o.Risk)
	}
	complete := !o.Truncated && o.WideningTotal == 0 && o.Scope != bgraph.TierFull
	fmt.Fprintf(&b, "complete: %t\n", complete)
	fmt.Fprintf(&b, "changed files: %d, selected tests: %d, widenings: %d, warnings: %d\n", o.ChangedTotal, o.TestsTotal, o.WideningTotal, o.WarningsTotal)
	for _, n := range o.Notes {
		fmt.Fprintf(&b, "note: %s\n", n)
	}
	writeWidenings(&b, "widening", o.Widening, o.WideningTotal, o.textOnly)
	writeWidenings(&b, "warnings", o.Warnings, o.WarningsTotal, o.textOnly)
	capLines := previewCap(o.Compact, o.textOnly, len(o.Tests))
	if len(o.Tests) > 0 {
		b.WriteString("\nselected tests:\n")
		for i, t := range o.Tests {
			if i == capLines {
				fmt.Fprintf(&b, "  ... %d more in the structured result (tests_total=%d)\n", len(o.Tests)-i, o.TestsTotal)
				break
			}
			fmt.Fprintf(&b, "  %s (%s)\n", t.Unit, t.Runner)
		}
	}
	if o.Compact {
		if o.NarrowedTotal > 0 {
			fmt.Fprintf(&b, "\nnarrowed by dynamic records: %d\n", o.NarrowedTotal)
		}
		if o.CachedPassedTotal > 0 {
			fmt.Fprintf(&b, "\ncached passing results elided: %d\n", o.CachedPassedTotal)
		}
	} else {
		writeNarrowed(&b, o.Narrowed, o.NarrowedTotal, o.textOnly)
		writeCachedPassed(&b, o.CachedPassed, o.CachedPassedTotal, o.textOnly)
	}
	if o.Truncated {
		if o.BudgetTokens > 0 {
			fmt.Fprintf(&b, "\nTRUNCATED: non-fail-closed lists were cut to fit budget_tokens=%d; compare the *_total counts (scope, risk, widening and warnings are complete).\n", o.BudgetTokens)
		} else {
			fmt.Fprintf(&b, "\nTRUNCATED: some lists were cut at limit=%d; compare the *_total counts. Raise `limit` to see more.\n", o.Limit)
		}
	}
	switch o.Scope {
	case bgraph.TierFull:
		b.WriteString("next: run the repository's full test suite.\n")
	case bgraph.TierNone:
		b.WriteString("next: no tests need to run.\n")
	default:
		b.WriteString("next: call test_commands (commands are never truncated) to execute the affected tests.\n")
	}
	return b.String()
}

// Text is the human-readable summary of the result.
func (o DependentsOutput) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "queried: %s\ndependents: %d, tests: %d, unresolved imports in scope: %d\n", strings.Join(o.Files, ", "), o.DependentsTotal, o.TestsTotal, o.UnresolvedTotal)
	if o.Risk != "" {
		fmt.Fprintf(&b, "risk: %s\n", o.Risk)
	}
	fmt.Fprintf(&b, "complete: %t\n", !o.Truncated && o.UnresolvedTotal == 0 && len(o.Missing) == 0)
	for _, n := range o.Notes {
		fmt.Fprintf(&b, "note: %s\n", n)
	}
	if len(o.Missing) > 0 {
		fmt.Fprintf(&b, "not in the graph (may still be used outside it): %s\n", strings.Join(o.Missing, ", "))
	}
	if len(o.Unresolved) > 0 {
		b.WriteString("\nunresolved imports that MAY also depend on the queried files:\n")
		uCap := textLines
		if o.textOnly {
			uCap = len(o.Unresolved)
		}
		for i, u := range o.Unresolved {
			if i == uCap {
				fmt.Fprintf(&b, "  ... %d more in the structured result (unresolved_total=%d)\n", len(o.Unresolved)-i, o.UnresolvedTotal)
				break
			}
			fmt.Fprintf(&b, "  %s:%d %q [%s] scope=%s %s\n", u.File, u.Line, u.Spec, u.Class, u.ScopeTier, u.ScopeDir)
		}
	}
	capLines := previewCap(o.Compact, o.textOnly, len(o.Dependents))
	if len(o.Dependents) > 0 {
		b.WriteString("\ndependents (tests first):\n")
		for i, d := range o.Dependents {
			if i == capLines {
				fmt.Fprintf(&b, "  ... %d more in the structured result (dependents_total=%d)\n", len(o.Dependents)-i, o.DependentsTotal)
				break
			}
			kind := "file"
			if d.Test {
				kind = "test"
			}
			fmt.Fprintf(&b, "  [%s] %s\n", kind, d.File)
		}
	}
	if o.Truncated {
		if o.BudgetTokens > 0 {
			fmt.Fprintf(&b, "\nTRUNCATED: lists cut to fit budget_tokens=%d; compare the *_total counts (unresolved and missing are complete).\n", o.BudgetTokens)
		} else {
			fmt.Fprintf(&b, "\nTRUNCATED: some lists were cut at limit=%d; compare the *_total counts.\n", o.Limit)
		}
	}
	if len(o.Missing) > 0 {
		b.WriteString("next: call impact_preview on non-graph files (manifests, configs, lockfiles, rules) to simulate widenings.\n")
	} else if o.UnresolvedTotal > 0 {
		b.WriteString("next: call unresolved_imports to inspect dynamic/unknown imports in scope, or impact_preview before editing.\n")
	} else {
		b.WriteString("next: edit target files, then call test_commands.\n")
	}
	return b.String()
}

// Text is the human-readable summary of the result.
func (o ExplainOutput) Text() string {
	var b strings.Builder
	if o.Scope == bgraph.TierFull {
		b.WriteString("SCOPE: FULL - run the ENTIRE test suite (see widening below).\n")
	} else {
		fmt.Fprintf(&b, "scope: %s\n", o.Scope)
	}
	for _, n := range o.Notes {
		fmt.Fprintf(&b, "note: %s\n", n)
	}
	for _, l := range o.Lines {
		b.WriteString(l + "\n")
	}
	writeWidenings(&b, "widening", o.Widening, o.WideningTotal, o.textOnly)
	writeWidenings(&b, "warnings", o.Warnings, o.WarningsTotal, o.textOnly)
	writeNarrowed(&b, o.Narrowed, o.NarrowedTotal, o.textOnly)
	writeCachedPassed(&b, o.CachedPassed, o.CachedPassedTotal, o.textOnly)
	if o.Truncated {
		fmt.Fprintf(&b, "\nTRUNCATED at limit=%d; compare the *_total counts.\n", o.Limit)
	}
	return b.String()
}

// Text is the human-readable summary of unresolved_imports.
func (o UnresolvedOutput) Text() string {
	var b strings.Builder
	if o.Rev != "" {
		fmt.Fprintf(&b, "rev: %s\n", o.Rev)
	}
	fmt.Fprintf(&b, "unresolved imports: %d", o.UnresolvedTotal)
	if len(o.ByClass) > 0 {
		var parts []string
		for _, k := range []string{"unknown", "dynamic", "ambiguous", "uncertain_scan"} {
			if n := o.ByClass[k]; n > 0 {
				parts = append(parts, fmt.Sprintf("%s=%d", k, n))
			}
		}
		if len(parts) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
		}
	}
	b.WriteByte('\n')
	for _, n := range o.Notes {
		fmt.Fprintf(&b, "note: %s\n", n)
	}
	uCap := textLines
	if o.textOnly {
		uCap = len(o.Unresolved)
	}
	for i, u := range o.Unresolved {
		if i == uCap {
			fmt.Fprintf(&b, "  ... %d more in the structured result (unresolved_total=%d)\n", len(o.Unresolved)-i, o.UnresolvedTotal)
			break
		}
		scope := u.ScopeDir
		if scope == "" {
			scope = "(repo)"
		}
		fmt.Fprintf(&b, "  %s:%d %q [%s] widens to %s %s\n", u.File, u.Line, u.Spec, u.Class, u.ScopeTier, scope)
		if u.Detail != "" {
			fmt.Fprintf(&b, "    %s\n", u.Detail)
		}
		if u.Suggest != "" {
			fmt.Fprintf(&b, "    bgraph.toml suggestion:\n      %s\n", strings.ReplaceAll(u.Suggest, "\n", "\n      "))
		}
	}
	if o.Truncated {
		fmt.Fprintf(&b, "\nTRUNCATED: cut at limit=%d (unresolved_total=%d). Raise `limit` or narrow with `path_prefix` / `class`.\n", o.Limit, o.UnresolvedTotal)
	}
	return b.String()
}

// Text is the human-readable summary of repo_status.
func (o RepoStatusOutput) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "root: %s\n", o.Root)
	if o.Unborn {
		b.WriteString("head: (unborn)\n")
	} else if o.Head != "" {
		fmt.Fprintf(&b, "head: %s\n", o.Head)
	}
	if o.DefaultBase != "" {
		fmt.Fprintf(&b, "default_base: %s\n", o.DefaultBase)
	}
	switch {
	case !o.Config.Present:
		b.WriteString("bgraph.toml: absent\n")
	case !o.Config.Valid:
		fmt.Fprintf(&b, "bgraph.toml: INVALID (%s) - %s\n", o.Config.Source, o.Config.Error)
	default:
		fmt.Fprintf(&b, "bgraph.toml: valid (%s, rules=%d, configs=%d, dynamics=%d, generated=%d)\n",
			o.Config.Source, o.Config.Rules, o.Config.Configs, o.Config.Dynamics, o.Config.Generated)
	}
	fmt.Fprintf(&b, "index: %d files, %d test units, %d edges, %d unresolved (%dms)\n",
		o.Stats.Files, o.Stats.Units, o.Stats.Edges, o.Stats.Unresolved, o.Stats.ElapsedMs)
	if len(o.Ecosystems) > 0 {
		b.WriteString("\necosystems:\n")
		for _, e := range o.Ecosystems {
			runners := "-"
			if len(e.Runners) > 0 {
				runners = strings.Join(slices.Clone(e.Runners), ",")
			}
			fmt.Fprintf(&b, "  %s: %d projects, %d test units [%s], %d edges, %d unresolved\n",
				e.Eco, e.Projects, e.TestUnits, runners, e.Edges, e.Unresolved)
		}
	}
	if len(o.Dynamic) > 0 {
		b.WriteString("\ndynamic layer:\n")
		for _, d := range o.Dynamic {
			usable := fmt.Sprint(d.Usable)
			if d.UsableUnknown {
				usable = "?" // not evaluated against HEAD (see environment): not "0 usable"
			}
			fmt.Fprintf(&b, "  %s: enabled=%t, records=%d, usable=%s/%d test units\n",
				d.Eco, d.Enabled, d.Records, usable, d.TestUnits)
			if d.EnvError != "" {
				fmt.Fprintf(&b, "    environment: %s\n", d.EnvError)
			}
		}
	}
	for _, w := range o.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	return b.String()
}

func previewCap(compact, textOnly bool, n int) int {
	if textOnly {
		return n
	}
	if compact {
		return compactTextLines
	}
	return textLines
}

func writeNarrowed(b *strings.Builder, ns []bgraph.NarrowedTest, total int, textOnly bool) {
	if len(ns) == 0 {
		return
	}
	fmt.Fprintf(b, "\nnarrowed by dynamic records: %d (widened tests whose recorded run loaded none of the changed files)\n", total)
	capN := textLines
	if textOnly {
		capN = len(ns)
	}
	for i, n := range ns {
		if i == capN {
			fmt.Fprintf(b, "  ... %d more in the structured result (narrowed_total=%d)\n", len(ns)-i, total)
			break
		}
		fmt.Fprintf(b, "  %s\n", n.Unit)
	}
}

func writeCachedPassed(b *strings.Builder, cs []bgraph.CachedTest, total int, textOnly bool) {
	if len(cs) == 0 {
		return
	}
	fmt.Fprintf(b, "\nelided by result cache: %d (precise tests with verified passing traces)\n", total)
	capN := textLines
	if textOnly {
		capN = len(cs)
	}
	for i, c := range cs {
		if i == capN {
			fmt.Fprintf(b, "  ... %d more in the structured result (cached_passed_total=%d)\n", len(cs)-i, total)
			break
		}
		fmt.Fprintf(b, "  %s\n", c.Unit)
	}
}

func writeWidenings(b *strings.Builder, title string, ws []bgraph.Widening, total int, textOnly bool) {
	if len(ws) == 0 {
		return
	}
	fmt.Fprintf(b, "\n%s:\n", title)
	capN := textLines
	if textOnly {
		capN = len(ws)
	}
	for i, w := range ws {
		if i == capN {
			fmt.Fprintf(b, "  ... %d more in the structured result (total=%d)\n", len(ws)-i, total)
			break
		}
		fmt.Fprintf(b, "  - %s  %s  scope=%s %s\n", w.Reason, w.Path, w.Tier, w.Scope)
		if w.Detail != "" {
			fmt.Fprintf(b, "      %s\n", w.Detail)
		}
	}
}

// Text is the human-readable summary of the result: the scope, then one shell line per command.
func (o TestCommandsOutput) Text() string {
	var b strings.Builder
	switch o.Scope {
	case bgraph.TierFull:
		b.WriteString("SCOPE: FULL - run the ENTIRE test suite; no narrower command can be proven safe (see the notes and widening below).\n")
	case bgraph.TierNone:
		b.WriteString("scope: none - no test is affected: nothing to run.\n")
	default:
		fmt.Fprintf(&b, "scope: %s\n", o.Scope)
	}
	if o.Base != "" {
		fmt.Fprintf(&b, "base: %s\n", o.Base)
	}
	fmt.Fprintf(&b, "complete: %t\n", o.Scope != bgraph.TierFull && !o.Truncated)
	fmt.Fprintf(&b, "changed files: %d, selected tests: %d, commands: %d\n", o.ChangedTotal, o.TestsTotal, len(o.Commands))
	for _, n := range o.Notes {
		fmt.Fprintf(&b, "note: %s\n", n)
	}
	if len(o.Commands) > 0 {
		b.WriteString("\nrun every command, from the repository root:\n")
		for _, c := range o.Commands {
			if c.Note != "" {
				fmt.Fprintf(&b, "# %s\n", c.Note)
			}
			b.WriteString(c.Shell + "\n")
		}
	}
	writeWidenings(&b, "widening", o.Widening, o.WideningTotal, o.textOnly)
	writeWidenings(&b, "warnings", o.Warnings, o.WarningsTotal, o.textOnly)
	if o.Truncated {
		fmt.Fprintf(&b, "\nTRUNCATED: the widening or warnings list was cut at limit=%d; compare the *_total counts. The commands are complete.\n", o.Limit)
	}
	switch o.Scope {
	case bgraph.TierFull:
		b.WriteString("next: run the repository's full test suite.\n")
	case bgraph.TierNone:
		b.WriteString("next: no tests need to run.\n")
	default:
		b.WriteString("next: run every command above from the repository root.\n")
	}
	return b.String()
}
