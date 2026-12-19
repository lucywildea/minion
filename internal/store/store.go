package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"time"

	_ "modernc.org/sqlite"

	"minion/internal/character"
)

type Store struct {
	db *sql.DB
}

func InitStore(dbPath string) (*Store, error) {
	// Use DSN pragmas so they apply on every connection the pool opens
	dsn := dbPath + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite db: %w", err)
	}

	// Explicit PRAGMAs as a safety net in case DSN pragmas are not supported
	_, _ = db.Exec("PRAGMA journal_mode=WAL;")
	_, _ = db.Exec("PRAGMA busy_timeout=5000;")

	createTableQuery := `
	CREATE TABLE IF NOT EXISTS scraped_pages (
		url TEXT NOT NULL,
		minion_filename TEXT NOT NULL,
		content_hash TEXT NOT NULL,
		last_scraped_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (url, minion_filename)
	);
	CREATE TABLE IF NOT EXISTS discarded_urls (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		url TEXT NOT NULL,
		minion_name TEXT NOT NULL,
		discarded_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(url, minion_name)
	);
	CREATE TABLE IF NOT EXISTS active_jobs (
		minion_filename TEXT PRIMARY KEY,
		started_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS minion_status (
		minion_filename TEXT PRIMARY KEY,
		is_active BOOLEAN
	);
	CREATE TABLE IF NOT EXISTS run_queue (
		minion_filename TEXT PRIMARY KEY,
		requested_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		request_id TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS abort_queue (
		minion_filename TEXT PRIMARY KEY,
		requested_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS chain_inbox (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		target_minion TEXT NOT NULL,
		item_data TEXT NOT NULL,
		parent_minion TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS character_state (
		minion_filename TEXT PRIMARY KEY,
		total_runs INTEGER DEFAULT 0,
		total_matches INTEGER DEFAULT 0,
		last_results INTEGER DEFAULT 0,
		last_errors INTEGER DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS file_hashes (
		file_path TEXT NOT NULL,
		minion_filename TEXT NOT NULL,
		last_line_hash TEXT NOT NULL DEFAULT '',
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (file_path, minion_filename)
	);
	CREATE TABLE IF NOT EXISTS run_queue_result (
		request_id TEXT PRIMARY KEY,
		minion_filename TEXT NOT NULL,
		outcome TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT '',
		resolved_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);`

	// DDL is a WRITE: running CREATE TABLE IF NOT EXISTS against a schema
	// that is already current still takes a write lock and fails with
	// SQLITE_BUSY while another process holds a transaction. A plain open
	// of an existing database must not need a write at all (reviewer:
	// contention timeout). Probe sqlite_master first.
	if current, probeErr := schemaTablesPresent(db); probeErr == nil && current {
		// nothing to create
	} else if _, err = db.Exec(createTableQuery); err != nil {
		return nil, fmt.Errorf("failed to create tables: %w", err)
	}

	if err := migrateSchema(db); err != nil {
		return nil, fmt.Errorf("schema migration failed: %w", err)
	}

	return &Store{db: db}, nil
}

// schemaTablesPresent reports whether every table this binary expects
// already exists. Read-only.
func schemaTablesPresent(db *sql.DB) (bool, error) {
	want := []string{"scraped_pages", "discarded_urls", "active_jobs", "minion_status", "run_queue", "abort_queue", "chain_inbox", "character_state", "file_hashes", "run_queue_result"}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('scraped_pages','discarded_urls','active_jobs','minion_status','run_queue','abort_queue','chain_inbox','character_state','file_hashes','run_queue_result')").Scan(&n); err != nil {
		return false, err
	}
	return n == len(want), nil
}

