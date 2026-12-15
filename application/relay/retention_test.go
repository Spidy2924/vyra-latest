package relay

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/unblink/unblink/relay/cv"
)

// retentionFixture builds a relay-shaped object with a real database, a real
// snapshot directory, old and new events, and an evidence lock.
type retentionFixture struct {
	relay       *Relay
	db          *sql.DB
	snapshotDB  string
	agentID     string
	oldEvent    string
	newEvent    string
	lockedEvent string
	lockedSnap  string
	oldSnap     string
	newSnap     string
}

func newRetentionFixture(t *testing.T) *retentionFixture {
	t.Helper()
	dir := t.TempDir()
	database, err := NewDatabase(filepath.Join(dir, "retention.db"))
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	snapDir := filepath.Join(dir, "snapshots")
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		t.Fatalf("mkdir snapshots: %v", err)
	}

	// A user and an agent, so the events satisfy their foreign keys.
	if _, err := database.Exec(
		"INSERT INTO users (email, password_hash, name) VALUES ('a@b.c', 'x', 'Tester')"); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	var userID int64
	if err := database.QueryRow("SELECT id FROM users WHERE email = 'a@b.c'").Scan(&userID); err != nil {
		t.Fatalf("user id: %v", err)
	}
	agents := NewAgentTable(database.DB)
	agent, err := agents.CreateAgent("PPE Detection", "test", "vyra/ppe_detection", nil, userID)
	if err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	f := &retentionFixture{db: database.DB, agentID: agent.ID, snapshotDB: snapDir}
	old := time.Now().AddDate(0, 0, -40)
	fresh := time.Now()

	insertEvent := func(id string, at time.Time) {
		if _, err := database.Exec(
			`INSERT INTO agent_events (id, agent_id, data, metadata, created_at) VALUES (?, ?, '{}', '{}', ?)`,
			id, agent.ID, at); err != nil {
			t.Fatalf("insert event %s: %v", id, err)
		}
	}
	insertSighting := func(id, eventID, snapshot string, at time.Time) {
		if _, err := database.Exec(
			`INSERT INTO person_sightings (id, user_id, global_person_id, event_id, snapshot_path, created_at)
			 VALUES (?, ?, 'unknown:test', ?, ?, ?)`, id, userID, eventID, snapshot, at); err != nil {
			t.Fatalf("insert sighting %s: %v", id, err)
		}
	}

	f.oldEvent = "evt-old"
	f.newEvent = "evt-new"
	f.lockedEvent = "evt-locked"
	insertEvent(f.oldEvent, old)
	insertEvent(f.newEvent, fresh)
	insertEvent(f.lockedEvent, old)

	oldDay := old.Format("2006-01-02")
	today := fresh.Format("2006-01-02")
	f.oldSnap = oldDay + "/snapshot_old.jpg"
	f.lockedSnap = oldDay + "/snapshot_locked.jpg"
	f.newSnap = today + "/snapshot_new.jpg"
	for _, rel := range []string{f.oldSnap, f.lockedSnap, f.newSnap} {
		full := filepath.Join(snapDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte("jpeg-bytes"), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	insertSighting("sight-old", f.oldEvent, f.oldSnap, old)
	insertSighting("sight-locked", f.lockedEvent, f.lockedSnap, old)
	insertSighting("sight-new", f.newEvent, f.newSnap, fresh)

	// An evidence lock (no expiry) over the locked sighting.
	if _, err := database.Exec(
		`INSERT INTO timeline_evidence_locks (id, user_id, title, case_id, moment_ids_json, expires_at, created_at)
		 VALUES ('lock-1', ?, 'Case 42', '', '["sight-locked"]', NULL, ?)`, userID, fresh); err != nil {
		t.Fatalf("insert evidence lock: %v", err)
	}

	f.relay = &Relay{
		db:              database,
		snapshotManager: cv.NewSnapshotManager(snapDir),
	}
	return f
}

func (f *retentionFixture) exists(t *testing.T, rel string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(f.snapshotDB, rel))
	return err == nil
}

func (f *retentionFixture) countEvents(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM agent_events").Scan(&n); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}

func (f *retentionFixture) countSightings(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM person_sightings").Scan(&n); err != nil {
		t.Fatalf("count sightings: %v", err)
	}
	return n
}

