package agent

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/qxbao/bgraph"
)

// ToolImpactPreview is the pre-edit blast-radius simulator MCP tool name.
const ToolImpactPreview = "impact_preview"

// ImpactPreviewInput is the input of impact_preview.
type ImpactPreviewInput struct {
	Files         []string              `json:"files,omitempty" jsonschema:"repo-relative (or absolute) paths of the files you plan to edit, add or delete"`
	Status        string                `json:"status,omitempty" jsonschema:"hypothetical change status for files: M (modify, default), A (add) or D (delete)"`
	Changes       []bgraph.ImpactChange `json:"changes,omitempty" jsonschema:"optional per-file {path, status} list for mixed M/A/D simulations"`
	Rev           string                `json:"rev,omitempty" jsonschema:"commit or ref to simulate against; default: the working tree"`
	Order         string                `json:"order,omitempty" jsonschema:"test and command ordering: alpha (default) or fail_fast (prioritize 1-hop RTP_add before widened suites)"`
	Dynamic       *bool                 `json:"dynamic,omitempty" jsonschema:"narrow widened tests with recorded dependencies (true) or never (false); default: bgraph.toml [dynamic_layer]"`
	FullThreshold float64               `json:"full_threshold,omitempty" jsonschema:"ratio in [0, 1] above which selected/total units switches preview commands to scope=full (0 = off)"`
	NoRunnerArgs  bool                  `json:"no_runner_args,omitempty" jsonschema:"do not apply [runner_args] and [runner_env] from bgraph.toml"`
	Limit         int                   `json:"limit,omitempty" jsonschema:"cap for the preview tests list (default 200, max 5000); commands, widening and unresolved are never truncated by budget"`
	Compact       bool                  `json:"compact,omitempty" jsonschema:"omit per-test reasons/files arrays to save context tokens"`
	BudgetTokens  int                   `json:"budget_tokens,omitempty" jsonschema:"optional soft token budget: fairly trims only the preview tests list via waterFill while keeping scope, risk, widening, unresolved and commands complete"`
	TextOnly      bool                  `json:"text_only,omitempty" jsonschema:"omit duplicate structuredContent JSON on the MCP wire and return concise TextContent only"`
}

// ImpactPreviewOutput is the structured result of impact_preview.
type ImpactPreviewOutput struct {
	Scope           bgraph.Tier               `json:"scope" jsonschema:"none|graph|package|module|full; full means editing these files triggers the entire test suite"`
	Risk            bgraph.ImpactRisk         `json:"risk" jsonschema:"fail-closed blast-radius risk: UNKNOWN (full or unresolved>0), HIGH (module/widening or >=25% blast), MEDIUM, or LOW"`
	RiskReason      string                    `json:"risk_reason"`
	Order           string                    `json:"order,omitempty"`
	Rev             string                    `json:"rev,omitempty"`
	Changes         []bgraph.ImpactChange     `json:"changes"`
	SelectedTotal   int                       `json:"selected_total"`
	PreciseTotal    int                       `json:"precise_total"`
	WidenedTotal    int                       `json:"widened_total"`
	NarrowedTotal   int                       `json:"narrowed_total"`
	TotalUnits      int                       `json:"total_units"`
	BlastShare      float64                   `json:"blast_share" jsonschema:"selected_total / total_units in [0, 1] (1.0 when scope=full)"`
	Widening        []bgraph.Widening         `json:"widening" jsonschema:"widenings triggered by the simulated edit (e.g. tsconfig.json, Cargo.toml, go.mod, rules); always present"`
	WideningTotal   int                       `json:"widening_total"`
	Warnings        []bgraph.Widening         `json:"warnings" jsonschema:"always present"`
	WarningsTotal   int                       `json:"warnings_total"`
	Unresolved      []bgraph.UnresolvedImport `json:"unresolved" jsonschema:"unresolved/dynamic imports in scope of the target files; always present"`
	UnresolvedTotal int                       `json:"unresolved_total"`
	Hubs            []bgraph.ImpactHub        `json:"hubs" jsonschema:"top intermediate reverse-dependency bottleneck hubs channeling test fan-out"`
	Commands        []CommandLine             `json:"commands" jsonschema:"preview test commands that would run after this edit; never truncated"`
	Tests           []SelectedTest            `json:"tests"`
	Notes           []string                  `json:"notes"`
	Truncated       bool                      `json:"truncated"`
	Limit           int                       `json:"limit"`
	Compact         bool                      `json:"compact,omitempty"`
	BudgetTokens    int                       `json:"budget_tokens,omitempty"`
	textOnly        bool
}

