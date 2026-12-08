package audit

import (
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	historyDBName       = "audit_history.sqlite"
	maxDurationSamples  = 15
	maxOutcomeTableRows = 5000
)

// UnitObservation is one unit-level outcome and duration observed during an audit run.
type UnitObservation struct {
	Unit        string
	Outcome     CaseOutcome
	DurationSec float64
}

func historyDSN(file string) string {
	q := url.Values{}
	for _, p := range []string{"journal_mode(WAL)", "synchronous(NORMAL)", "busy_timeout(5000)", "temp_store(MEMORY)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	escaped := strings.NewReplacer("#", "%23", "?", "%3f").Replace(filepath.ToSlash(file))
	return "file:" + escaped + "?" + q.Encode()
}

func isCorruptHistory(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, sub := range []string{"SQLITE_CORRUPT", "SQLITE_NOTADB", "not a database", "malformed", "(26)", "(11)"} {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func openHistoryDB(stateDir string, create bool) (*sql.DB, error) {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return nil, nil
	}
	file := filepath.Join(dir, historyDBName)
	if !create {
		if _, err := os.Stat(file); err != nil {
			return nil, nil
		}
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	const schema = `
CREATE TABLE IF NOT EXISTS unit_tree_outcomes (
	unit TEXT NOT NULL,
	tree_sha TEXT NOT NULL,
	saw_pass INTEGER NOT NULL DEFAULT 0,
	saw_fail INTEGER NOT NULL DEFAULT 0,
	saw_flaked INTEGER NOT NULL DEFAULT 0,
	updated_unix INTEGER NOT NULL,
	PRIMARY KEY (unit, tree_sha)
);
CREATE TABLE IF NOT EXISTS unit_durations (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	unit TEXT NOT NULL,
	duration_sec REAL NOT NULL,
	recorded_unix INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_unit_durations_unit ON unit_durations(unit, id DESC);`

	openOnce := func() (*sql.DB, error) {
		db, err := sql.Open("sqlite", historyDSN(file))
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		if create {
			if _, err := db.Exec(schema); err != nil {
				_ = db.Close()
				return nil, err
			}
		}
		return db, nil
	}
	db, err := openOnce()
	if err != nil && create && isCorruptHistory(err) {
		aside := file + ".corrupt-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		if os.Rename(file, aside) == nil {
			_ = os.Remove(file + "-wal")
			_ = os.Remove(file + "-shm")
			return openOnce()
		}
	}
	return db, err
}

// RecordObservations persists unit outcomes on treeSHA and positive unit durations into <stateDir>/audit_history.sqlite,
// returning a map of unit -> human-readable flake proof for every observed unit that has BOTH passed and failed (or
// flaked) on this exact GitTreeSHA. The SQLite connection is closed before returning so Windows directories never lock.
func RecordObservations(stateDir, treeSHA string, obs []UnitObservation) (map[string]string, error) {
	if strings.TrimSpace(stateDir) == "" || len(obs) == 0 {
		return nil, nil
	}
	// Aggregate multiple test cases belonging to the same unit within this single audit run:
	// - outcomes OR together ONLY when distinct outcomes came from separate runs or <flakyFailure>, NOT when 1 test in
	//   a multi-test unit passed and another test in the same unit failed on the SAME run!
	// Let's preserve that critical distinction: within a single run, if ANY test in the unit failed (and none was
	// explicitly OutcomeFlaked), the unit's run-level outcome is FAIL (not PASS+FAIL!). A unit only gets PASS on a
	// run when all observed cases of that unit passed!
	type agg struct {
		anyPass   bool
		anyFail   bool
		anyFlaked bool
		totalDur  float64
		hasDur    bool
	}
	byUnit := map[string]*agg{}
	var units []string
	for _, o := range obs {
		u := strings.TrimSpace(o.Unit)
		if u == "" {
			continue
		}
		a := byUnit[u]
		if a == nil {
			a = &agg{}
			byUnit[u] = a
			units = append(units, u)
		}
		switch o.Outcome {
		case OutcomePass:
			a.anyPass = true
		case OutcomeFail:
			a.anyFail = true
		case OutcomeFlaked:
			a.anyFlaked = true
		}
		if o.DurationSec > 0 && !math.IsNaN(o.DurationSec) && !math.IsInf(o.DurationSec, 0) {
			a.totalDur += o.DurationSec
			a.hasDur = true
		}
	}
	if len(units) == 0 {
		return nil, nil
	}
	slices.Sort(units)

	db, err := openHistoryDB(stateDir, true)
	if err != nil || db == nil {
		return nil, err
	}
	defer db.Close()

	now := time.Now().Unix()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if treeSHA != "" {
		upsert, err := tx.Prepare(`
INSERT INTO unit_tree_outcomes(unit, tree_sha, saw_pass, saw_fail, saw_flaked, updated_unix)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(unit, tree_sha) DO UPDATE SET
	saw_pass = saw_pass + excluded.saw_pass,
	saw_fail = saw_fail + excluded.saw_fail,
	saw_flaked = saw_flaked + excluded.saw_flaked,
	updated_unix = excluded.updated_unix`)
		if err != nil {
			return nil, err
		}
		defer upsert.Close()

		for _, u := range units {
			a := byUnit[u]
			p, f, fl := 0, 0, 0
			if a.anyFlaked {
				fl = 1
			}
			if a.anyFail {
				f = 1
			} else if a.anyPass || a.anyFlaked {
				// Unit succeeded as a whole (possibly after intra-run flaky retries) only when 0 cases had OutcomeFail.
				p = 1
			}
			if p+f+fl > 0 {
				if _, err := upsert.Exec(u, treeSHA, p, f, fl, now); err != nil {
					return nil, err
				}
			}
		}
	}

	insDur, err := tx.Prepare(`INSERT INTO unit_durations(unit, duration_sec, recorded_unix) VALUES (?, ?, ?)`)
	if err != nil {
		return nil, err
	}
	defer insDur.Close()

	trimDur, err := tx.Prepare(`
DELETE FROM unit_durations WHERE unit = ? AND id NOT IN (
	SELECT id FROM unit_durations WHERE unit = ? ORDER BY id DESC LIMIT ?
)`)
	if err != nil {
		return nil, err
	}
	defer trimDur.Close()

	for _, u := range units {
		a := byUnit[u]
		if a.hasDur && a.totalDur > 0 {
			if _, err := insDur.Exec(u, a.totalDur, now); err != nil {
				return nil, err
			}
			_, _ = trimDur.Exec(u, u, maxDurationSamples)
		}
	}

	// Bound unit_tree_outcomes table size deterministically.
	_, _ = tx.Exec(`
DELETE FROM unit_tree_outcomes WHERE rowid IN (
	SELECT rowid FROM unit_tree_outcomes ORDER BY updated_unix DESC LIMIT -1 OFFSET ?
)`, maxOutcomeTableRows)

	flakyOnTree := map[string]string{}
	if treeSHA != "" {
		shortTree := treeSHA
		if len(shortTree) > 12 {
			shortTree = shortTree[:12]
		}
		q, err := tx.Prepare(`SELECT saw_pass, saw_fail FROM unit_tree_outcomes WHERE unit = ? AND tree_sha = ?`)
		if err == nil {
			defer q.Close()
			for _, u := range units {
				var sp, sf int
				if q.QueryRow(u, treeSHA).Scan(&sp, &sf) == nil && sp > 0 && sf > 0 {
					// Only cross-run whole-unit PASS + FAIL on an identical git tree excuses an unmarked failure at unit
					// granularity; a single-run mix of <flakyFailure> (case A) + deterministic <failure> (case B) in the
					// same unit leaves sp == 0, sf == 1 so case B is never falsely excused.
					flakyOnTree[u] = fmt.Sprintf("passed and failed on identical git tree %s", shortTree)
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return flakyOnTree, nil
}

// LoadUnitDurations returns the historical median duration (seconds) for each recorded test unit in stateDir, or nil
// when <stateDir>/audit_history.sqlite does not exist.
func LoadUnitDurations(stateDir string) map[string]float64 {
	db, err := openHistoryDB(stateDir, false)
	if err != nil || db == nil {
		return nil
	}
	defer db.Close()

	rows, err := db.Query(`SELECT unit, duration_sec FROM unit_durations ORDER BY unit, id DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	samples := map[string][]float64{}
	for rows.Next() {
		var u string
		var d float64
		if rows.Scan(&u, &d) == nil && u != "" && d > 0 && !math.IsNaN(d) && !math.IsInf(d, 0) {
			if len(samples[u]) < maxDurationSamples {
				samples[u] = append(samples[u], d)
			}
		}
	}
	if len(samples) == 0 {
		return nil
	}
	out := make(map[string]float64, len(samples))
	for u, xs := range samples {
		slices.Sort(xs)
		m := len(xs)
		if m%2 == 1 {
			out[u] = xs[m/2]
		} else {
			out[u] = (xs[m/2-1] + xs[m/2]) / 2
		}
	}
	return out
}

// LoadKnownFlakyUnits returns the set of test units that have ever flaked (passed+failed on an identical git tree or
// reported <flakyFailure>) in <stateDir>/audit_history.sqlite, or nil when no history file exists.
func LoadKnownFlakyUnits(stateDir string) map[string]bool {
	db, err := openHistoryDB(stateDir, false)
	if err != nil || db == nil {
		return nil
	}
	defer db.Close()

	rows, err := db.Query(`SELECT DISTINCT unit FROM unit_tree_outcomes WHERE saw_flaked > 0 OR (saw_pass > 0 AND saw_fail > 0)`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out map[string]bool
	for rows.Next() {
		var u string
		if rows.Scan(&u) == nil && u != "" {
			if out == nil {
				out = map[string]bool{}
			}
			out[u] = true
		}
	}
	return out
}
