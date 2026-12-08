package scancache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/model"

	_ "modernc.org/sqlite" // pure-Go driver, no cgo
)

// batchLookupSize is the chunk size for batched SQLite WHERE key IN (?,...) lookups in Prefetch.
const batchLookupSize = 500

// batchWriteSize is the chunk size for multi-row INSERT OR REPLACE upserts in Flush.
// 250 rows * 3 bind variables = 750 parameters, well below SQLite's 32,766 limit.
const batchWriteSize = 250

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	if n == 1 {
		return "?"
	}
	return strings.Repeat("?,", n-1) + "?"
}

func valuePairs(n int) string {
	if n <= 0 {
		return ""
	}
	if n == 1 {
		return "(?,?)"
	}
	return strings.Repeat("(?,?),", n-1) + "(?,?)"
}

func valueTriples(n int) string {
	if n <= 0 {
		return ""
	}
	if n == 1 {
		return "(?,?,?)"
	}
	return strings.Repeat("(?,?,?),", n-1) + "(?,?,?)"
}

// schemaVersion: change when the table layout or blob encoding changes.
// 2: scan.used (the day a row was last written or read) for pruning.
const schemaVersion = "2"

// maxIdleDays: a scan row not used for this many days is deleted (at most one prune pass per day). Rows are keyed by file
// content, so without pruning the store only grows: every blob ever scanned stays, and a cache persisted across CI runs
// (the action's `cache: true`) is saved bigger each time. A pruned row that is needed again is simply re-scanned.
const maxIdleDays = 30

// today returns the current day number (days since the Unix epoch); a variable so tests can move the clock.
var today = func() int64 { return time.Now().Unix() / 86400 }

const dbName = "scan.sqlite"

// dsn builds the connection string. Pragmas are set per connection via _pragma (modernc re-runs them for each new connection in the pool):
// WAL lets multiple processes read while one writes; synchronous=NORMAL is safe with WAL (at most the last transaction is lost on
// power loss, acceptable for a cache); busy_timeout waits for the lock instead of failing immediately; cache_size 64 MB per the 0a measurements (faster
// on insert); temp_store=MEMORY avoids temp-file disk I/O; journal_size_limit caps WAL growth at 64 MB; _txlock=immediate takes the write lock up front,
// avoiding SQLITE_BUSY_SNAPSHOT. busy_timeout comes first: the pragmas run in order, and switching a fresh file to WAL takes a
// lock that another process opening the same cache may hold.
func dsn(file string) string {
	q := url.Values{}
	for _, p := range []string{
		"busy_timeout(5000)",
		"journal_mode(WAL)",
		"synchronous(NORMAL)",
		"cache_size(-65536)",
		"temp_store(MEMORY)",
		"journal_size_limit(67108864)",
	} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	return "file:" + filepath.ToSlash(file) + "?" + q.Encode()
}

// coldDSN configures a private sibling temp database during initial creation or rebuild:
// no other connection can observe the temp file before atomic placement, so disabling
// journaling and fsync eliminates cold-setup overhead and leaves no -wal/-shm sidecars.
func coldDSN(file string) string {
	q := url.Values{}
	for _, p := range []string{
		"journal_mode(OFF)",
		"synchronous(OFF)",
		"cache_size(-65536)",
		"temp_store(MEMORY)",
	} {
		q.Add("_pragma", p)
	}
	return "file:" + filepath.ToSlash(file) + "?" + q.Encode()
}

type scanRow struct {
	key string
	res model.ScanResult
}

type linkRow struct {
	oid    string
	target string
}

