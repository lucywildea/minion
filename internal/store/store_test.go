package store

import (
	"database/sql"
	"os"
	"testing"
	"time"
)

func TestStore(t *testing.T) {
	dbPath := "/tmp/minion_test_" + t.Name() + ".db"
	defer os.Remove(dbPath)

	s, err := InitStore(dbPath)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer s.Close()

	// Page hash
	h, err := s.GetPageHash("http://example.com", "test.yaml")
	if err != nil {
		t.Fatalf("GetPageHash (empty): %v", err)
	}
	if h != "" {
		t.Fatalf("expected empty hash, got %q", h)
	}

	err = s.UpdatePageHash("http://example.com", "test.yaml", "abc123")
	if err != nil {
		t.Fatalf("UpdatePageHash: %v", err)
	}

	h, err = s.GetPageHash("http://example.com", "test.yaml")
	if err != nil || h != "abc123" {
		t.Fatalf("GetPageHash: %q, %v", h, err)
	}

	// Discarded
	d, err := s.IsDiscarded("http://bad.com", "test.yaml")
	if err != nil || d {
		t.Fatalf("IsDiscarded (should be false): %v, %v", d, err)
	}

	err = s.MarkDiscarded("http://bad.com", "test.yaml")
	if err != nil {
		t.Fatalf("MarkDiscarded: %v", err)
	}

	d, err = s.IsDiscarded("http://bad.com", "test.yaml")
	if err != nil || !d {
		t.Fatalf("IsDiscarded (should be true): %v, %v", d, err)
	}

	// Minion status
	err = s.SetMinionStatus("test.yaml", true)
	if err != nil {
		t.Fatalf("SetMinionStatus: %v", err)
	}
	if !s.GetMinionStatus("test.yaml") {
		t.Fatal("GetMinionStatus should be true")
	}

	activeMinions, _ := s.GetActiveMinions()
	if !activeMinions["test.yaml"] {
		t.Fatal("GetActiveMinions should include test.yaml")
	}

	// Run queue
	err = s.QueueRun("test.yaml")
	if err != nil {
		t.Fatalf("QueueRun: %v", err)
	}
	queue, _ := s.GetRunQueue()
	if len(queue) != 1 || queue[0] != "test.yaml" {
		t.Fatalf("GetRunQueue: %v", queue)
	}
	err = s.DequeueRun("test.yaml")
	if err != nil {
		t.Fatalf("DequeueRun: %v", err)
	}

	// Abort queue
	err = s.QueueAbort("test.yaml")
	if err != nil {
		t.Fatalf("QueueAbort: %v", err)
	}
	abortQueue, _ := s.GetAbortQueue()
	if len(abortQueue) != 1 {
		t.Fatalf("GetAbortQueue: %v", abortQueue)
	}

	// Active jobs
	err = s.MarkJobActive("test.yaml")
	if err != nil {
		t.Fatalf("MarkJobActive: %v", err)
	}
	jobs, _ := s.GetActiveJobs()
	if !jobs["test.yaml"] {
		t.Fatal("GetActiveJobs should include test.yaml")
	}
	err = s.MarkJobDone("test.yaml")
	if err != nil {
		t.Fatalf("MarkJobDone: %v", err)
	}
	jobs, _ = s.GetActiveJobs()
	if jobs["test.yaml"] {
		t.Fatal("GetActiveJobs should NOT include test.yaml after MarkJobDone")
	}

	// Clear minion state
	deleted, err := s.ClearMinionState("test.yaml")
	if err != nil {
		t.Fatalf("ClearMinionState: %v", err)
	}
	if deleted == 0 {
		t.Fatal("expected some deleted records")
	}
}

