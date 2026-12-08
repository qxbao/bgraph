package evalkit

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/qxbao/bgraph/internal/lockfile"
)

// The lockfile graph check of the replay for the L1 formats PR #8 added (Gemfile.lock, packages.lock.json, mix.lock): the
// changed lockfile must parse, and every package in it must be reached from some project. A package no project reaches is
// in no closure, so a change to it alone would select nothing.
func init() { LockGraphCheck = checkLockGraph }

func checkLockGraph(p string, data []byte) string {
	dir, base := path.Dir(p), path.Base(p)
	var (
		g   *lockfile.Graph
		err error
	)
	switch {
	case base == "Gemfile.lock" || base == "gems.locked":
		g, err = lockfile.ParseGemfile(dir, data)
	case base == "packages.lock.json" || strings.HasSuffix(base, ".packages.lock.json"):
		g, err = lockfile.ParseNuGet(dir, data)
	case base == "mix.lock":
		g, err = lockfile.ParseMix(dir, data)
	default:
		return ""
	}
	if err != nil {
		return "parse error (L0): " + err.Error()
	}
	seen := map[string]bool{}
	var queue []string
	for _, id := range g.Projects {
		queue = append(queue, id)
	}
	if _, ok := g.Nodes[lockfile.GemfileSharedRootID(dir)]; ok {
		queue = append(queue, lockfile.GemfileSharedRootID(dir))
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		if n := g.Nodes[id]; n != nil {
			for _, d := range n.Deps {
				queue = append(queue, d)
			}
		}
	}
	var lost []string
	for id, n := range g.Nodes {
		if !seen[id] && !n.Local {
			lost = append(lost, n.Name+"@"+n.Version)
		}
	}
	if len(lost) == 0 {
		return ""
	}
	sort.Strings(lost)
	if len(lost) > 8 {
		lost = append(lost[:8], fmt.Sprintf("(+%d)", len(lost)-8))
	}
	return fmt.Sprintf("%d of %d packages reached by no project: %s", len(lost), len(g.Nodes), strings.Join(lost, " "))
}
