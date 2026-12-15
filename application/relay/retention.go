package relay

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/unblink/unblink/relay/cv"
)

// Retention deletes what the box no longer needs: old snapshots, old events,
// the Timeline sightings derived from them, and old alert delivery records.
//
// Two rules make it safe to run unattended:
//   - anything a live evidence lock points at is never deleted, and neither is
//     the event behind it;
//   - every sweep logs what it removed, so a surprise deletion is visible.
type RetentionConfig struct {
	Enabled         bool
	SnapshotDays    int
	EventDays       int
	AlertRecordDays int
	SweepInterval   time.Duration
}

// RetentionResult is what one sweep did. Returned to the API and logged.
type RetentionResult struct {
	StartedAt           time.Time `json:"started_at"`
	FinishedAt          time.Time `json:"finished_at"`
	SnapshotDays        int       `json:"snapshot_days"`
	EventDays           int       `json:"event_days"`
	SnapshotsRemoved    int       `json:"snapshots_removed"`
	SnapshotBytesFreed  int64     `json:"snapshot_bytes_freed"`
	EventsRemoved       int       `json:"events_removed"`
	SightingsRemoved    int       `json:"sightings_removed"`
	AlertRecordsRemoved int       `json:"alert_records_removed"`
	ClipsRemoved        int       `json:"clips_removed"`
	ProtectedEvents     int       `json:"protected_events"`
	ProtectedSnapshots  int       `json:"protected_snapshots"`
	Skipped             string    `json:"skipped,omitempty"`
}

// LoadRetentionConfig reads the policy from the environment.
//
// SNAPSHOT_RETENTION_DAYS already existed but was never read; EVENT_RETENTION_DAYS
// and the sweep interval are new. 0 days means "keep forever" for that class.
func LoadRetentionConfig() RetentionConfig {
	return RetentionConfig{
		Enabled:         parseBoolEnv(os.Getenv("RETENTION_ENABLED"), true),
		SnapshotDays:    envInt("SNAPSHOT_RETENTION_DAYS", 7, 0, 3650),
		EventDays:       envInt("EVENT_RETENTION_DAYS", 30, 0, 3650),
		AlertRecordDays: envInt("ALERT_RETENTION_DAYS", 30, 0, 3650),
		SweepInterval:   time.Duration(envInt("RETENTION_SWEEP_INTERVAL_MINUTES", 360, 1, 10080)) * time.Minute,
	}
}

// RetentionService runs the policy on a timer and on demand.
type RetentionService struct {
	relay  *Relay
	config RetentionConfig
	stop   chan struct{}
	done   chan struct{}

	lastMu     chan struct{} // serialises sweeps
	lastResult RetentionResult
}

func NewRetentionService(r *Relay, cfg RetentionConfig) *RetentionService {
	return &RetentionService{
		relay:  r,
		config: cfg,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
		lastMu: make(chan struct{}, 1),
	}
}

// Start begins the periodic sweep. Safe to call once.
func (s *RetentionService) Start() {
	if s == nil || !s.config.Enabled {
		log.Printf("[Retention] Disabled (RETENTION_ENABLED=false)")
		return
	}
	log.Printf("[Retention] Enabled: snapshots %dd, events %dd, alert records %dd, sweep every %v",
		s.config.SnapshotDays, s.config.EventDays, s.config.AlertRecordDays, s.config.SweepInterval)
	go func() {
		defer close(s.done)
		// First sweep shortly after boot so a restart picks up old data.
		timer := time.NewTimer(1 * time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-timer.C:
				if _, err := s.Sweep(); err != nil {
					log.Printf("[Retention] Sweep failed: %v", err)
				}
				timer.Reset(s.config.SweepInterval)
			}
		}
	}()
}

func (s *RetentionService) Stop() {
	if s == nil || !s.config.Enabled {
		return
	}
	select {
	case <-s.stop:
		return
	default:
		close(s.stop)
	}
	<-s.done
}

// LastResult returns the most recent sweep outcome.
func (s *RetentionService) LastResult() RetentionResult {
	return s.lastResult
}

