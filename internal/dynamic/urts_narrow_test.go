package dynamic

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/urts"
)

func TestURTSNarrowingAndFailClosedGuards(t *testing.T) {
	baseYAML := []byte("server:\n  timeout: 10\n  host: localhost\ndatabase:\n  pool: 5\n")
	headYAML := []byte("server:\n  timeout: 30\n  host: localhost\ndatabase:\n  pool: 5\n")
	diff, err := urts.Diff("config/app.yaml", baseYAML, headYAML)
	if err != nil {
		t.Fatalf("urts.Diff: %v", err)
	}

	sel := model.Selection{
		Scope:   model.TierModule,
		Changed: []string{"config/app.yaml"},
		Widening: []model.Widening{
			{Tier: model.TierModule, Reason: model.ReasonUnknownFile, Path: "config/app.yaml", Scope: "."},
		},
		Tests: []model.SelectedTest{
			{Unit: "tests/test_timeout.py", Files: []string{"tests/test_timeout.py"}, Widened: true},
			{Unit: "tests/test_db.py", Files: []string{"tests/test_db.py"}, Widened: true},
			{Unit: "tests/test_wildcard.py", Files: []string{"tests/test_wildcard.py"}, Widened: true},
			{Unit: "tests/test_untraced.py", Files: []string{"tests/test_untraced.py"}, Widened: true},
		},
	}
	changes := []Change{
		{Path: "config/app.yaml", Status: 'M', OldMode: "100644", NewMode: "100644"},
	}
	oids := map[string]string{
		"config/app.yaml":        "oid-cfg",
		"tests/test_timeout.py":  "oid-t1",
		"tests/test_db.py":       "oid-t2",
		"tests/test_wildcard.py": "oid-t3",
		"tests/test_untraced.py": "oid-t4",
	}
	now := time.Now().UTC()
	recs := []Record{
		{
			Eco: "python", Unit: "tests/test_timeout.py", Collector: "python-audit-1", Env: "env1",
			Complete: true, Pass: true, Recorded: now,
			Deps:       map[string]string{"tests/test_timeout.py": "oid-t1", "config/app.yaml": "oid-cfg"},
			ConfigKeys: []string{"server.timeout"},
		},
		{
			Eco: "python", Unit: "tests/test_db.py", Collector: "python-audit-1", Env: "env1",
			Complete: true, Pass: true, Recorded: now,
			Deps:       map[string]string{"tests/test_db.py": "oid-t2", "config/app.yaml": "oid-cfg"},
			ConfigKeys: []string{"database.pool"},
		},
		{
			Eco: "python", Unit: "tests/test_wildcard.py", Collector: "python-audit-1", Env: "env1",
			Complete: true, Pass: true, Recorded: now,
			Deps:        map[string]string{"tests/test_wildcard.py": "oid-t3", "config/app.yaml": "oid-cfg"},
			ConfigKeys:  []string{"database.pool"},
			WildcardEnv: true,
		},
		{
			Eco: "python", Unit: "tests/test_untraced.py", Collector: "python-audit-1", Env: "env1",
			Complete: true, Pass: true, Recorded: now,
			Deps: map[string]string{"tests/test_untraced.py": "oid-t4", "config/app.yaml": "oid-cfg"},
		},
	}

	out := Narrow(sel, changes, Params{
		Eco:         "python",
		Collector:   "python-audit-1",
		Env:         "env1",
		BaseOID:     func(p string) string { return oids[p] },
		Records:     recs,
		UnitEco:     map[string]string{"tests/test_timeout.py": "python", "tests/test_db.py": "python", "tests/test_wildcard.py": "python", "tests/test_untraced.py": "python"},
		ConfigDiffs: map[string][]string{"config/app.yaml": diff.ChangedKeys},
	})

	// Only test_db.py should be narrowed; timeout (hit), wildcard (WildcardEnv), untraced (no keys) MUST stay!
	var kept []string
	for _, st := range out.Tests {
		kept = append(kept, st.Unit)
	}
	wantKept := []string{"tests/test_timeout.py", "tests/test_wildcard.py", "tests/test_untraced.py"}
	if !slices.Equal(kept, wantKept) {
		t.Fatalf("kept = %v, want %v", kept, wantKept)
	}
	if len(out.Narrowed) != 1 || out.Narrowed[0].Unit != "tests/test_db.py" || !strings.Contains(out.Narrowed[0].Reason, "uRTS") {
		t.Fatalf("unexpected Narrowed: %+v", out.Narrowed)
	}

	// Without ConfigDiffs (e.g. parse error / executable config), GuardWithConfigs refuses narrowing completely!
	outFailClosed := Narrow(sel, changes, Params{
		Eco:       "python",
		Collector: "python-audit-1",
		Env:       "env1",
		BaseOID:   func(p string) string { return oids[p] },
		Records:   recs,
		UnitEco:   map[string]string{"tests/test_timeout.py": "python", "tests/test_db.py": "python", "tests/test_wildcard.py": "python", "tests/test_untraced.py": "python"},
	})
	if len(outFailClosed.Tests) != 4 || len(outFailClosed.Narrowed) != 0 {
		t.Fatalf("without valid ConfigDiffs, expected fail-closed skip keeping all 4 tests, got tests=%d narrowed=%d", len(outFailClosed.Tests), len(outFailClosed.Narrowed))
	}
	if len(outFailClosed.Warnings) == 0 || outFailClosed.Warnings[0].Reason != model.ReasonDynamicSkipped {
		t.Fatalf("expected dynamic_skipped warning, got %+v", outFailClosed.Warnings)
	}
}