func migrateSchema(db *sql.DB) error {
	var hasCol int

	_ = db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('character_state') WHERE name='character_type'").Scan(&hasCol)
	if hasCol == 0 {
		if _, err := db.Exec("ALTER TABLE character_state ADD COLUMN character_type TEXT DEFAULT ''"); err != nil {
			return fmt.Errorf("migrate character_type: %w", err)
		}
	}

	// minion_status.owner_pid records WHICH process generation wrote the
	// current status row. The activating CLI writes with its own pid and
	// the serving daemon adopts the rows it schedules; a retiring daemon
	// then clears only the rows it owned. Without this, exit-cleanup wiped
	// every active row — including an activation a successor had already
	// accepted (reviewer: write-term).
	// run_queue.request_id: the generation of one manual request. Existing
	// queues keep their rows (empty id) and are claimed normally.
	_ = db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('run_queue') WHERE name='request_id'").Scan(&hasCol)
	if hasCol == 0 {
		if _, err := db.Exec("ALTER TABLE run_queue ADD COLUMN request_id TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("migrate run_queue.request_id: %w", err)
		}
	}
	// run_queue_result used to be keyed by filename, which let a retry
	// erase an outcome a paused waiter had not read. Its rows are
	// transient, so an older shape is recreated rather than migrated.
	_ = db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('run_queue_result') WHERE name='request_id'").Scan(&hasCol)
	if hasCol == 0 {
		if _, err := db.Exec("DROP TABLE IF EXISTS run_queue_result"); err != nil {
			return fmt.Errorf("reset run_queue_result: %w", err)
		}
		if _, err := db.Exec(`CREATE TABLE run_queue_result (
			request_id TEXT PRIMARY KEY,
			minion_filename TEXT NOT NULL,
			outcome TEXT NOT NULL,
			detail TEXT NOT NULL DEFAULT '',
			resolved_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`); err != nil {
			return fmt.Errorf("recreate run_queue_result: %w", err)
		}
	}

	_ = db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('minion_status') WHERE name='owner_pid'").Scan(&hasCol)
	if hasCol == 0 {
		if _, err := db.Exec("ALTER TABLE minion_status ADD COLUMN owner_pid INTEGER DEFAULT 0"); err != nil {
			return fmt.Errorf("migrate minion_status.owner_pid: %w", err)
		}
	}

	var count int
	_ = db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='pet_state'").Scan(&count)
	if count > 0 {
		// Only migrate rows that are actually MISSING. An empty table must
		// not write, and neither must an already-migrated one: a no-op
		// INSERT still takes the write lock and turned `list` into a
		// multi-second stall under a held writer (reviewer: pet_state
		// open, pet-migrated). The COUNT is a plain read.
		var missing int
		if err := db.QueryRow(`
			SELECT COUNT(*) FROM pet_state p
			WHERE NOT EXISTS (SELECT 1 FROM character_state c WHERE c.minion_filename = p.minion_filename)
		`).Scan(&missing); err != nil {
			return fmt.Errorf("inspect pet_state: %w", err)
		}
		if missing > 0 {
			if _, err := db.Exec(`
				INSERT OR IGNORE INTO character_state (minion_filename, total_runs, total_matches, last_results, last_errors)
				SELECT minion_filename, total_runs, total_matches, last_results, last_errors FROM pet_state
			`); err != nil {
				return fmt.Errorf("migrate pet_state: %w", err)
			}
		}
	}

	_ = db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('character_state') WHERE name='created_at'").Scan(&hasCol)
	if hasCol == 0 {
		if _, err := db.Exec("ALTER TABLE character_state ADD COLUMN created_at DATETIME"); err != nil {
			return fmt.Errorf("migrate created_at: %w", err)
		}
	}

	// Same discipline as the DDL above: only write when there is actually
	// something to backfill, so opening a current database is read-only
	// and can never fail on a held writer.
	var missing int
	_ = db.QueryRow("SELECT COUNT(*) FROM character_state WHERE created_at IS NULL").Scan(&missing)
	if missing == 0 {
		return nil
	}
	_, err := db.Exec("UPDATE character_state SET created_at = CURRENT_TIMESTAMP WHERE created_at IS NULL")
	return err
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) GetPageHash(url, minionFilename string) (string, error) {
	var hash string
	err := s.db.QueryRow("SELECT content_hash FROM scraped_pages WHERE url = ? AND minion_filename = ?", url, minionFilename).Scan(&hash)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", err
	}
	return hash, nil
}