// initColdDB creates a fresh schema+meta+links database in a sibling temp file using coldDSN,
// closes it cleanly (so no Windows file handles or -wal/-shm sidecars remain), and atomically
// places it at file. When replace is false, non-clobbering placement ensures racing creators
// never overwrite a database created by another process.
func initColdDB(file string, links []linkRow, replace bool) (placed bool, err error) {
	dir := filepath.Dir(file)
	f, err := os.CreateTemp(dir, ".scan.sqlite.tmp-*")
	if err != nil {
		return false, err
	}
	tmpPath := f.Name()
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(tmpPath)
		return false, cerr
	}
	defer func() {
		if !placed {
			_ = os.Remove(tmpPath)
			_ = os.Remove(tmpPath + "-wal")
			_ = os.Remove(tmpPath + "-shm")
			_ = os.Remove(tmpPath + "-journal")
		}
	}()

	db, err := sql.Open("sqlite", coldDSN(tmpPath))
	if err != nil {
		return false, err
	}
	db.SetMaxOpenConns(1)
	initErr := func() error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, q := range []string{
			`CREATE TABLE meta(k TEXT PRIMARY KEY, v TEXT) WITHOUT ROWID`,
			`INSERT INTO meta(k,v) VALUES('schema_version','` + schemaVersion + `'),('scanner_version','` + ScannerVersion + `')`,
			`CREATE TABLE scan(key TEXT PRIMARY KEY, result BLOB, used INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID`,
			`CREATE TABLE links(oid TEXT PRIMARY KEY, target TEXT) WITHOUT ROWID`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		if len(links) > 0 {
			if err := batchUpsertLinks(tx, links); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		// Place the file already in WAL mode (persisted in its header). Otherwise every process opening it converts it from
		// rollback mode, which needs an exclusive lock: two such connections holding shared locks deadlock, and SQLite returns
		// SQLITE_BUSY to one at once, without waiting for busy_timeout.
		var mode string
		if err := db.QueryRow(`PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
			return err
		}
		if !strings.EqualFold(mode, "wal") {
			return fmt.Errorf("scancache: cold database stayed in journal mode %q", mode)
		}
		return nil
	}()
	closeErr := db.Close()
	if initErr != nil {
		return false, initErr
	}
	if closeErr != nil {
		return false, closeErr
	}

	if !replace {
		if err := os.Link(tmpPath, file); err == nil {
			_ = os.Remove(tmpPath)
			placed = true
			return true, nil
		} else if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		// Fallback for filesystems without hardlink support.
		if _, err := os.Stat(file); err == nil {
			return false, nil
		}
	}
	if err := os.Rename(tmpPath, file); err != nil {
		return false, err
	}
	placed = true
	return true, nil
}

func readAllLinks(tx *sql.Tx) []linkRow {
	rows, err := tx.Query(`SELECT oid, target FROM links`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []linkRow
	for rows.Next() {
		var r linkRow
		if err := rows.Scan(&r.oid, &r.target); err != nil {
			return out
		}
		out = append(out, r)
	}
	return out
}

func noWALSidecars(file string) bool {
	_, walErr := os.Stat(file + "-wal")
	_, shmErr := os.Stat(file + "-shm")
	return errors.Is(walErr, os.ErrNotExist) && errors.Is(shmErr, os.ErrNotExist)
}

// Open opens (or creates) <dir>/scan.sqlite. Store errors do NOT make Open fail: the Cache degrades to memory-only with Warnings().
// A corrupt file is renamed to scan.sqlite.corrupt-<unix> and recreated. Returns an error only when dir is empty.
func Open(dir string) (*Cache, error) {
	if dir == "" {
		return nil, errors.New("scancache: empty directory")
	}
	c := New()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.warn("scancache: cannot create %s, using in-memory cache: %v", dir, err)
		return c, nil
	}
	file := filepath.Join(dir, dbName)
	err := c.attach(file)
	if err != nil && isCorrupt(err) {
		aside := file + ".corrupt-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		c.closeDB()
		if rerr := os.Rename(file, aside); rerr == nil {
			_ = os.Remove(file + "-wal")
			_ = os.Remove(file + "-shm")
			c.warn("scancache: cache is corrupt (%v), renamed to %s and recreated", err, filepath.Base(aside))
			err = c.attach(file)
		} else {
			c.warn("scancache: cache is corrupt and could not be renamed: %v", rerr)
		}
	}
	if err != nil {
		c.closeDB()
		c.warn("scancache: durable store unusable, using in-memory cache: %v", err)
	}
	return c, nil
}

// isCorrupt: the SQLite error says the file is not a DB / corrupt (CORRUPT=11, NOTADB=26).
func isCorrupt(err error) bool {
	s := err.Error()
	for _, sub := range []string{"SQLITE_CORRUPT", "SQLITE_NOTADB", "not a database", "malformed", "(26)", "(11)"} {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// attach opens the connection, checks/initializes the schema and prepares the read statements.
func (c *Cache) attach(file string) error {
	for attempt := 0; attempt < 3; attempt++ {
		fiBefore, statErr := os.Stat(file)
		if errors.Is(statErr, os.ErrNotExist) {
			// Best-effort offline cold-build temp DB; falls back cleanly to normal WAL open on any race or FS restriction.
			_, _ = initColdDB(file, nil, false)
			fiBefore, _ = os.Stat(file)
		}

		db, err := sql.Open("sqlite", dsn(file))
		if err != nil {
			return err
		}
		db.SetMaxOpenConns(8)
		c.db = db
		// Force a real open + read of the first page to surface a corrupt file early.
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT) WITHOUT ROWID`); err != nil {
			return err
		}
		tx, err := db.Begin() // immediate: serializes initialization across processes
		if err != nil {
			return err
		}

		// If another process atomically replaced file while we waited for tx, re-open the live inode.
		if fiBefore != nil {
			if fiNow, serr := os.Stat(file); serr == nil && !os.SameFile(fiBefore, fiNow) {
				_ = tx.Rollback()
				c.closeDB()
				continue
			}
		}

		var sv, scv string
		_ = tx.QueryRow(`SELECT v FROM meta WHERE k='schema_version'`).Scan(&sv)
		_ = tx.QueryRow(`SELECT v FROM meta WHERE k='scanner_version'`).Scan(&scv)
		if sv != schemaVersion || scv != ScannerVersion {
			// On first attempt, try an offline cold-build rebuild into a sibling temp file to reclaim old pages cleanly.
			// If another process has file open (-wal/-shm remain after close, or rename fails on Windows), fall back to in-place rebuild.
			if attempt == 0 {
				links := readAllLinks(tx)
				_ = tx.Rollback()
				c.closeDB()
				if noWALSidecars(file) {
					_, _ = initColdDB(file, links, true)
				}
				continue
			}
			// Fallback in-place rebuild inside the immediate transaction.
			rebuildErr := func() error {
				for _, q := range []string{
					`DROP TABLE IF EXISTS scan`,
					`CREATE TABLE scan(key TEXT PRIMARY KEY, result BLOB, used INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID`,
					`DELETE FROM meta`,
					`INSERT INTO meta(k,v) VALUES('schema_version','` + schemaVersion + `'),('scanner_version','` + ScannerVersion + `')`,
				} {
					if _, err := tx.Exec(q); err != nil {
						return err
					}
				}
				return nil
			}()
			if rebuildErr != nil {
				_ = tx.Rollback()
				return rebuildErr
			}
		}
		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			return err
		}
		// Touch the scan table to make sure it is readable (catches page corruption).
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM (SELECT 1 FROM scan LIMIT 1)`).Scan(&n); err != nil {
			return err
		}
		c.get, err = db.Prepare(`SELECT result, used FROM scan WHERE key=?`)
		if err != nil {
			return err
		}
		c.getBatch, err = db.Prepare(`SELECT key, result, used FROM scan WHERE key IN (` + placeholders(batchLookupSize) + `)`)
		if err != nil {
			return err
		}
		// Symbolic-link targets by blob OID: content-addressed, kept across scanner versions.
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS links(oid TEXT PRIMARY KEY, target TEXT) WITHOUT ROWID`); err != nil {
			return err
		}
		c.getLink, err = db.Prepare(`SELECT target FROM links WHERE oid=?`)
		return err
	}
	return errors.New("scancache: exceeded attach retries")
}