// Sweep applies the policy once.
func (s *RetentionService) Sweep() (RetentionResult, error) {
	s.lastMu <- struct{}{}
	defer func() { <-s.lastMu }()

	started := time.Now()
	result := RetentionResult{
		StartedAt:    started.UTC(),
		SnapshotDays: s.config.SnapshotDays,
		EventDays:    s.config.EventDays,
	}
	if !s.config.Enabled {
		result.Skipped = "retention disabled"
		result.FinishedAt = time.Now().UTC()
		s.lastResult = result
		return result, nil
	}
	if s.relay == nil || s.relay.db == nil {
		return result, fmt.Errorf("retention has no database")
	}

	lockedMoments, err := s.lockedMomentIDs()
	if err != nil {
		return result, fmt.Errorf("read evidence locks: %w", err)
	}
	protectedEvents, protectedSnapshots, err := s.protectedFromMoments(lockedMoments)
	if err != nil {
		return result, fmt.Errorf("read protected sightings: %w", err)
	}
	result.ProtectedEvents = len(protectedEvents)
	result.ProtectedSnapshots = len(protectedSnapshots)

	if s.config.SnapshotDays > 0 {
		removed, freed, err := s.sweepSnapshots(time.Now().AddDate(0, 0, -s.config.SnapshotDays), protectedSnapshots)
		if err != nil {
			return result, fmt.Errorf("snapshots: %w", err)
		}
		result.SnapshotsRemoved = removed
		result.SnapshotBytesFreed = freed
	}

	if s.config.EventDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -s.config.EventDays)
		sightings, err := s.sweepSightings(cutoff, lockedMoments)
		if err != nil {
			return result, fmt.Errorf("sightings: %w", err)
		}
		result.SightingsRemoved = sightings

		// Collect the events that are about to go, so their clips go with them.
		doomed, err := s.eventsToDelete(cutoff, protectedEvents)
		if err != nil {
			return result, fmt.Errorf("list expiring events: %w", err)
		}
		events, err := s.sweepEvents(cutoff, protectedEvents)
		if err != nil {
			return result, fmt.Errorf("events: %w", err)
		}
		result.EventsRemoved = events
		if s.relay.clips != nil && len(doomed) > 0 {
			result.ClipsRemoved = s.relay.clips.DeleteClipsForEvents(doomed)
		}
	}

	if s.config.AlertRecordDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -s.config.AlertRecordDays)
		res, err := s.relay.db.Exec(`DELETE FROM alert_deliveries WHERE created_at < ?`, cutoff)
		if err == nil {
			n, _ := res.RowsAffected()
			result.AlertRecordsRemoved = int(n)
		}
	}

	result.FinishedAt = time.Now().UTC()
	s.lastResult = result
	log.Printf("[Retention] Sweep done in %v: %d snapshot(s) (%d bytes), %d event(s), %d sighting(s), %d clip(s), %d alert record(s) removed; %d event(s) and %d snapshot(s) held by evidence locks",
		result.FinishedAt.Sub(result.StartedAt).Round(time.Millisecond),
		result.SnapshotsRemoved, result.SnapshotBytesFreed, result.EventsRemoved,
		result.SightingsRemoved, result.ClipsRemoved, result.AlertRecordsRemoved,
		result.ProtectedEvents, result.ProtectedSnapshots)
	return result, nil
}

// lockedMomentIDs returns the Timeline moments held by evidence locks that have
// not expired.
func (s *RetentionService) lockedMomentIDs() (map[string]struct{}, error) {
	out := make(map[string]struct{})
	rows, err := s.relay.db.Query(
		`SELECT moment_ids_json FROM timeline_evidence_locks WHERE expires_at IS NULL OR expires_at > ?`,
		time.Now(),
	)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil {
			return out, err
		}
		if !raw.Valid || strings.TrimSpace(raw.String) == "" {
			continue
		}
		var ids []string
		if err := json.Unmarshal([]byte(raw.String), &ids); err != nil {
			continue
		}
		for _, id := range ids {
			if id = strings.TrimSpace(id); id != "" {
				out[id] = struct{}{}
			}
		}
	}
	return out, rows.Err()
}