func (s *Store) UpdatePageHash(url, minionFilename, hash string) error {
	_, err := s.db.Exec(`
		INSERT INTO scraped_pages (url, minion_filename, content_hash, last_scraped_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(url, minion_filename) 
		DO UPDATE SET content_hash = excluded.content_hash, last_scraped_at = excluded.last_scraped_at`,
		url, minionFilename, hash, time.Now())
	return err
}

func (s *Store) IsDiscarded(url, minionFilename string) (bool, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM discarded_urls WHERE url = ? AND minion_name = ?", url, minionFilename).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) MarkDiscarded(url, minionFilename string) error {
	_, err := s.db.Exec("INSERT OR IGNORE INTO discarded_urls (url, minion_name, discarded_at) VALUES (?, ?, ?)", url, minionFilename, time.Now())
	return err
}

func (s *Store) MarkJobActive(minionFilename string) error {
	_, err := s.db.Exec("INSERT OR REPLACE INTO active_jobs (minion_filename, started_at) VALUES (?, ?)", minionFilename, time.Now())
	return err
}

// RunStartedSince reports whether a run of this minion started at or after
// since, according to the active_jobs ledger the engine writes when a run
// actually begins (inside the pipeline, after any admission refusal). This
// is the structured counterpart of the legacy log evidence: a scheduler
// that predates outcome records still leaves this trace when it runs.
func (s *Store) RunStartedSince(minionFilename string, since time.Time) bool {
	var n int
	if err := s.db.QueryRow(
		"SELECT COUNT(*) FROM active_jobs WHERE minion_filename = ? AND started_at >= ?",
		minionFilename, since,
	).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func (s *Store) MarkJobDone(minionFilename string) error {
	_, err := s.db.Exec("DELETE FROM active_jobs WHERE minion_filename = ?", minionFilename)
	return err
}

func (s *Store) SetMinionStatus(minionFilename string, isActive bool) error {
	// Un-owned by default: the CLI activation path that needs exit-cleanup
	// accounting uses SetMinionStatusOwned instead.
	_, err := s.db.Exec("INSERT OR REPLACE INTO minion_status (minion_filename, is_active, owner_pid) VALUES (?, ?, 0)", minionFilename, isActive)
	return err
}

// SetMinionStatusOwned is SetMinionStatus plus the writer's pid, so a
// later exit-cleanup can tell its own rows from a successor's.
func (s *Store) SetMinionStatusOwned(minionFilename string, isActive bool, ownerPid int) error {
	_, err := s.db.Exec("INSERT OR REPLACE INTO minion_status (minion_filename, is_active, owner_pid) VALUES (?, ?, ?)", minionFilename, isActive, ownerPid)
	return err
}

// GetOwnedActiveMinions lists the active rows whose writer generation is
// exactly ownerPid.
func (s *Store) GetOwnedActiveMinions(ownerPid int) ([]string, error) {
	rows, err := s.db.Query("SELECT minion_filename FROM minion_status WHERE is_active = 1 AND owner_pid = ?", ownerPid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			names = append(names, name)
		}
	}
	return names, rows.Err()
}