// QueueRun must REFRESH the request time on re-queue: a stale timestamp
// let an operator's second ask expire inside the fresh boot's first tick
// and vanish silently (reviewer: retry-expired / retry-elapsed).
func TestQueueRunRefreshesRequestTime(t *testing.T) {
	dbPath := "/tmp/minion_test_" + t.Name() + ".db"
	defer os.Remove(dbPath)
	s, err := InitStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Seed an EXPIRED timestamp: an INSERT OR IGNORE implementation would
	// leave it untouched and still look "recent enough" to a loose check
	// (reviewer: the old assertion accepted timestamps up to a second old).
	seeded := time.Now().Add(-10 * time.Minute).Format(time.RFC3339Nano)
	if _, err := s.db.Exec("INSERT OR REPLACE INTO run_queue (minion_filename, requested_at) VALUES ('a.yaml', ?)", seeded); err != nil {
		t.Fatal(err)
	}
	if err := s.QueueRun("a.yaml"); err != nil {
		t.Fatal(err)
	}
	var at string
	if err := s.db.QueryRow("SELECT requested_at FROM run_queue WHERE minion_filename = 'a.yaml'").Scan(&at); err != nil {
		t.Fatal(err)
	}
	if at == seeded {
		t.Fatal("re-queue did not rewrite requested_at (INSERT OR IGNORE would do this)")
	}
	parsed, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(parsed) > 2*time.Second {
		t.Fatalf("requested_at was not refreshed to now: %s", at)
	}
}

// GetRunQueue must NOT discard by age: a frozen or briefly unreachable
// scheduler still has to execute the operator's explicit request when it
// returns (reviewer: crosschecks stalled). Freshness is the CLI's
// claim-window concern only.
func TestGetRunQueueKeepsAgedRows(t *testing.T) {
	dbPath := "/tmp/minion_test_" + t.Name() + ".db"
	defer os.Remove(dbPath)
	s, err := InitStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := time.Now().Add(-10 * time.Minute).Format(time.RFC3339Nano)
	if _, err := s.db.Exec("INSERT OR REPLACE INTO run_queue (minion_filename, requested_at) VALUES (?, ?)", "old.yaml", old); err != nil {
		t.Fatal(err)
	}
	queue, err := s.GetRunQueue()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, q := range queue {
		if q == "old.yaml" {
			found = true
		}
	}
	if !found {
		t.Fatalf("aged queued run was discarded by GetRunQueue: %v", queue)
	}
}

// Opening a database whose schema is already current must be read-only:
// with another writer holding a transaction, InitStore used to fail on
// SQLITE_BUSY from unconditional DDL (reviewer: contention/writer timeout).
func TestInitStoreReadOnlyWhenSchemaCurrent(t *testing.T) {
	dbPath := "/tmp/minion_test_" + t.Name() + ".db"
	defer os.Remove(dbPath)
	first, err := InitStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	first.Close()

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer raw.Exec("ROLLBACK")

	done := make(chan error, 1)
	go func() {
		s2, err := InitStore(dbPath)
		if err == nil {
			s2.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("InitStore failed while schema was current: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("InitStore blocked opening a current schema")
	}
}

// A migrated database that still carries an EMPTY legacy pet_state table
// must open read-only: the one-time backfill may only write when the old
// table actually has rows (reviewer: pet_state open took 9.7s under a
// held writer).
func TestInitStoreReadOnlyWithEmptyPetState(t *testing.T) {
	dbPath := "/tmp/minion_test_" + t.Name() + ".db"
	defer os.Remove(dbPath)
	first, err := InitStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.db.Exec("CREATE TABLE pet_state (minion_filename TEXT PRIMARY KEY, total_runs INTEGER, total_matches INTEGER, last_results INTEGER, last_errors INTEGER)"); err != nil {
		t.Fatal(err)
	}
	first.Close()

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer raw.Exec("ROLLBACK")

	start := time.Now()
	s2, err := InitStore(dbPath)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("InitStore failed with empty pet_state: %v", err)
	}
	s2.Close()
	if elapsed > time.Second {
		t.Fatalf("InitStore blocked %v on an empty pet_state table", elapsed)
	}
}