func (c *Cache) closeDB() {
	if c.get != nil {
		c.get.Close()
		c.get = nil
	}
	if c.getBatch != nil {
		c.getBatch.Close()
		c.getBatch = nil
	}
	if c.getLink != nil {
		c.getLink.Close()
		c.getLink = nil
	}
	if c.db != nil {
		c.db.Close()
		c.db = nil
	}
}

// lookupBatch loads any present keys from the durable store into c.m in chunks of batchLookupSize.
// Corrupt rows are skipped with a warning (left as misses so scanning overwrites them); DB errors degrade to memory-only.
func (c *Cache) lookupBatch(ctx context.Context, keys []string) {
	if len(keys) == 0 {
		return
	}
	c.mu.Lock()
	db := c.db
	batchStmt := c.getBatch
	c.mu.Unlock()
	if db == nil {
		return
	}
	type loadedRow struct {
		key  string
		res  model.ScanResult
		used int64
	}
	args := make([]any, batchLookupSize)
	loaded := make([]loadedRow, 0, min(len(keys), batchLookupSize))
	var corrupt []error

	for i := 0; i < len(keys); i += batchLookupSize {
		if ctx.Err() != nil {
			return
		}
		chunk := keys[i:min(i+batchLookupSize, len(keys))]
		for j, k := range chunk {
			args[j] = k
		}
		var (
			rows *sql.Rows
			err  error
		)
		if len(chunk) == batchLookupSize && batchStmt != nil {
			rows, err = batchStmt.QueryContext(ctx, args...)
		} else {
			q := `SELECT key, result, used FROM scan WHERE key IN (` + placeholders(len(chunk)) + `)`
			rows, err = db.QueryContext(ctx, q, args[:len(chunk)]...)
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			c.mu.Lock()
			c.disableDB(err)
			c.mu.Unlock()
			return
		}
		loaded = loaded[:0]
		corrupt = corrupt[:0]
		var scanErr error
		for rows.Next() {
			var k string
			var blob []byte
			var used int64
			if err := rows.Scan(&k, &blob, &used); err != nil {
				scanErr = err
				break
			}
			r, derr := decode(blob)
			if derr != nil {
				corrupt = append(corrupt, derr)
				continue
			}
			loaded = append(loaded, loadedRow{key: k, res: r, used: used})
		}
		rerr := rows.Err()
		_ = rows.Close()
		if scanErr != nil {
			rerr = scanErr
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return
			}
			c.mu.Lock()
			c.disableDB(rerr)
			c.mu.Unlock()
			return
		}
		if len(loaded) > 0 || len(corrupt) > 0 {
			day := today()
			c.mu.Lock()
			for _, derr := range corrupt {
				c.warn("scancache: skipping corrupt cache row: %v", derr)
			}
			for _, row := range loaded {
				c.m[row.key] = row.res
				if row.used < day {
					c.touched[row.key] = struct{}{}
				}
			}
			c.mu.Unlock()
		}
	}
}