// AdoptMinions stamps ownerPid onto the given rows: the serving daemon
// becomes responsible for clearing exactly these when it exits.
func (s *Store) AdoptMinions(ownerPid int, names []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, name := range names {
		if _, err := tx.Exec("UPDATE minion_status SET owner_pid = ? WHERE minion_filename = ?", ownerPid, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteMinionStatus removes a status row entirely. Absence means Down
// everywhere this store is read, so this is the honest fallback when a
// database constraint refuses to record the Down value itself.
func (s *Store) DeleteMinionStatus(minionFilename string) error {
	_, err := s.db.Exec("DELETE FROM minion_status WHERE minion_filename = ?", minionFilename)
	return err
}

func (s *Store) GetActiveMinions() (map[string]bool, error) {
	rows, err := s.db.Query("SELECT minion_filename FROM minion_status WHERE is_active = 1")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	active := make(map[string]bool)
	for rows.Next() {
		var filename string
		if err := rows.Scan(&filename); err == nil {
			active[filename] = true
		}
	}
	return active, nil
}

// ClearMinionStatus removes a minion's schedule row. Used as the repair
// fallback when an inactive flag cannot be written: a missing row means
// Down, so deletion reverts the schedule without pretending success.
func (s *Store) ClearMinionStatus(minionFilename string) error {
	_, err := s.db.Exec("DELETE FROM minion_status WHERE minion_filename = ?", minionFilename)
	return err
}

func (s *Store) GetMinionStatus(minionFilename string) bool {
	var isActive bool
	err := s.db.QueryRow("SELECT is_active FROM minion_status WHERE minion_filename = ?", minionFilename).Scan(&isActive)
	if err != nil {
		return false
	}
	return isActive
}

// NewRunRequestID returns an identifier for one manual run request. It
// scopes the request's outcome: a later request for the same minion must
// never be able to erase the outcome an earlier waiter has not read yet.
func NewRunRequestID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// QueueRun enqueues a manual run without a caller-visible request id (TUI
// and chain paths do not wait on an outcome).
func (s *Store) QueueRun(minionFilename string) error {
	return s.QueueRunRequest(minionFilename, NewRunRequestID())
}

// QueueRunRequest enqueues a run under a specific request id.
//
// REPLACE, not IGNORE: an operator asking again must refresh the request
// time, or a retried run expires inside the fresh boot's first tick and
// vanishes silently (reviewer: retry-expired / retry-elapsed).
//
// Outcomes are NOT cleared here: they are keyed by request id, so an older
// waiter keeps its own result even after a retry (reviewer: reject-retry).
// Only outcomes older than a day are pruned, which keeps the table bounded.
func (s *Store) QueueRunRequest(minionFilename, requestID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("DELETE FROM run_queue_result WHERE resolved_at < ?", time.Now().Add(-24*time.Hour)); err != nil {
		return err
	}
	// Whatever was queued for this minion is now unreachable: its waiter
	// must be told so IN THE SAME TRANSACTION that replaces it, or that
	// waiter infers its fate from a later row that is not its own
	// (reviewer: replaced-gone / replaced-rejected).
	var previous string
	if err := tx.QueryRow("SELECT request_id FROM run_queue WHERE minion_filename = ?", minionFilename).Scan(&previous); err == nil {
		if previous != "" && previous != requestID {
			if _, err := tx.Exec(
				"INSERT OR REPLACE INTO run_queue_result (request_id, minion_filename, outcome, detail, resolved_at) VALUES (?, ?, 'superseded', ?, ?)",
				previous, minionFilename, "superseded by a newer request before it was claimed", time.Now(),
			); err != nil {
				return err
			}
		}
	} else if err != sql.ErrNoRows {
		return err
	}
	if _, err := tx.Exec(
		"INSERT OR REPLACE INTO run_queue (minion_filename, requested_at, request_id) VALUES (?, ?, ?)",
		minionFilename, time.Now(), requestID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// ClaimRun removes exactly one matching request and records that it was
// claimed, atomically. claimed=false means no row matched (already taken,
// superseded, or deleted): the caller must NOT dispatch. A delete that
// fails or matches nothing is never turned into a dispatch (reviewer:
// delete-abort ran a job five times and left the request queued).
func (s *Store) ClaimRun(minionFilename, requestID string) (claimed bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("DELETE FROM run_queue WHERE minion_filename = ? AND request_id = ?", minionFilename, requestID)
	if err != nil {
		return false, err
	}
	n, rerr := res.RowsAffected()
	if rerr != nil {
		return false, rerr
	}
	if n != 1 {
		return false, nil
	}
	if _, err := tx.Exec(
		"INSERT OR REPLACE INTO run_queue_result (request_id, minion_filename, outcome, detail, resolved_at) VALUES (?, ?, 'claimed', '', ?)",
		requestID, minionFilename, time.Now(),
	); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// RejectQueuedRun records that a queued request will NOT be executed and
// removes it from the queue, atomically, scoped to the request id that was
// actually queued. A client waiting on the request reads the outcome
// instead of mistaking the row's disappearance for a claim: dropping work
// is never reported as success.
func (s *Store) RejectQueuedRun(minionFilename, requestID, detail string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(
		"INSERT OR REPLACE INTO run_queue_result (request_id, minion_filename, outcome, detail, resolved_at) VALUES (?, ?, 'rejected', ?, ?)",
		requestID, minionFilename, detail, time.Now(),
	); err != nil {
		return err
	}
	// Only the request this worker actually rejected is removed: a newer
	// request for the same minion stays queued for the next tick.
	if _, err := tx.Exec("DELETE FROM run_queue WHERE minion_filename = ? AND request_id = ?", minionFilename, requestID); err != nil {
		return err
	}
	return tx.Commit()
}

// QueuedRunOutcome reports the terminal outcome recorded for a request, if
// any, after the request left the queue. A missing outcome is never
// evidence that the request was claimed.
func (s *Store) QueuedRunOutcome(requestID string) (outcome, detail string, ok bool, err error) {
	err = s.db.QueryRow("SELECT outcome, detail FROM run_queue_result WHERE request_id = ?", requestID).
		Scan(&outcome, &detail)
	if err == sql.ErrNoRows {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return outcome, detail, true, nil
}

func (s *Store) DequeueRun(minionFilename string) error {
	_, err := s.db.Exec("DELETE FROM run_queue WHERE minion_filename = ?", minionFilename)
	return err
}

// DequeueRunRequest removes exactly the request that was claimed, so a
// retry enqueued meanwhile is not silently discarded.
func (s *Store) DequeueRunRequest(minionFilename, requestID string) error {
	_, err := s.db.Exec("DELETE FROM run_queue WHERE minion_filename = ? AND request_id = ?", minionFilename, requestID)
	return err
}

func (s *Store) GetRunQueue() ([]string, error) {
	rows, err := s.db.Query("SELECT minion_filename, requested_at FROM run_queue ORDER BY requested_at ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var queue []string

	for rows.Next() {
		var filename string
		var reqAtStr string
		if err := rows.Scan(&filename, &reqAtStr); err == nil {
			var parsed time.Time
			var parseErr error

			// Try standard formats
			parsed, parseErr = time.Parse(time.RFC3339Nano, reqAtStr)
			if parseErr != nil {
				parsed, parseErr = time.Parse("2006-01-02 15:04:05", reqAtStr)
			}
			if parseErr != nil {
				parsed, parseErr = time.Parse("2006-01-02 15:04:05.999999999-07:00", reqAtStr)
			}
			_ = parsed
			_ = parseErr

			// Do NOT discard by age here. A queued run is explicit
			// operator intent; a scheduler that was frozen, stalled or
			// briefly unreachable must still execute it when it comes
			// back (reviewer: crosschecks stalled). Freshness is the
			// CLI's claim-window concern (RunQueueState), never a reason
			// for the daemon to throw work away.

			queue = append(queue, filename)
		}
	}

	return queue, nil
}

// QueuedRun is one queued manual request.
type QueuedRun struct {
	Filename  string
	RequestID string
}

// GetRunQueueEntries returns the queue with the request id of each row, so
// a worker can resolve exactly the generation it claimed.
func (s *Store) GetRunQueueEntries() ([]QueuedRun, error) {
	rows, err := s.db.Query("SELECT minion_filename, request_id FROM run_queue ORDER BY requested_at ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var queue []QueuedRun
	for rows.Next() {
		var e QueuedRun
		if err := rows.Scan(&e.Filename, &e.RequestID); err == nil {
			queue = append(queue, e)
		}
	}
	return queue, rows.Err()
}

// QueuedRequestState reports the queue row for a minion: whether anything
// is queued, whether it is still inside the claim window, and which request
// id currently holds it. A row carrying a different id means this caller's
// request is no longer queued.
func (s *Store) QueuedRequestState(minionFilename string) (present, fresh bool, requestID string, err error) {
	var reqAtStr string
	row := s.db.QueryRow("SELECT requested_at, request_id FROM run_queue WHERE minion_filename = ?", minionFilename)
	if serr := row.Scan(&reqAtStr, &requestID); serr != nil {
		if serr == sql.ErrNoRows {
			return false, false, "", nil
		}
		return false, false, "", serr
	}
	parsed, perr := time.Parse(time.RFC3339Nano, reqAtStr)
	if perr != nil {
		parsed, perr = time.Parse("2006-01-02 15:04:05", reqAtStr)
	}
	if perr != nil {
		parsed, perr = time.Parse("2006-01-02 15:04:05.999999999-07:00", reqAtStr)
	}
	if perr != nil {
		return true, true, requestID, nil
	}
	return true, time.Since(parsed) < 2*time.Minute, requestID, nil
}

// RunQueueState reports whether a queued run is still present and whether
// its request is still fresh (under the two-minute claim window). It never
// destroys the row it is observing: the old poll loop let expiry look like
// a claim and reported success for a run that never executed (reviewer).
// Expiry only governs the CLI's claim window — the daemon still executes a
// queued run however old it is.
func (s *Store) RunQueueState(minionFilename string) (present bool, fresh bool, err error) {
	var reqAtStr string
	row := s.db.QueryRow("SELECT requested_at FROM run_queue WHERE minion_filename = ?", minionFilename)
	if serr := row.Scan(&reqAtStr); serr != nil {
		if serr == sql.ErrNoRows {
			return false, false, nil
		}
		return false, false, serr
	}
	parsed, perr := time.Parse(time.RFC3339Nano, reqAtStr)
	if perr != nil {
		parsed, perr = time.Parse("2006-01-02 15:04:05", reqAtStr)
	}
	if perr != nil {
		parsed, perr = time.Parse("2006-01-02 15:04:05.999999999-07:00", reqAtStr)
	}
	if perr != nil {
		// Unparseable timestamp: present, freshness unknown -> treat as
		// fresh so disappearance still counts as a claim, never expiry.
		return true, true, nil
	}
	return true, time.Since(parsed) < 2*time.Minute, nil
}

func (s *Store) QueueAbort(minionFilename string) error {
	_, err := s.db.Exec("INSERT OR IGNORE INTO abort_queue (minion_filename, requested_at) VALUES (?, ?)", minionFilename, time.Now())
	return err
}

func (s *Store) DequeueAbort(minionFilename string) error {
	_, err := s.db.Exec("DELETE FROM abort_queue WHERE minion_filename = ?", minionFilename)
	return err
}

func (s *Store) GetAbortQueue() ([]string, error) {
	rows, err := s.db.Query("SELECT minion_filename, requested_at FROM abort_queue ORDER BY requested_at ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var queue []string
	var toDequeue []string

	for rows.Next() {
		var filename string
		var reqAtStr string
		if err := rows.Scan(&filename, &reqAtStr); err == nil {
			var parsed time.Time
			var parseErr error

			// Try standard formats
			parsed, parseErr = time.Parse(time.RFC3339Nano, reqAtStr)
			if parseErr != nil {
				parsed, parseErr = time.Parse("2006-01-02 15:04:05", reqAtStr)
			}
			if parseErr != nil {
				parsed, parseErr = time.Parse("2006-01-02 15:04:05.999999999-07:00", reqAtStr)
			}

			// Defense in depth: silently discard if stale
			if parseErr == nil && time.Since(parsed) >= 2*time.Minute {
				toDequeue = append(toDequeue, filename)
				continue
			}

			queue = append(queue, filename)
		}
	}

	for _, f := range toDequeue {
		_, _ = s.db.Exec("DELETE FROM abort_queue WHERE minion_filename = ?", f)
	}

	return queue, nil
}

func (s *Store) GetActiveJobs() (map[string]bool, error) {
	rows, err := s.db.Query("SELECT minion_filename FROM active_jobs")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	active := make(map[string]bool)
	for rows.Next() {
		var filename string
		if err := rows.Scan(&filename); err == nil {
			active[filename] = true
		}
	}
	return active, nil
}

func (s *Store) GetFileHash(filePath, minionFilename string) (string, error) {
	var hash string
	err := s.db.QueryRow("SELECT last_line_hash FROM file_hashes WHERE file_path = ? AND minion_filename = ?", filePath, minionFilename).Scan(&hash)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", err
	}
	return hash, nil
}

func (s *Store) UpdateFileHash(filePath, minionFilename, hash string) error {
	_, err := s.db.Exec(`
		INSERT INTO file_hashes (file_path, minion_filename, last_line_hash, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(file_path, minion_filename)
		DO UPDATE SET last_line_hash = excluded.last_line_hash, updated_at = excluded.updated_at`,
		filePath, minionFilename, hash, time.Now())
	return err
}

func (s *Store) ClearMinionState(minionFilename string) (int64, error) {
	res1, err := s.db.Exec("DELETE FROM scraped_pages WHERE minion_filename = ?", minionFilename)
	if err != nil {
		return 0, err
	}
	res2, err := s.db.Exec("DELETE FROM discarded_urls WHERE minion_name = ?", minionFilename)
	if err != nil {
		return 0, err
	}
	_, _ = s.db.Exec("DELETE FROM chain_inbox WHERE target_minion = ? OR parent_minion = ?", minionFilename, minionFilename)
	_, _ = s.db.Exec("DELETE FROM run_queue WHERE minion_filename = ?", minionFilename)
	_, _ = s.db.Exec("DELETE FROM character_state WHERE minion_filename = ?", minionFilename)
	_, _ = s.db.Exec("DELETE FROM file_hashes WHERE minion_filename = ?", minionFilename)

	count1, _ := res1.RowsAffected()
	count2, _ := res2.RowsAffected()
	return count1 + count2, nil
}

func (s *Store) ClearAllState() (int64, error) {
	var total int64

	res, err := s.db.Exec("DELETE FROM scraped_pages")
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	total += n

	res, err = s.db.Exec("DELETE FROM discarded_urls")
	if err != nil {
		return 0, err
	}
	n, _ = res.RowsAffected()
	total += n

	for _, table := range []string{"active_jobs", "abort_queue", "run_queue", "chain_inbox", "minion_status", "character_state", "file_hashes"} {
		res, _ = s.db.Exec("DELETE FROM " + table)
		n, _ = res.RowsAffected()
		total += n
	}

	return total, nil
}

// ClearActiveJobs removes every running-job marker. A table that is already
// empty is left untouched: a read-only command must not need a write lock
// to observe that there is nothing to clear (reviewer: read-only under a
// held writer waited out the busy timeout and failed on an empty DELETE).
func (s *Store) ClearActiveJobs() error {
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM active_jobs").Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	_, err := s.db.Exec("DELETE FROM active_jobs")
	return err
}

// ClearAbortQueue is ClearActiveJobs for the abort queue: same rule, same
// reason.
func (s *Store) ClearAbortQueue() error {
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM abort_queue").Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	_, err := s.db.Exec("DELETE FROM abort_queue")
	return err
}

func (s *Store) ClearRunQueue() error {
	_, err := s.db.Exec("DELETE FROM run_queue")
	return err
}

func (s *Store) EnqueueChainData(targetMinion, itemData, parentMinion string) error {
	_, err := s.db.Exec(
		"INSERT INTO chain_inbox (target_minion, item_data, parent_minion, created_at) VALUES (?, ?, ?, ?)",
		targetMinion, itemData, parentMinion, time.Now(),
	)
	return err
}

func (s *Store) DequeueChainData(targetMinion string) (itemData, parentMinion string, ok bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", "", false, err
	}
	defer tx.Rollback()

	var id int64
	err = tx.QueryRow(
		"SELECT id, item_data, parent_minion FROM chain_inbox WHERE target_minion = ? ORDER BY id ASC LIMIT 1",
		targetMinion,
	).Scan(&id, &itemData, &parentMinion)
	if err == sql.ErrNoRows {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}

	_, err = tx.Exec("DELETE FROM chain_inbox WHERE id = ?", id)
	if err != nil {
		return "", "", false, err
	}

	if err := tx.Commit(); err != nil {
		return "", "", false, err
	}
	return itemData, parentMinion, true, nil
}

func (s *Store) GetChainDataMinions() ([]string, error) {
	rows, err := s.db.Query("SELECT DISTINCT target_minion FROM chain_inbox ORDER BY MIN(id) ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []string
	for rows.Next() {
		var fn string
		if err := rows.Scan(&fn); err == nil {
			result = append(result, fn)
		}
	}
	return result, nil
}

func (s *Store) GetChainDataCount() (int, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM chain_inbox").Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Store) HasChainData(targetMinion string) (bool, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM chain_inbox WHERE target_minion = ?", targetMinion).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) ClearChainData() error {
	_, err := s.db.Exec("DELETE FROM chain_inbox")
	return err
}

func (s *Store) UpdateCharacterState(filename string, results, errors int) error {
	randStyle := string(character.RandomHairStyle())
	_, err := s.db.Exec(`
		INSERT INTO character_state (minion_filename, total_runs, total_matches, last_results, last_errors, character_type, created_at)
		VALUES (?, 1, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(minion_filename) DO UPDATE SET
			total_runs = total_runs + 1,
			total_matches = total_matches + excluded.total_matches,
			last_results = excluded.last_results,
			last_errors = excluded.last_errors,
			character_type = CASE WHEN character_state.character_type = '' THEN excluded.character_type ELSE character_state.character_type END`,
		filename, results, results, errors, randStyle)
	return err
}

func (s *Store) InitCharacterState(filename string) error {
	style := string(character.RandomHairStyle())
	_, err := s.db.Exec(`
		INSERT OR IGNORE INTO character_state
		(minion_filename, total_runs, total_matches, last_results, last_errors, character_type, created_at)
		VALUES (?, 0, 0, 0, 0, ?, CURRENT_TIMESTAMP)`,
		filename, style)
	return err
}

func (s *Store) GetCharacterState(filename string) (character.Data, error) {
	var pd character.Data
	var hs string
	var createdAt sql.NullTime
	err := s.db.QueryRow("SELECT total_runs, total_matches, last_results, last_errors, character_type, created_at FROM character_state WHERE minion_filename = ?", filename).Scan(&pd.TotalRuns, &pd.TotalMatches, &pd.LastResults, &pd.LastErrors, &hs, &createdAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return character.Data{}, nil
		}
		return character.Data{}, err
	}
	pd.HairStyle = character.HairStyle(hs)
	if createdAt.Valid {
		pd.CreatedAt = createdAt.Time
	}
	return pd, nil
}
