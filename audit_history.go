package bgraph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/audit"
	"github.com/qxbao/bgraph/internal/eco/dart"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/eco/node"
	"github.com/qxbao/bgraph/internal/eco/python"
	"github.com/qxbao/bgraph/internal/eco/ruby"
	"github.com/qxbao/bgraph/internal/model"
)

func compactAuditWidening(ws []model.Widening) []AuditWidening {
	if len(ws) == 0 {
		return nil
	}
	out := make([]AuditWidening, 0, len(ws))
	for _, w := range ws {
		out = append(out, AuditWidening{
			Reason: w.Reason,
			Tier:   w.Tier,
			Path:   w.Path,
			Scope:  w.Scope,
		})
	}
	return out
}

// auditTreeSHA returns an exact content-addressed tree identifier for the audited head:
//   - commit targets (`!ch.Worktree`): the 40-char git tree OID `<head>^{tree}`;
//   - clean working trees: `HEAD^{tree}` (matching commit-mode `bgraph audit --head HEAD`);
//   - dirty working trees: `wt:<sha256(HEAD^{tree} + dirty/untracked paths, modes, and blob keys)>` so uncommitted
//     bug fixes never share a tree identity with broken uncommitted states.
func (ix *Index) auditTreeSHA(ctx context.Context, ch Change) string {
	if !ch.Worktree {
		rev := strings.TrimSpace(ch.Head)
		if rev == "" {
			rev = "HEAD"
		}
		treeOID, err := ix.repo.TreeOID(ctx, rev)
		if err != nil {
			return ""
		}
		return treeOID
	}
	headOID, err := ix.repo.RevParse(ctx, "HEAD")
	if err != nil {
		return ""
	}
	headTree, err := ix.repo.TreeOID(ctx, headOID)
	if err != nil {
		return ""
	}
	snap, wt, err := ix.repo.Snapshot(ctx, headOID)
	if err != nil {
		return ""
	}
	var dirty []string
	for _, f := range snap.Files {
		if localRules(f) {
			continue
		}
		bk := ""
		if f.Status != 'D' && wt != nil {
			bk = wt.Key(f.Path)
		}
		dirty = append(dirty, f.Path+"\x00"+string(f.Status)+"\x00"+f.NewMode+"\x00"+bk)
	}
	if len(dirty) == 0 {
		return headTree
	}
	slices.Sort(dirty)
	h := sha256.New()
	h.Write([]byte(headTree))
	for _, d := range dirty {
		h.Write([]byte{0})
		h.Write([]byte(d))
	}
	return "wt:" + hex.EncodeToString(h.Sum(nil))[:40]
}

// recordAuditHistory maps all observed (non-skipped) test cases across results to repository test units/files and
// persists their outcomes + execution durations into <stateDir>/audit_history.sqlite.
func (ix *Index) recordAuditHistory(treeSHA string, an *analyzed, results []AuditResult) map[string]string {
	if ix.stateDir == "" || an == nil || len(results) == 0 {
		return nil
	}
	var known, fileProjects []string
	byPkg := map[string][]model.TestUnit{}
	for _, a := range an.Analyses {
		hasFileEco := false
		for _, u := range a.Tests {
			switch u.Eco {
			case node.Name, python.Name, ruby.Name, dart.Name, elixir.Name:
				hasFileEco = true
				if !slices.Contains(fileProjects, u.Project) {
					fileProjects = append(fileProjects, u.Project)
				}
			}
			for _, f := range u.Files {
				if !strings.HasPrefix(f, "<") {
					known = append(known, f)
					if !slices.Contains(fileProjects, u.Project) {
						fileProjects = append(fileProjects, u.Project)
					}
				}
			}
			if u.Eco == golang.Name && u.Package != "" {
				byPkg[u.Package] = append(byPkg[u.Package], u)
			}
		}
		if hasFileEco {
			for f, role := range a.Roles {
				if role == model.RoleTest && !strings.HasPrefix(f, "<") {
					known = append(known, f)
				}
			}
		}
	}
	slices.Sort(known)
	known = slices.Compact(known)

	var altRoots []string
	if r, err := filepath.EvalSymlinks(ix.repo.Root); err == nil && r != ix.repo.Root {
		altRoots = append(altRoots, r)
	}
	vix := newVirtualAuditIndex(ix.repo.Root, altRoots, an)

	var obs []audit.UnitObservation
	for _, r := range results {
		if len(r.Cases) == 0 {
			continue
		}
		resDir := ""
		if r.Source != "" {
			if abs, err := filepath.Abs(filepath.Dir(r.Source)); err == nil {
				resDir = abs
			}
		}
		m := &audit.Mapper{Root: ix.repo.Root, AltRoots: altRoots, ResultsDir: resDir, Known: known, Projects: fileProjects}
		for _, tc := range r.Cases {
			unit := mapCaseToUnit(tc, r.Format, resDir, byPkg, known, m, vix)
			if unit == "" {
				continue
			}
			obs = append(obs, audit.UnitObservation{
				Unit:        unit,
				Outcome:     tc.Outcome,
				DurationSec: tc.DurationSec,
			})
		}
	}
	if len(obs) == 0 {
		return nil
	}
	flakyOnTree, _ := audit.RecordObservations(ix.stateDir, treeSHA, obs)
	return flakyOnTree
}

func mapCaseToUnit(tc audit.TestCase, format, resDir string, byPkg map[string][]model.TestUnit, known []string, m *audit.Mapper, vix *virtualAuditIndex) string {
	if tc.Package != "" {
		if units := byPkg[tc.Package]; len(units) == 1 {
			return units[0].ID
		}
		return ""
	}
	if format != audit.FormatTRX && len(known) > 0 {
		if file, out := m.Map(tc.Candidates); out == audit.Mapped {
			return file
		} else if out == audit.Ambiguous {
			return ""
		}
	}
	matches, amb := vix.resolve(audit.Failure{
		Test:       tc.Test,
		Candidates: tc.Candidates,
		Classname:  tc.Classname,
		Suite:      tc.Suite,
		Case:       tc.Case,
		Storage:    tc.Storage,
		Package:    tc.Package,
	}, format, resDir)
	if amb || len(matches) == 0 {
		return ""
	}
	id := matches[0].unit.ID
	for _, cand := range matches[1:] {
		if cand.unit.ID != id {
			return ""
		}
	}
	return id
}

func finalizeAuditFlakyStatus(rep *AuditReport, flakyOnTree map[string]string) {
	for i := range rep.Missed {
		if !rep.Missed[i].Flaky && len(flakyOnTree) > 0 {
			if why := flakyOnTree[rep.Missed[i].Unit]; why != "" {
				rep.Missed[i].Flaky = true
				rep.Missed[i].FlakeReason = why
			} else if why := flakyOnTree[rep.Missed[i].File]; why != "" {
				rep.Missed[i].Flaky = true
				rep.Missed[i].FlakeReason = why
			}
		}
		if rep.Missed[i].Flaky {
			rep.MissedFlaky++
		} else {
			rep.MissedRegression++
		}
	}
	switch {
	case len(rep.Missed) == 0:
		rep.Status = AuditStatusClean
	case rep.MissedRegression == 0:
		rep.Status = AuditStatusMissedFlaky
	default:
		rep.Status = AuditStatusMissedRegression
	}
}
