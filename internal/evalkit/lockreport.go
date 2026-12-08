package evalkit

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// WriteLock writes lock.json and lock.md into dir.
func WriteLock(dir string, r LockResult) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "lock.json"), b, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "lock.md"), []byte(LockSummary(r)+LockDetails(r)), 0o644)
}

// LoadLockResults reads every lock.json under the given files or directories.
func LoadLockResults(paths []string) ([]LockResult, error) {
	var files []string
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			files = append(files, p)
			continue
		}
		filepath.WalkDir(p, func(f string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && d.Name() == "lock.json" {
				files = append(files, f)
			}
			return nil
		})
	}
	sort.Strings(files)
	var out []LockResult
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var r LockResult
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// MergeLock folds shard results into one result per repository (cases in history order, newest first).
func MergeLock(parts []LockResult) LockResult {
	var m LockResult
	idx := map[string]int{}
	for _, p := range parts {
		m.RunTests = m.RunTests || p.RunTests
		for _, rr := range p.Repos {
			i, ok := idx[rr.Repo.Name]
			if !ok {
				i = len(m.Repos)
				idx[rr.Repo.Name] = i
				m.Repos = append(m.Repos, LockRepoResult{Repo: rr.Repo, Found: rr.Found})
			}
			mr := &m.Repos[i]
			mr.Cases = append(mr.Cases, rr.Cases...)
			if rr.Error != "" {
				mr.Error = strings.TrimPrefix(mr.Error+"; "+rr.Error, "; ")
			}
			mr.Found = max(mr.Found, rr.Found)
		}
	}
	return m
}

// LockIncomplete lists the repositories without evidence: an error, or no replayed commit.
func LockIncomplete(r LockResult) []string {
	var out []string
	for _, rr := range r.Repos {
		if rr.Error != "" || len(rr.Cases) == 0 {
			out = append(out, rr.Repo.Name)
		}
	}
	return out
}

// LockSummary is the per-repository table.
func LockSummary(r LockResult) string {
	var b strings.Builder
	status := "PASS"
	switch {
	case r.Violations() > 0:
		status = "FAIL (violations)"
	case len(LockIncomplete(r)) > 0:
		status = "INCOMPLETE"
	}
	fmt.Fprintf(&b, "## Lockfile replay: %s\n\n", status)
	b.WriteString("| repo | lockfiles | commits found | replayed | selects all | not all, not run | selects nothing, not run | no installed change | oracle run | errors | graph problems | violations | median selected/units (not all) |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, rr := range r.Repos {
		st := map[string]int{}
		var ratios []float64
		viol, graph := 0, 0
		for _, c := range rr.Cases {
			st[c.Status]++
			if len(c.Graph) > 0 {
				graph++
			}
			viol += len(c.Missed)
			if c.Status != "all" && c.Status != "error" && c.Units > 0 {
				ratios = append(ratios, float64(c.Selected)/float64(c.Units))
			}
		}
		med := "-"
		if len(ratios) > 0 {
			sort.Float64s(ratios)
			med = fmt.Sprintf("%.3f", ratios[len(ratios)/2])
		}
		errs := fmt.Sprint(st["error"])
		if rr.Error != "" {
			errs += " (" + rr.Error + ")"
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %d | %d | %d | %s | %d | %d | %s |\n", rr.Repo.Name, strings.Join(rr.Repo.Lockfiles, ", "),
			rr.Found, len(rr.Cases), st["all"], st["static"], st["none"], st["unchanged"], st["checked"], errs, graph, viol, med)
	}
	return b.String()
}

// LockDetails lists every replayed commit whose selection does not hold every unit.
func LockDetails(r LockResult) string {
	var b strings.Builder
	for _, rr := range r.Repos {
		var rows []LockCase
		for _, c := range rr.Cases {
			if c.Status != "all" || len(c.Graph) > 0 {
				rows = append(rows, c)
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n### %s\n\n| commit | subject | status | selected/units | widenings | changed packages | red | missed | detail |\n|---|---|---|---|---|---|---|---|---|\n", rr.Repo.Name)
		for _, c := range rows {
			changed := strings.Join(c.Changed, " ")
			if len(c.Changed) > 8 {
				changed = strings.Join(c.Changed[:8], " ") + fmt.Sprintf(" (+%d)", len(c.Changed)-8)
			}
			detail := c.Detail
			if len(c.Graph) > 0 {
				detail = strings.TrimPrefix(detail+"; graph: "+strings.Join(c.Graph, "; "), "; ")
			}
			fmt.Fprintf(&b, "| %.10s | %s | %s | %d/%d | %s | %s | %d | %s | %s |\n", c.Commit, mdCell(c.Subject, 60), c.Status, c.Selected, c.Units,
				mdCell(strings.Join(c.Widenings, " "), 160), changed, len(c.Red), strings.Join(c.Missed, " "), mdCell(detail, 200))
		}
	}
	return b.String()
}

func mdCell(s string, n int) string {
	s = strings.NewReplacer("|", "\\|", "\n", " ").Replace(s)
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}
