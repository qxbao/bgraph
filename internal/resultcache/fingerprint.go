// Package resultcache implements the TASTING content-addressed transitive test result cache backed by Verifying Traces (VT).
//
// Each passing test unit is keyed by a deterministic SHA-256 fingerprint over its unit ID, sorted transitive dependency
// closure (handling cycles deterministically), lockfile/manifest/config hashes, runner setup, and environment hash,
// paired with a step-by-step Verifying Trace of every file OID in that closure. On lookup, both the fingerprint AND
// every entry in the stored Verifying Trace must match the current tree bit-for-bit; any mismatch, unresolved edge,
// or recorded failure on the same fingerprint fails closed (cache miss).
package resultcache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/model"
)

const fingerprintVersion = "tasting-vt-v1"

// TraceEntry is one file-level verifying-trace record (repo-relative path -> content OID).
type TraceEntry struct {
	Path string `json:"path"`
	OID  string `json:"oid"`
}

// Entry is one persisted unit result in the verifying-trace store.
type Entry struct {
	UnitID      string
	Fingerprint string
	Passed      bool
	Flaky       bool
	DurationMs  int64
	RecordedAt  time.Time
	Trace       []TraceEntry
}

// FingerprintInput holds all deterministic inputs to ComputeFingerprint for one test unit.
type FingerprintInput struct {
	UnitID            string
	Nodes             []string          // transitive forward closure nodes (virtual and file paths)
	Edges             []model.Edge      // transitive forward closure edges
	FileOIDs          map[string]string // file path -> content OID for every non-virtual node in Nodes
	LockAndConfigOIDs map[string]string // lockfile/manifest/config path -> content OID covering unit's scope
	RunnerSetup       string            // canonical runner + project + config + args + env string
	EnvHash           string            // OS/arch + bgraph.toml content hash
}

// ComputeFingerprint computes the deterministic TASTING UnitFingerprint and its sorted Verifying Trace (VT).
// Every non-virtual node in Nodes and every entry in LockAndConfigOIDs must have a non-empty content OID; otherwise
// ComputeFingerprint returns an error (fail-closed).
func ComputeFingerprint(in FingerprintInput) (fingerprint string, trace []TraceEntry, err error) {
	if strings.TrimSpace(in.UnitID) == "" {
		return "", nil, errors.New("resultcache: empty unit ID")
	}
	if len(in.Nodes) == 0 {
		return "", nil, errors.New("resultcache: empty closure")
	}
	nodes := slices.Clone(in.Nodes)
	slices.Sort(nodes)
	nodes = slices.Compact(nodes)

	edges := slices.Clone(in.Edges)
	slices.SortFunc(edges, func(a, b model.Edge) int {
		if c := strings.Compare(a.From, b.From); c != 0 {
			return c
		}
		if c := strings.Compare(a.To, b.To); c != 0 {
			return c
		}
		return strings.Compare(string(a.Kind), string(b.Kind))
	})
	edges = slices.CompactFunc(edges, func(a, b model.Edge) bool {
		return a.From == b.From && a.To == b.To && a.Kind == b.Kind
	})

	traceMap := make(map[string]string, len(nodes)+len(in.LockAndConfigOIDs))
	for _, n := range nodes {
		if strings.HasPrefix(n, "<") {
			continue // virtual node (still hashed via nodes & edges below)
		}
		oid := in.FileOIDs[n]
		if oid == "" {
			return "", nil, fmt.Errorf("resultcache: missing content OID for closure file %q", n)
		}
		traceMap[n] = oid
	}
	for p, oid := range in.LockAndConfigOIDs {
		if p == "" || oid == "" {
			return "", nil, fmt.Errorf("resultcache: missing content OID for lock/config file %q", p)
		}
		if prev, ok := traceMap[p]; ok && prev != oid {
			return "", nil, fmt.Errorf("resultcache: conflicting OIDs for %q", p)
		}
		traceMap[p] = oid
	}
	if len(traceMap) == 0 {
		return "", nil, errors.New("resultcache: closure contains no verifiable files")
	}

	trace = make([]TraceEntry, 0, len(traceMap))
	for p, oid := range traceMap {
		trace = append(trace, TraceEntry{Path: p, OID: oid})
	}
	slices.SortFunc(trace, func(a, b TraceEntry) int {
		return strings.Compare(a.Path, b.Path)
	})

	h := sha256.New()
	write := func(parts ...string) {
		for _, s := range parts {
			_, _ = h.Write([]byte(s))
			_, _ = h.Write([]byte{0})
		}
	}
	write(fingerprintVersion, "unit", in.UnitID, "runner", in.RunnerSetup, "env", in.EnvHash)
	write("nodes")
	for _, n := range nodes {
		write(n)
	}
	write("edges")
	for _, e := range edges {
		write(e.From, e.To, string(e.Kind))
	}
	write("trace")
	for _, te := range trace {
		write(te.Path, te.OID)
	}
	return hex.EncodeToString(h.Sum(nil)), trace, nil
}
