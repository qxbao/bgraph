package bgraph

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
)

func TestParseShard(t *testing.T) {
	if i, n, err := ParseShard(""); err != nil || i != 0 || n != 0 {
		t.Fatalf("empty: got (%d,%d,%v)", i, n, err)
	}
	if i, n, err := ParseShard("2/4"); err != nil || i != 2 || n != 4 {
		t.Fatalf("2/4: got (%d,%d,%v)", i, n, err)
	}
	for _, bad := range []string{"0/4", "5/4", "1/0", "-1/2", "1", "a/b", "1/2/3"} {
		if _, _, err := ParseShard(bad); err == nil {
			t.Errorf("ParseShard(%q) succeeded, want error", bad)
		}
	}
}

func TestShardUnitsDisjointUnion(t *testing.T) {
	ids := []string{
		"tests/z_test.py", "tests/a_test.py", "tests/m_test.py",
		"tests/b_test.py", "tests/c_test.py", "tests/d_test.py",
		"tests/e_test.py", "tests/a_test.py", // duplicate input
	}
	wantUnique := 7
	for _, total := range []int{1, 2, 3, 4, 7, 10} {
		seen := map[string]int{}
		for idx := 1; idx <= total; idx++ {
			part := ShardUnits(ids, idx, total)
			for u := range part {
				seen[u]++
				if seen[u] > 1 {
					t.Fatalf("total=%d: unit %q appeared in multiple shards", total, u)
				}
			}
		}
		if len(seen) != wantUnique {
			t.Fatalf("total=%d: union has %d units, want %d", total, len(seen), wantUnique)
		}
	}
}

func TestMergeRecordFilesAndMissingFailClosed(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "shard1.jsonl")
	f2 := filepath.Join(dir, "shard2.jsonl")
	out := filepath.Join(dir, "merged.jsonl")

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	rOld := dynamic.Record{
		Eco: "python", Unit: "tests/a_test.py", Collector: "python-audit-1", Env: "env1",
		Deps: map[string]string{"tests/a_test.py": "old"}, Complete: true, Pass: true, Recorded: t1,
	}
	rNew := dynamic.Record{
		Eco: "python", Unit: "tests/a_test.py", Collector: "python-audit-1", Env: "env1",
		Deps: map[string]string{"tests/a_test.py": "new"}, Complete: true, Pass: true, Recorded: t2,
		EnvKeys: []string{"APP_MODE"},
	}
	rOther := dynamic.Record{
		Eco: "go", Unit: "go:pkg", Collector: "go-cover-1", Env: "env2",
		Deps: map[string]string{"pkg/a.go": "oid1"}, Complete: true, Pass: true, Recorded: t1,
	}

	if err := dynamic.Save(f1, []dynamic.Record{rOld, rOther}); err != nil {
		t.Fatal(err)
	}
	if err := dynamic.Save(f2, []dynamic.Record{rNew}); err != nil {
		t.Fatal(err)
	}

	n, warns, err := MergeRecordFiles([]string{f1, f2}, out)
	if err != nil {
		t.Fatalf("MergeRecordFiles: %v", err)
	}
	if len(warns) != 0 || n != 2 {
		t.Fatalf("got n=%d warns=%v, want n=2 warns=[]", n, warns)
	}
	loaded, lwarns := dynamic.Load(out)
	if len(lwarns) != 0 || len(loaded) != 2 {
		t.Fatalf("loaded=%d warns=%v", len(loaded), lwarns)
	}
	for _, r := range loaded {
		if r.Unit == "tests/a_test.py" {
			if r.Deps["tests/a_test.py"] != "new" || len(r.EnvKeys) != 1 || r.EnvKeys[0] != "APP_MODE" {
				t.Fatalf("expected newest record with EnvKeys preserved, got %+v", r)
			}
		}
	}

	// Fail closed when any input shard file is missing.
	if _, _, err := MergeRecordFiles([]string{f1, filepath.Join(dir, "missing.jsonl")}, out); err == nil {
		t.Fatalf("expected error on missing shard input file")
	}
}