func (in ImpactPreviewInput) wantsTextOnly() bool { return in.TextOnly }

// ImpactPreview simulates editing, adding or deleting files without touching disk, running the real fail-closed selector
// and dynamic layer to report true scope, fail-closed risk, widenings, bottleneck hubs and preview commands.
func (t *Tools) ImpactPreview(ctx context.Context, in ImpactPreviewInput) (ImpactPreviewOutput, error) {
	if math.IsNaN(in.FullThreshold) || in.FullThreshold < 0 || in.FullThreshold > 1 {
		return ImpactPreviewOutput{}, fmt.Errorf("full_threshold must be between 0 and 1 (got %v)", in.FullThreshold)
	}
	if _, ok := bgraph.NormalizeOrder(in.Order); !ok {
		return ImpactPreviewOutput{}, fmt.Errorf("invalid order %q (want alpha or fail_fast)", in.Order)
	}
	if len(in.Files) == 0 && len(in.Changes) == 0 {
		return ImpactPreviewOutput{}, fmt.Errorf("files must not be empty")
	}

	mode := bgraph.DynamicDefault
	if in.Dynamic != nil {
		mode = bgraph.DynamicOff
		if *in.Dynamic {
			mode = bgraph.DynamicOn
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	res, err := t.ix.ImpactPreview(ctx, bgraph.ImpactOptions{
		Files:   in.Files,
		Status:  in.Status,
		Changes: in.Changes,
		Rev:     in.Rev,
		Dynamic: mode,
		Order:   in.Order,
		CommandOptions: bgraph.CommandOptions{
			FullThreshold: in.FullThreshold,
			NoRunnerArgs:  in.NoRunnerArgs,
			Order:         in.Order,
		},
	})
	if err != nil {
		return ImpactPreviewOutput{}, err
	}

	limit := clampLimit(in.Limit)
	out := ImpactPreviewOutput{
		Scope:         res.Scope,
		Risk:          res.Risk,
		RiskReason:    res.RiskReason,
		Order:         res.Order,
		Rev:           res.Rev,
		Changes:       res.Changes,
		SelectedTotal: res.SelectedTotal,
		PreciseTotal:  res.PreciseTotal,
		WidenedTotal:  res.WidenedTotal,
		NarrowedTotal: res.NarrowedTotal,
		TotalUnits:    res.TotalUnits,
		BlastShare:    res.BlastShare,
		Hubs:          res.Hubs,
		Commands:      make([]CommandLine, 0, len(res.Commands)),
		Notes:         nonNil(res.Notes),
		Limit:         limit,
		Compact:       in.Compact,
		textOnly:      in.TextOnly,
	}
	if out.Changes == nil {
		out.Changes = []bgraph.ImpactChange{}
	}
	if out.Hubs == nil {
		out.Hubs = []bgraph.ImpactHub{}
	}
	for _, c := range res.Commands {
		sh := c.Shell
		if sh == "" {
			sh = bgraph.ShellLine(c)
		}
		out.Commands = append(out.Commands, CommandLine{Command: c, Shell: sh})
	}

	var t1, t2, t3, t4 bool
	cappedTests, t1 := waterFillSlice(res.Tests, selectedTestProjectBucket, limit)
	out.Tests = toSelectedTests(cappedTests, in.Compact)
	out.Widening, out.WideningTotal, t2 = capList(res.Widening, failClosedLimit(limit))
	out.Warnings, out.WarningsTotal, t3 = capList(res.Warnings, failClosedLimit(limit))
	out.Unresolved, out.UnresolvedTotal, t4 = capList(res.Unresolved, failClosedLimit(limit))
	out.Truncated = t1 || t2 || t3 || t4

	if in.BudgetTokens > 0 {
		fitImpactBudget(&out, res.Tests, in.Compact, in.BudgetTokens, in.TextOnly)
	}
	return out, nil
}

// Text formats the concise, fail-closed human/agent summary of ImpactPreviewOutput.
func (o ImpactPreviewOutput) Text() string {
	var b strings.Builder
	switch o.Scope {
	case bgraph.TierFull:
		b.WriteString("SCOPE: FULL - editing these files triggers the ENTIRE test suite (see widening below).\n")
	case bgraph.TierNone:
		b.WriteString("scope: none - no test would be affected.\n")
	default:
		fmt.Fprintf(&b, "scope: %s\n", o.Scope)
	}
	fmt.Fprintf(&b, "risk: %s (%s)\n", o.Risk, o.RiskReason)
	complete := !o.Truncated && o.UnresolvedTotal == 0 && o.Scope != bgraph.TierFull
	fmt.Fprintf(&b, "complete: %t\n", complete)
	if o.Rev != "" {
		fmt.Fprintf(&b, "rev: %s\n", o.Rev)
	}
	var sim []string
	for _, c := range o.Changes {
		sim = append(sim, c.Status+" "+c.Path)
	}
	fmt.Fprintf(&b, "simulated changes: %d (%s)\n", len(o.Changes), strings.Join(sim, ", "))
	fmt.Fprintf(&b, "blast radius: %d/%d test units (%.1f%%), widenings: %d, unresolved in scope: %d\n",
		o.SelectedTotal, o.TotalUnits, o.BlastShare*100, o.WideningTotal, o.UnresolvedTotal)
	for _, n := range o.Notes {
		fmt.Fprintf(&b, "note: %s\n", n)
	}
	writeWidenings(&b, "widening", o.Widening, o.WideningTotal, o.textOnly)
	writeWidenings(&b, "warnings", o.Warnings, o.WarningsTotal, o.textOnly)
	if len(o.Unresolved) > 0 {
		b.WriteString("\nunresolved imports in scope:\n")
		uCap := textLines
		if o.textOnly {
			uCap = len(o.Unresolved)
		}
		for i, u := range o.Unresolved {
			if i == uCap {
				fmt.Fprintf(&b, "  ... %d more (unresolved_total=%d)\n", len(o.Unresolved)-i, o.UnresolvedTotal)
				break
			}
			fmt.Fprintf(&b, "  %s:%d %q [%s] scope=%s %s\n", u.File, u.Line, u.Spec, u.Class, u.ScopeTier, u.ScopeDir)
		}
	}
	if len(o.Hubs) > 0 {
		b.WriteString("\ntop bottleneck hubs:\n")
		for _, h := range o.Hubs {
			fmt.Fprintf(&b, "  %s (%d affected tests through hub, %d direct dependents)\n", h.Path, h.TestsThrough, h.DirectDependents)
		}
	}
	if len(o.Commands) > 0 {
		b.WriteString("\npreview commands:\n")
		for _, c := range o.Commands {
			if c.Note != "" {
				fmt.Fprintf(&b, "# %s\n", c.Note)
			}
			b.WriteString(c.Shell + "\n")
		}
	}
	capLines := previewCap(o.Compact, o.textOnly, len(o.Tests))
	if len(o.Tests) > 0 {
		b.WriteString("\npreview selected tests:\n")
		for i, t := range o.Tests {
			if i == capLines {
				fmt.Fprintf(&b, "  ... %d more (selected_total=%d)\n", len(o.Tests)-i, o.SelectedTotal)
				break
			}
			fmt.Fprintf(&b, "  %s (%s)\n", t.Unit, t.Runner)
		}
	}
	if o.Truncated {
		if o.BudgetTokens > 0 {
			fmt.Fprintf(&b, "\nTRUNCATED: preview test list cut to fit budget_tokens=%d (selected_total=%d); scope, risk, widening, unresolved and commands are complete.\n", o.BudgetTokens, o.SelectedTotal)
		} else {
			fmt.Fprintf(&b, "\nTRUNCATED: preview lists cut at limit=%d; compare *_total counts.\n", o.Limit)
		}
	}
	switch {
	case o.Scope == bgraph.TierFull:
		b.WriteString("next: proceed carefully; after editing, run the full test suite (or inspect widening/unresolved_imports to narrow bgraph.toml).\n")
	case o.UnresolvedTotal > 0:
		b.WriteString("next: call unresolved_imports to inspect dynamic/unknown imports in scope, or edit and run test_commands.\n")
	case o.Scope == bgraph.TierNone:
		b.WriteString("next: safe to edit; no tests are affected.\n")
	default:
		b.WriteString("next: apply your edit, then call test_commands (with order=\"fail_fast\" for fastest failure feedback).\n")
	}
	return b.String()
}
