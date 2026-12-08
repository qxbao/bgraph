package bgraph

import (
	"testing"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/tree"
)

func TestComputeURTSConfigDiffsFailClosed(t *testing.T) {
	base := tree.NewMapTree(map[string]string{
		"config/app.yaml": "server:\n  timeout: 10\ndb:\n  pool: 5\n",
		".env":            "TIMEOUT=10\nDB_URL=pg://a\n",
		"config/bad.yaml": "server:\n  timeout: 10\n",
		"config/same.env": "A=1\n",
		"settings.py":     "TIMEOUT = 10\n",
	})
	head := tree.NewMapTree(map[string]string{
		"config/app.yaml": "server:\n  timeout: 30\ndb:\n  pool: 5\n",
		".env":            "TIMEOUT=99\nDB_URL=pg://a\n",
		"config/bad.yaml": "server: [unclosed",
		"config/same.env": "# comment only\nA=1\n",
		"settings.py":     "TIMEOUT = 30\n",
	})
	changes := []dynamic.Change{
		{Path: "config/app.yaml", Status: 'M', OldMode: "100644", NewMode: "100644"},
		{Path: ".env", Status: 'M', OldMode: "100644", NewMode: "100644"},
		{Path: "config/bad.yaml", Status: 'M', OldMode: "100644", NewMode: "100644"},
		{Path: "config/same.env", Status: 'M', OldMode: "100644", NewMode: "100644"},
		{Path: "settings.py", Status: 'M', OldMode: "100644", NewMode: "100644"},
	}

	diffs := computeURTSConfigDiffs(changes, base, head)
	if len(diffs["config/app.yaml"]) != 1 || diffs["config/app.yaml"][0] != "server.timeout" {
		t.Fatalf("unexpected app.yaml diff: %v", diffs["config/app.yaml"])
	}
	if len(diffs[".env"]) != 1 || diffs[".env"][0] != "TIMEOUT" {
		t.Fatalf("unexpected .env diff: %v", diffs[".env"])
	}
	if _, ok := diffs["config/bad.yaml"]; ok {
		t.Fatalf("broken YAML must not appear in ConfigDiffs (fail-closed)")
	}
	if _, ok := diffs["config/same.env"]; ok {
		t.Fatalf("empty Δ_params must not appear in ConfigDiffs (fail-closed)")
	}
	if _, ok := diffs["settings.py"]; ok {
		t.Fatalf("executable config settings.py must not appear in ConfigDiffs")
	}
}