func TestRetentionSweepRemovesOldAndKeepsLocked(t *testing.T) {
	f := newRetentionFixture(t)
	svc := NewRetentionService(f.relay, RetentionConfig{
		Enabled:         true,
		SnapshotDays:    7,
		EventDays:       30,
		AlertRecordDays: 30,
		SweepInterval:   time.Hour,
	})

	result, err := svc.Sweep()
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	// One old event and one old unlocked snapshot go; the locked pair stays.
	if result.EventsRemoved != 1 {
		t.Fatalf("events removed = %d, want 1", result.EventsRemoved)
	}
	if result.SightingsRemoved != 1 {
		t.Fatalf("sightings removed = %d, want 1", result.SightingsRemoved)
	}
	if result.SnapshotsRemoved != 1 {
		t.Fatalf("snapshots removed = %d, want 1", result.SnapshotsRemoved)
	}
	if result.ProtectedEvents != 1 || result.ProtectedSnapshots != 1 {
		t.Fatalf("protected = %d events / %d snapshots, want 1/1", result.ProtectedEvents, result.ProtectedSnapshots)
	}

	if f.exists(t, f.oldSnap) {
		t.Error("old unlocked snapshot was not removed")
	}
	if !f.exists(t, f.lockedSnap) {
		t.Error("locked snapshot was deleted; evidence must survive retention")
	}
	if !f.exists(t, f.newSnap) {
		t.Error("fresh snapshot was deleted")
	}

	var lockedEvent int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM agent_events WHERE id = ?", f.lockedEvent).Scan(&lockedEvent); err != nil {
		t.Fatalf("query locked event: %v", err)
	}
	if lockedEvent != 1 {
		t.Error("the event behind an evidence lock was deleted")
	}
	if got := f.countEvents(t); got != 2 {
		t.Fatalf("events left = %d, want 2 (new + locked)", got)
	}
	if got := f.countSightings(t); got != 2 {
		t.Fatalf("sightings left = %d, want 2 (new + locked)", got)
	}
}

func TestRetentionExpiredLockDoesNotProtect(t *testing.T) {
	f := newRetentionFixture(t)
	// Expire the lock.
	if _, err := f.db.Exec("UPDATE timeline_evidence_locks SET expires_at = ?", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("expire lock: %v", err)
	}
	svc := NewRetentionService(f.relay, RetentionConfig{
		Enabled: true, SnapshotDays: 7, EventDays: 30, AlertRecordDays: 30, SweepInterval: time.Hour,
	})
	result, err := svc.Sweep()
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if result.ProtectedEvents != 0 || result.ProtectedSnapshots != 0 {
		t.Fatalf("expired lock still protected %d events / %d snapshots",
			result.ProtectedEvents, result.ProtectedSnapshots)
	}
	if result.EventsRemoved != 2 {
		t.Fatalf("events removed = %d, want 2", result.EventsRemoved)
	}
	if f.exists(t, f.lockedSnap) {
		t.Error("snapshot held by an expired lock should be removed")
	}
}

func TestRetentionZeroDaysKeepsEverything(t *testing.T) {
	f := newRetentionFixture(t)
	svc := NewRetentionService(f.relay, RetentionConfig{
		Enabled: true, SnapshotDays: 0, EventDays: 0, AlertRecordDays: 0, SweepInterval: time.Hour,
	})
	result, err := svc.Sweep()
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if result.EventsRemoved != 0 || result.SnapshotsRemoved != 0 || result.SightingsRemoved != 0 {
		t.Fatalf("0 days should keep everything, got %+v", result)
	}
	if got := f.countEvents(t); got != 3 {
		t.Fatalf("events left = %d, want 3", got)
	}
}

func TestRetentionDisabledSkips(t *testing.T) {
	f := newRetentionFixture(t)
	svc := NewRetentionService(f.relay, RetentionConfig{Enabled: false, SnapshotDays: 1, EventDays: 1})
	result, err := svc.Sweep()
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if result.Skipped == "" {
		t.Fatal("expected the result to say it was skipped")
	}
	if got := f.countEvents(t); got != 3 {
		t.Fatalf("events left = %d, want 3", got)
	}
}

func TestPruneSnapshotsKeepsProtectedFiles(t *testing.T) {
	dir := t.TempDir()
	oldDay := time.Now().AddDate(0, 0, -10).Format("2006-01-02")
	full := filepath.Join(dir, oldDay)
	if err := os.MkdirAll(full, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, name := range []string{"a.jpg", "b.jpg"} {
		if err := os.WriteFile(filepath.Join(full, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	removed, _, err := cv.PruneSnapshots(dir, time.Now().AddDate(0, 0, -7), map[string]struct{}{oldDay + "/a.jpg": {}})
	if err != nil {
		t.Fatalf("PruneSnapshots: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(filepath.Join(full, "a.jpg")); err != nil {
		t.Fatal("protected file was removed")
	}
	if _, err := os.Stat(filepath.Join(full, "b.jpg")); !os.IsNotExist(err) {
		t.Fatal("unprotected file survived")
	}
}