// disableDB degrades to memory-only (call while holding c.mu).
func (c *Cache) disableDB(err error) {
	if c.db == nil {
		return
	}
	c.warn("scancache: durable store error, switching to memory-only: %v", err)
	c.closeDB()
}

func batchUpsertScan(tx *sql.Tx, rows []scanRow, day int64) error {
	if len(rows) == 0 {
		return nil
	}
	// Primary-key order appends sequentially into the WITHOUT ROWID B-tree.
	slices.SortFunc(rows, func(a, b scanRow) int { return strings.Compare(a.key, b.key) })

	var fullStmt *sql.Stmt
	if len(rows) >= batchWriteSize {
		var err error
		fullStmt, err = tx.Prepare(`INSERT OR REPLACE INTO scan(key,result,used) VALUES ` + valueTriples(batchWriteSize))
		if err != nil {
			return err
		}
		defer fullStmt.Close()
	}
	args := make([]any, min(len(rows), batchWriteSize)*3)
	for i := 0; i < len(rows); i += batchWriteSize {
		chunk := rows[i:min(i+batchWriteSize, len(rows))]
		for j, r := range chunk {
			args[j*3] = r.key
			args[j*3+1] = encode(r.res)
			args[j*3+2] = day
		}
		if len(chunk) == batchWriteSize && fullStmt != nil {
			if _, err := fullStmt.Exec(args...); err != nil {
				return err
			}
		} else {
			q := `INSERT OR REPLACE INTO scan(key,result,used) VALUES ` + valueTriples(len(chunk))
			if _, err := tx.Exec(q, args[:len(chunk)*3]...); err != nil {
				return err
			}
		}
	}
	return nil
}