// protectedFromMoments maps locked moments to the events and snapshot files they
// depend on.
func (s *RetentionService) protectedFromMoments(locked map[string]struct{}) (map[string]struct{}, map[string]struct{}, error) {
	events := make(map[string]struct{})
	snapshots := make(map[string]struct{})
	if len(locked) == 0 {
		return events, snapshots, nil
	}
	ids := make([]interface{}, 0, len(locked))
	for id := range locked {
		ids = append(ids, id)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := s.relay.db.Query(
		`SELECT COALESCE(event_id,''), COALESCE(snapshot_path,'') FROM person_sightings WHERE id IN (`+placeholders+`)`,
		ids...,
	)
	if err != nil {
		return events, snapshots, err
	}
	defer rows.Close()
	for rows.Next() {
		var eventID, snapshotPath string
		if err := rows.Scan(&eventID, &snapshotPath); err != nil {
			return events, snapshots, err
		}
		if eventID = strings.TrimSpace(eventID); eventID != "" {
			events[eventID] = struct{}{}
		}
		if snapshotPath = strings.TrimSpace(snapshotPath); snapshotPath != "" {
			snapshots[normalizeSnapshotRelPath(snapshotPath)] = struct{}{}
		}
	}
	return events, snapshots, rows.Err()
}

// sweepSnapshots removes snapshot files older than the cutoff, except the ones
// an evidence lock depends on. Delegates to cv.PruneSnapshots, which walks files
// rather than deleting whole date directories, so locked evidence survives.
func (s *RetentionService) sweepSnapshots(cutoff time.Time, protected map[string]struct{}) (int, int64, error) {
	sm := s.relay.snapshotManager
	if sm == nil {
		return 0, 0, nil
	}
	return cv.PruneSnapshots(sm.BaseDir(), cutoff, protected)
}

func (s *RetentionService) sweepSightings(cutoff time.Time, locked map[string]struct{}) (int, error) {
	if len(locked) == 0 {
		res, err := s.relay.db.Exec(`DELETE FROM person_sightings WHERE created_at < ?`, cutoff)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	}
	ids := make([]interface{}, 0, len(locked)+1)
	ids = append(ids, cutoff)
	for id := range locked {
		ids = append(ids, id)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(locked)), ",")
	res, err := s.relay.db.Exec(
		`DELETE FROM person_sightings WHERE created_at < ? AND id NOT IN (`+placeholders+`)`, ids...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// eventsToDelete lists the event ids the next sweep will remove, so dependent
// rows (clips) can be cleaned up alongside them.
func (s *RetentionService) eventsToDelete(cutoff time.Time, protected map[string]struct{}) ([]string, error) {
	query := `SELECT id FROM agent_events WHERE created_at < ?`
	args := []interface{}{cutoff}
	if len(protected) > 0 {
		ids := make([]interface{}, 0, len(protected))
		for id := range protected {
			ids = append(ids, id)
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(protected)), ",")
		query += ` AND id NOT IN (` + placeholders + `)`
		args = append(args, ids...)
	}
	rows, err := s.relay.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

func (s *RetentionService) sweepEvents(cutoff time.Time, protected map[string]struct{}) (int, error) {
	if len(protected) == 0 {
		res, err := s.relay.db.Exec(`DELETE FROM agent_events WHERE created_at < ?`, cutoff)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	}
	ids := make([]interface{}, 0, len(protected)+1)
	ids = append(ids, cutoff)
	for id := range protected {
		ids = append(ids, id)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(protected)), ",")
	res, err := s.relay.db.Exec(
		`DELETE FROM agent_events WHERE created_at < ? AND id NOT IN (`+placeholders+`)`, ids...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// normalizeSnapshotRelPath accepts both "2026-12-15/x.jpg" and
// "/storage/snapshots/2026-12-15/x.jpg" and returns the on-disk relative form.
func normalizeSnapshotRelPath(path string) string {
	path = strings.TrimSpace(path)
	path = strings.TrimPrefix(path, "/storage/snapshots/")
	path = strings.TrimPrefix(path, "storage/snapshots/")
	path = strings.TrimPrefix(path, "/")
	return path
}