func TestURTSFailClosedOnUnapplicableEnvAndOtherFileConfigKeys(t *testing.T) {
	// Hole 4a: test reads os.getenv("TZ") (EnvKeys: ["TZ"], ConfigKeys: nil) AND opens config/limits.json raw.
	// Editing max_retries in config/limits.json MUST keep the test (never drop fail-open).
	diffLimits, err := urts.Diff("config/limits.json", []byte(`{"max_retries":3}`), []byte(`{"max_retries":5}`))
	if err != nil {
		t.Fatalf("urts.Diff limits: %v", err)
	}
	// Hole 4b: test tracks config/a.json:foo AND opens config/b.json raw.
	// Editing bar in config/b.json MUST keep the test (never drop fail-open).
	diffB, err := urts.Diff("config/b.json", []byte(`{"bar":1}`), []byte(`{"bar":2}`))
	if err != nil {
		t.Fatalf("urts.Diff b: %v", err)
	}

	now := time.Now().UTC()
	sel4a := model.Selection{
		Scope:   model.TierModule,
		Changed: []string{"config/limits.json"},
		Widening: []model.Widening{
			{Tier: model.TierModule, Reason: model.ReasonUnknownFile, Path: "config/limits.json", Scope: "."},
		},
		Tests: []model.SelectedTest{
			{Unit: "tests/test_raw_json.py", Files: []string{"tests/test_raw_json.py"}, Widened: true},
		},
	}
	out4a := Narrow(sel4a, []Change{{Path: "config/limits.json", Status: 'M', OldMode: "100644", NewMode: "100644"}}, Params{
		Eco:       "python",
		Collector: "python-audit-1",
		Env:       "env1",
		BaseOID: func(p string) string {
			return map[string]string{"tests/test_raw_json.py": "t1", "config/limits.json": "cfg1"}[p]
		},
		Records: []Record{{
			Eco: "python", Unit: "tests/test_raw_json.py", Collector: "python-audit-1", Env: "env1",
			Complete: true, Pass: true, Recorded: now,
			Deps:    map[string]string{"tests/test_raw_json.py": "t1", "config/limits.json": "cfg1"},
			EnvKeys: []string{"TZ"},
		}},
		UnitEco:     map[string]string{"tests/test_raw_json.py": "python"},
		ConfigDiffs: map[string][]string{"config/limits.json": diffLimits.ChangedKeys},
	})
	if len(out4a.Tests) != 1 || out4a.Tests[0].Unit != "tests/test_raw_json.py" || len(out4a.Narrowed) != 0 {
		t.Fatalf("Hole 4a failed open: EnvKeys-only record reading limits.json must be kept, got tests=%+v narrowed=%+v", out4a.Tests, out4a.Narrowed)
	}

	sel4b := model.Selection{
		Scope:   model.TierModule,
		Changed: []string{"config/b.json"},
		Widening: []model.Widening{
			{Tier: model.TierModule, Reason: model.ReasonUnknownFile, Path: "config/b.json", Scope: "."},
		},
		Tests: []model.SelectedTest{
			{Unit: "tests/test_other_cfg.py", Files: []string{"tests/test_other_cfg.py"}, Widened: true},
		},
	}
	out4b := Narrow(sel4b, []Change{{Path: "config/b.json", Status: 'M', OldMode: "100644", NewMode: "100644"}}, Params{
		Eco:       "python",
		Collector: "python-audit-1",
		Env:       "env1",
		BaseOID: func(p string) string {
			return map[string]string{"tests/test_other_cfg.py": "t2", "config/b.json": "cfgb"}[p]
		},
		Records: []Record{{
			Eco: "python", Unit: "tests/test_other_cfg.py", Collector: "python-audit-1", Env: "env1",
			Complete: true, Pass: true, Recorded: now,
			Deps:       map[string]string{"tests/test_other_cfg.py": "t2", "config/b.json": "cfgb"},
			ConfigKeys: []string{"config/a.json:foo"},
		}},
		UnitEco:     map[string]string{"tests/test_other_cfg.py": "python"},
		ConfigDiffs: map[string][]string{"config/b.json": diffB.ChangedKeys},
	})
	if len(out4b.Tests) != 1 || out4b.Tests[0].Unit != "tests/test_other_cfg.py" || len(out4b.Narrowed) != 0 {
		t.Fatalf("Hole 4b failed open: ConfigKeys scoped only to config/a.json must keep test reading config/b.json, got tests=%+v narrowed=%+v", out4b.Tests, out4b.Narrowed)
	}
}
