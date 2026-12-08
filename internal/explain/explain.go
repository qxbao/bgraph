// Package explain answers "why was this test selected / where does this file lead" from a Selection; shared by the CLI and the MCP server.
package explain

import (
	"fmt"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/model"
)

func short(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}

// Lines explains target (a test unit or a file) against sel, one line per element (no trailing newlines).
func Lines(sel model.Selection, target string) []string {
	target = strings.TrimPrefix(strings.ReplaceAll(target, "\\", "/"), "./")
	if sel.Scope == model.TierFull {
		return linesFull(sel, target)
	}
	var out []string
	found := false
	for _, t := range sel.Tests {
		if t.Unit == target || slices.Contains(t.Files, target) {
			found = true
			out = append(out, fmt.Sprintf("test %s is selected because:", t.Unit))
			for _, r := range t.Reasons {
				out = append(out, fmt.Sprintf("  - %s", r))
			}
			if t.Dynamic != "" {
				out = append(out, "  "+t.Dynamic)
			} else if t.Widened {
				for _, w := range sel.Warnings {
					if w.Reason == model.ReasonDynamicSkipped {
						out = append(out, "  the dynamic layer did not narrow this selection: "+w.Detail)
					}
				}
			}
		}
	}
	for _, n := range sel.Narrowed {
		if n.Unit == target {
			found = true
			line := "  - " + n.Reason
			if !n.Recorded.IsZero() {
				line += " (recorded " + n.Recorded.UTC().Format("2006-01-02 15:04 MST")
				if n.Commit != "" {
					line += " at " + short(n.Commit)
				}
				line += ")"
			}
			out = append(out, fmt.Sprintf("test %s was selected but removed by the dynamic layer:", n.Unit), line)
		}
	}
	for _, c := range sel.CachedPassed {
		if c.Unit == target {
			found = true
			line := "  - " + c.Reason
			if c.Fingerprint != "" || !c.Recorded.IsZero() {
				line += " ("
				if c.Fingerprint != "" {
					line += "fingerprint " + short(c.Fingerprint)
				}
				if !c.Recorded.IsZero() {
					if c.Fingerprint != "" {
						line += ", "
					}
					line += "recorded " + c.Recorded.UTC().Format("2006-01-02 15:04 MST")
				}
				line += ")"
			}
			out = append(out, fmt.Sprintf("test %s was elided by the result cache (verified passing trace):", c.Unit), line)
		}
	}
	if found {
		return out
	}
	n := 0
	for _, t := range sel.Tests {
		for _, r := range t.Reasons {
			if strings.Contains(r, target) {
				if n == 0 {
					out = append(out, fmt.Sprintf("file %s appears in the reasons of:", target))
				}
				n++
				out = append(out, fmt.Sprintf("  %s: %s", t.Unit, r))
				break
			}
		}
	}
	if slices.Contains(sel.NoopFiles, target) {
		line := fmt.Sprintf("%s is a changed file skipped as a semantic no-op (comments/formatting only)", target)
		out = append(out, line)
	} else if slices.Contains(sel.Changed, target) {
		line := fmt.Sprintf("%s is a changed file", target)
		if n == 0 {
			line += " but no test was selected because of it"
		}
		out = append(out, line)
	} else if n == 0 {
		out = append(out, fmt.Sprintf("no selected test is related to %s", target))
	}
	return out
}

func linesFull(sel model.Selection, target string) []string {
	out := []string{"scope is full: the entire test suite runs (individual test units are not listed)"}
	if slices.Contains(sel.NoopFiles, target) {
		out = append(out, fmt.Sprintf("%s is a changed file skipped as a semantic no-op (comments/formatting only)", target))
	} else if slices.Contains(sel.Changed, target) {
		out = append(out, fmt.Sprintf("%s is a changed file", target))
	}
	ws := make([]model.Widening, 0, len(sel.Widening))
	for _, w := range sel.Widening {
		if w.Tier == model.TierFull {
			ws = append(ws, w)
		}
	}
	if len(ws) == 0 {
		ws = sel.Widening
	}
	if len(ws) > 0 {
		out = append(out, "widened to full because:")
		for _, w := range ws {
			line := "  - " + w.Reason
			if w.Path != "" {
				line += "  " + w.Path
			}
			if w.Detail != "" {
				line += ": " + w.Detail
			}
			out = append(out, line)
			if w.Suggest != "" && (w.Path == target || len(ws) == 1) {
				for _, sl := range strings.Split(w.Suggest, "\n") {
					out = append(out, "      "+sl)
				}
			}
		}
	}
	return out
}