func batchUpsertLinks(tx *sql.Tx, links []linkRow) error {
	if len(links) == 0 {
		return nil
	}
	slices.SortFunc(links, func(a, b linkRow) int { return strings.Compare(a.oid, b.oid) })

	var fullStmt *sql.Stmt
	if len(links) >= batchWriteSize {
		var err error
		fullStmt, err = tx.Prepare(`INSERT OR REPLACE INTO links(oid,target) VALUES ` + valuePairs(batchWriteSize))
		if err != nil {
			return err
		}
		defer fullStmt.Close()
	}
	args := make([]any, min(len(links), batchWriteSize)*2)
	for i := 0; i < len(links); i += batchWriteSize {
		chunk := links[i:min(i+batchWriteSize, len(links))]
		for j, r := range chunk {
			args[j*2] = r.oid
			args[j*2+1] = r.target
		}
		if len(chunk) == batchWriteSize && fullStmt != nil {
			if _, err := fullStmt.Exec(args...); err != nil {
				return err
			}
		} else {
			q := `INSERT OR REPLACE INTO links(oid,target) VALUES ` + valuePairs(len(chunk))
			if _, err := tx.Exec(q, args[:len(chunk)*2]...); err != nil {
				return err
			}
		}
	}
	return nil
}

// Flush writes all new results to the store in ONE transaction using batched multi-row upserts,
// marks the rows read from the store as used today, and, at most once a day, deletes the rows not used for maxIdleDays.
// Does nothing without a store. Write errors become warnings only.
func (c *Cache) Flush() error {
	c.mu.Lock()
	if c.db == nil || len(c.dirty) == 0 && len(c.newLinks) == 0 && len(c.touched) == 0 {
		c.mu.Unlock()
		return nil
	}
	db := c.db
	rows := make([]scanRow, 0, len(c.dirty))
	for k := range c.dirty {
		rows = append(rows, scanRow{key: k, res: c.m[k]})
	}
	links := make([]linkRow, 0, len(c.newLinks))
	for k := range c.newLinks {
		links = append(links, linkRow{oid: k, target: c.links[k]})
	}
	touched := make([]string, 0, len(c.touched))
	for k := range c.touched {
		if _, ok := c.dirty[k]; !ok {
			touched = append(touched, k)
		}
	}
	c.dirty = map[string]struct{}{}
	c.newLinks = map[string]struct{}{}
	c.touched = map[string]struct{}{}
	c.mu.Unlock()

	day := today()
	err := func() error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := batchUpsertScan(tx, rows, day); err != nil {
			return err
		}
		if len(touched) > 0 {
			us, err := tx.Prepare(`UPDATE scan SET used=? WHERE key=?`)
			if err != nil {
				return err
			}
			defer us.Close()
			for _, k := range touched {
				if _, err := us.Exec(day, k); err != nil {
					return err
				}
			}
		}
		if err := batchUpsertLinks(tx, links); err != nil {
			return err
		}
		var last string
		_ = tx.QueryRow(`SELECT v FROM meta WHERE k='last_prune'`).Scan(&last)
		if last != strconv.FormatInt(day, 10) {
			if _, err := tx.Exec(`DELETE FROM scan WHERE used < ?`, day-maxIdleDays); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(k,v) VALUES('last_prune',?)`, strconv.FormatInt(day, 10)); err != nil {
				return err
			}
		}
		return tx.Commit()
	}()
	if err != nil {
		c.mu.Lock()
		c.warn("scancache: cache write failed (ignored): %v", err)
		c.mu.Unlock()
	}
	return nil
}

// Close flushes, then closes the store. The Cache remains usable as memory-only after Close.
func (c *Cache) Close() error {
	_ = c.Flush()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeDB()
	return nil
}

// loadAll loads the whole store into the map (only for measurement against per-key lookup; not the default).
func (c *Cache) loadAll() (int, error) {
	c.mu.Lock()
	db := c.db
	c.mu.Unlock()
	if db == nil {
		return 0, errors.New("no store")
	}
	rows, err := db.Query(`SELECT key, result FROM scan`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var k string
		var b []byte
		if err := rows.Scan(&k, &b); err != nil {
			return n, err
		}
		r, err := decode(b)
		if err != nil {
			continue
		}
		c.mu.Lock()
		c.m[k] = r
		c.mu.Unlock()
		n++
	}
	return n, rows.Err()
}
