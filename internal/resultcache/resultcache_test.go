package resultcache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/model"
)

func TestComputeFingerprintCycleDeterminism(t *testing.T) {
	// Cyclic graph a.go -> b.go -> c.go -> a.go given in two completely different node/edge orders
	// must produce bit-identical fingerprints and sorted Verifying Traces.
	oids := map[string]string{
		"a.go": "oid-a",
		"b.go": "oid-b",
		"c.go": "oid-c",
	}
	locks := map[string]string{"go.mod": "oid-mod", "go.sum": "oid-sum"}
	in1 := FingerprintInput{
		UnitID: "go:pkg",
		Nodes:  []string{"a.go", "b.go", "c.go", "<go:pkg>"},
		Edges: []model.Edge{
			{From: "<go:pkg>", To: "a.go", Kind: model.EdgeImplicit},
			{From: "a.go", To: "b.go", Kind: model.EdgeImport},
			{From: "b.go", To: "c.go", Kind: model.EdgeImport},
			{From: "c.go", To: "a.go", Kind: model.EdgeImport},
		},
		FileOIDs:          oids,
		LockAndConfigOIDs: locks,
		RunnerSetup:       "go",
		EnvHash:           "env1",
	}
	in2 := FingerprintInput{
		UnitID: "go:pkg",
		Nodes:  []string{"c.go", "<go:pkg>", "a.go", "b.go", "a.go"},
		Edges: []model.Edge{
			{From: "c.go", To: "a.go", Kind: model.EdgeImport},
			{From: "b.go", To: "c.go", Kind: model.EdgeImport},
			{From: "<go:pkg>", To: "a.go", Kind: model.EdgeImplicit},
			{From: "a.go", To: "b.go", Kind: model.EdgeImport},
			{From: "a.go", To: "b.go", Kind: model.EdgeImport}, // duplicate edge
		},
		FileOIDs:          oids,
		LockAndConfigOIDs: locks,
		RunnerSetup:       "go",
		EnvHash:           "env1",
	}
	fp1, tr1, err := ComputeFingerprint(in1)
	if err != nil {
		t.Fatalf("ComputeFingerprint(in1): %v", err)
	}
	fp2, tr2, err := ComputeFingerprint(in2)
	if err != nil {
		t.Fatalf("ComputeFingerprint(in2): %v", err)
	}
	if fp1 != fp2 {
		t.Fatalf("cycle fingerprints differ: %s vs %s", fp1, fp2)
	}
	if len(tr1) != 5 || len(tr2) != 5 {
		t.Fatalf("expected 5 verifying trace entries (3 files + go.mod + go.sum), got %d / %d", len(tr1), len(tr2))
	}
	for i := range tr1 {
		if tr1[i] != tr2[i] {
			t.Fatalf("trace[%d] differs: %+v vs %+v", i, tr1[i], tr2[i])
		}
	}

	// Changing one file OID must change the fingerprint.
	in3 := in1
	in3.FileOIDs = map[string]string{"a.go": "oid-a", "b.go": "oid-b-v2", "c.go": "oid-c"}
	fp3, _, err := ComputeFingerprint(in3)
	if err != nil {
		t.Fatalf("ComputeFingerprint(in3): %v", err)
	}
	if fp3 == fp1 {
		t.Fatalf("expected fingerprint to change when closure file OID changed")
	}

	// Missing file OID fails closed.
	inMissing := in1
	inMissing.FileOIDs = map[string]string{"a.go": "oid-a", "b.go": "oid-b"}
	if _, _, err := ComputeFingerprint(inMissing); err == nil {
		t.Fatalf("expected error on missing closure file OID")
	}
}

func TestStoreVerifyingTraceAndFlakyPoisoning(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	trace := []TraceEntry{
		{Path: "a.go", OID: "oid-a"},
		{Path: "b.go", OID: "oid-b"},
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := st.Put(Entry{
		UnitID:      "go:pkg",
		Fingerprint: "fp-1",
		Passed:      true,
		DurationMs:  42,
		RecordedAt:  now,
		Trace:       trace,
	}); err != nil {
		t.Fatalf("Put pass: %v", err)
	}

	// Exact verifying-trace match -> hit.
	live := map[string]string{"a.go": "oid-a", "b.go": "oid-b"}
	got, hit, why := st.Lookup("go:pkg", "fp-1", func(p string) string { return live[p] })
	if !hit || why != "" {
		t.Fatalf("expected hit, got hit=%v why=%q", hit, why)
	}
	if got.DurationMs != 42 || !got.Passed {
		t.Fatalf("unexpected entry: %+v", got)
	}

	// Verifying-trace stale file -> miss even with same fingerprint key!
	stale := map[string]string{"a.go": "oid-a", "b.go": "oid-b-mutated"}
	if _, hit, why := st.Lookup("go:pkg", "fp-1", func(p string) string { return stale[p] }); hit {
		t.Fatalf("expected miss on stale verifying trace, got hit")
	} else if why == "" {
		t.Fatalf("expected diagnostic reason on verifying-trace mismatch")
	}

	// Missing trace file -> miss.
	missing := map[string]string{"a.go": "oid-a"}
	if _, hit, _ := st.Lookup("go:pkg", "fp-1", func(p string) string { return missing[p] }); hit {
		t.Fatalf("expected miss when a verifying-trace file is absent")
	}

	// Flaky poisoning: a failure on the exact same (unit, fp) marks it flaky permanently.
	if err := st.Put(Entry{
		UnitID:      "go:pkg",
		Fingerprint: "fp-1",
		Passed:      false,
		RecordedAt:  now.Add(time.Second),
		Trace:       trace,
	}); err != nil {
		t.Fatalf("Put fail: %v", err)
	}
	if _, hit, why := st.Lookup("go:pkg", "fp-1", func(p string) string { return live[p] }); hit {
		t.Fatalf("expected miss after failure poisoned fingerprint")
	} else if why != "fingerprint marked flaky (both pass and fail observed)" {
		t.Fatalf("unexpected flaky reason: %q", why)
	}

	// A later pass on the same poisoned fingerprint must STILL remain poisoned (flaky=1).
	if err := st.Put(Entry{
		UnitID:      "go:pkg",
		Fingerprint: "fp-1",
		Passed:      true,
		RecordedAt:  now.Add(2 * time.Second),
		Trace:       trace,
	}); err != nil {
		t.Fatalf("Put second pass: %v", err)
	}
	if _, hit, _ := st.Lookup("go:pkg", "fp-1", func(p string) string { return live[p] }); hit {
		t.Fatalf("expected poisoned flaky fingerprint to never be reused")
	}
}

func TestStoreCorruptRecovery(t *testing.T) {
	dir := t.TempDir()
	dbFile := filepath.Join(dir, dbName)
	if err := os.WriteFile(dbFile, []byte("this is not a sqlite database"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open corrupt recovery failed: %v", err)
	}
	defer st.Close()
	if err := st.Put(Entry{
		UnitID:      "u1",
		Fingerprint: "fp1",
		Passed:      true,
		Trace:       []TraceEntry{{Path: "a.go", OID: "1"}},
	}); err != nil {
		t.Fatalf("Put after recovery: %v", err)
	}
}
