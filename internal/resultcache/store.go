package resultcache

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, no cgo
)

const (
	dbName        = "results.sqlite"
	schemaVersion = "1"
)

// Store persists verified TASTING unit results and their Verifying Traces (VT) in <stateDir>/results.sqlite.
type Store struct {
	mu   sync.Mutex
	db   *sql.DB
	path string
}

func dsn(file string) string {
	q := url.Values{}
	for _, p := range []string{"journal_mode(WAL)", "synchronous(NORMAL)", "busy_timeout(5000)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	return "file:" + filepath.ToSlash(file) + "?" + q.Encode()
}

// Open opens (or creates) <dir>/results.sqlite. A corrupt database is moved aside and recreated cleanly.
func Open(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("resultcache: empty state directory")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	file := filepath.Join(dir, dbName)
	s := &Store{path: file}
	err := s.attach(file)
	if err != nil && isCorrupt(err) {
		aside := file + ".corrupt-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		_ = s.Close()
		if rerr := os.Rename(file, aside); rerr == nil {
			_ = os.Remove(file + "-wal")
			_ = os.Remove(file + "-shm")
			err = s.attach(file)
		}
	}
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func isCorrupt(err error) bool {
	s := err.Error()
	for _, sub := range []string{"SQLITE_CORRUPT", "SQLITE_NOTADB", "not a database", "malformed", "(26)", "(11)"} {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func (s *Store) attach(file string) error {
	db, err := sql.Open("sqlite", dsn(file))
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(4)
	s.db = db
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT) WITHOUT ROWID`); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sv string
	_ = tx.QueryRow(`SELECT v FROM meta WHERE k='schema_version'`).Scan(&sv)
	if sv != schemaVersion {
		for _, q := range []string{
			`DROP TABLE IF EXISTS unit_results`,
			`CREATE TABLE unit_results(
				unit_id TEXT NOT NULL,
				fingerprint TEXT NOT NULL,
				passed INTEGER NOT NULL,
				flaky INTEGER NOT NULL DEFAULT 0,
				duration_ms INTEGER NOT NULL,
				recorded_at TEXT NOT NULL,
				trace_json TEXT NOT NULL,
				PRIMARY KEY(unit_id, fingerprint)
			) WITHOUT ROWID`,
			`DELETE FROM meta`,
			`INSERT INTO meta(k,v) VALUES('schema_version','` + schemaVersion + `')`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var n int
	return db.QueryRow(`SELECT count(*) FROM (SELECT 1 FROM unit_results LIMIT 1)`).Scan(&n)
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// Put stores one unit result with its Verifying Trace.
// Flaky-poisoning invariant (fail-closed): if the same (UnitID, Fingerprint) previously recorded an opposite pass/fail
// outcome (or was already flagged flaky), it is permanently stored as flaky=1, passed=0 and can never be reused.
func (s *Store) Put(e Entry) error {
	if strings.TrimSpace(e.UnitID) == "" || strings.TrimSpace(e.Fingerprint) == "" {
		return errors.New("resultcache: unit_id and fingerprint are required")
	}
	if len(e.Trace) == 0 {
		return errors.New("resultcache: verifying trace must be non-empty")
	}
	traceBytes, err := json.Marshal(e.Trace)
	if err != nil {
		return err
	}
	ts := e.RecordedAt.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return errors.New("resultcache: store is closed")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	passedInt := 0
	if e.Passed {
		passedInt = 1
	}
	flakyInt := 0
	if e.Flaky {
		flakyInt = 1
		passedInt = 0
	}

	var prevPassed, prevFlaky int
	err = tx.QueryRow(`SELECT passed, flaky FROM unit_results WHERE unit_id=? AND fingerprint=?`, e.UnitID, e.Fingerprint).
		Scan(&prevPassed, &prevFlaky)
	if err == nil {
		if prevFlaky != 0 || prevPassed != passedInt {
			flakyInt = 1
			passedInt = 0
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	_, err = tx.Exec(
		`INSERT OR REPLACE INTO unit_results(unit_id, fingerprint, passed, flaky, duration_ms, recorded_at, trace_json)
		 VALUES(?, ?, ?, ?, ?, ?, ?)`,
		e.UnitID, e.Fingerprint, passedInt, flakyInt, e.DurationMs, ts.Format(time.RFC3339Nano), string(traceBytes),
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Lookup returns a verified passing cache entry iff:
//  1. (unitID, fingerprint) exists in SQLite with passed=1 and flaky=0, AND
//  2. every (Path, OID) entry in its stored Verifying Trace (VT) matches oidAt(Path) bit-for-bit.
//
// Any missing entry, DB error, flaky flag, corrupt trace, or stale file OID returns hit=false with a diagnostic reason.
func (s *Store) Lookup(unitID, fingerprint string, oidAt func(path string) string) (entry Entry, hit bool, why string) {
	if s == nil || oidAt == nil {
		return Entry{}, false, "no result cache"
	}
	s.mu.Lock()
	db := s.db
	s.mu.Unlock()
	if db == nil {
		return Entry{}, false, "result cache closed"
	}
	var passedInt, flakyInt int
	var durMs int64
	var recStr, traceJSON string
	err := db.QueryRow(
		`SELECT passed, flaky, duration_ms, recorded_at, trace_json FROM unit_results WHERE unit_id=? AND fingerprint=?`,
		unitID, fingerprint,
	).Scan(&passedInt, &flakyInt, &durMs, &recStr, &traceJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Entry{}, false, "cache miss"
		}
		return Entry{}, false, fmt.Sprintf("result cache read error: %v", err)
	}
	if flakyInt != 0 {
		return Entry{}, false, "fingerprint marked flaky (both pass and fail observed)"
	}
	if passedInt == 0 {
		return Entry{}, false, "recorded result did not pass"
	}
	var trace []TraceEntry
	if err := json.Unmarshal([]byte(traceJSON), &trace); err != nil || len(trace) == 0 {
		return Entry{}, false, "corrupt or empty verifying trace"
	}
	for _, te := range trace {
		if te.Path == "" || te.OID == "" {
			return Entry{}, false, "malformed verifying trace entry"
		}
		got := oidAt(te.Path)
		if got == "" {
			return Entry{}, false, "verifying trace file missing at head: " + te.Path
		}
		if got != te.OID {
			return Entry{}, false, "verifying trace mismatch on " + te.Path
		}
	}
	ts, _ := time.Parse(time.RFC3339Nano, recStr)
	return Entry{
		UnitID:      unitID,
		Fingerprint: fingerprint,
		Passed:      true,
		DurationMs:  durMs,
		RecordedAt:  ts,
		Trace:       trace,
	}, true, ""
}
