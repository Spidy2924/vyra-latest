package relay

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeSegment drops a fake segment file with a name ffmpeg's segment muxer
// would produce for that moment.
func writeSegment(t *testing.T, dir string, at time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	full := filepath.Join(dir, "seg_"+at.Format("20060102150405")+".mp4")
	if err := os.WriteFile(full, []byte("mp4"), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func TestSegmentsBetweenSelectsTheEventWindow(t *testing.T) {
	dir := t.TempDir()
	svc := &ClipService{config: ClipConfig{SegmentSeconds: 2}}
	rec := &segmentRecorder{dir: dir, clips: svc}

	base := time.Now().Truncate(time.Hour).Add(-time.Hour)
	// Segments every 2s from base to base+20s, plus one far away on each side.
	writeSegment(t, dir, base.Add(-time.Minute))
	var want []string
	for i := 0; i < 10; i++ {
		p := writeSegment(t, dir, base.Add(time.Duration(i*2)*time.Second))
		if i >= 4 && i <= 6 {
			want = append(want, p)
		}
	}
	writeSegment(t, dir, base.Add(10*time.Minute))

	// A window from base+8s to base+14s overlaps segments 4 (8-10s), 5 (10-12s)
	// and 6 (12-14s) only.
	got := rec.segmentsBetween(base.Add(8*time.Second), base.Add(14*time.Second))
	if len(got) != len(want) {
		t.Fatalf("expected %d segments, got %d: %v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("segment %d: expected %s, got %s", i, filepath.Base(want[i]), filepath.Base(got[i]))
		}
	}
}

func TestSegmentsBetweenEmptyWhenNothingCovers(t *testing.T) {
	dir := t.TempDir()
	svc := &ClipService{config: ClipConfig{SegmentSeconds: 2}}
	rec := &segmentRecorder{dir: dir, clips: svc}
	base := time.Now().Truncate(time.Hour).Add(-time.Hour)
	writeSegment(t, dir, base)

	if got := rec.segmentsBetween(base.Add(time.Hour), base.Add(2*time.Hour)); len(got) != 0 {
		t.Fatalf("expected no segments, got %v", got)
	}
}

func newClipFixture(t *testing.T) (*Relay, *ClipService, string) {
	t.Helper()
	dir := t.TempDir()
	database, err := NewDatabase(filepath.Join(dir, "clips.db"))
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	storage := filepath.Join(dir, "storage")
	if err := os.MkdirAll(storage, 0o755); err != nil {
		t.Fatalf("mkdir storage: %v", err)
	}
	relay := &Relay{db: database, config: &Config{StorageDir: storage}}
	svc := NewClipService(relay, ClipConfig{SegmentSeconds: 2, PreSeconds: 15, PostSeconds: 45})
	svc.EnsureSchema()
	relay.clips = svc
	return relay, svc, storage
}

// writeClip stores a clip file for an event and records it in event_clips.
func writeClip(t *testing.T, svc *ClipService, eventID, rel string, status string) string {
	t.Helper()
	full := filepath.Join(svc.clipsDir(), rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte("mp4-bytes"), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	if _, err := svc.relay.db.Exec(
		`INSERT INTO event_clips (id, event_id, service_id, path, duration_seconds, size_bytes, status, created_at, updated_at)
		 VALUES (?, ?, 'cam-1', ?, 60, 9, ?, ?, ?)`,
		"clip-"+eventID, eventID, rel, status, time.Now(), time.Now()); err != nil {
		t.Fatalf("insert clip row: %v", err)
	}
	return full
}

func TestDeleteClipsForEventsRemovesFilesAndRows(t *testing.T) {
	_, svc, _ := newClipFixture(t)
	doomed := writeClip(t, svc, "evt-old", "2026-01-01/clip_evt-old.mp4", "ready")
	kept := writeClip(t, svc, "evt-keep", "2026-01-01/clip_evt-keep.mp4", "ready")

	removed := svc.DeleteClipsForEvents([]string{"evt-old"})
	if removed != 1 {
		t.Fatalf("expected 1 clip removed, got %d", removed)
	}
	if _, err := os.Stat(doomed); !os.IsNotExist(err) {
		t.Fatalf("clip file for the deleted event still exists: %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("clip file for the surviving event is gone: %v", err)
	}
	if _, err := svc.clipForEvent("evt-old"); err == nil {
		t.Fatalf("clip row for the deleted event survived")
	}
	if _, err := svc.clipForEvent("evt-keep"); err != nil {
		t.Fatalf("clip row for the surviving event is gone: %v", err)
	}
}

// A retention sweep must take an old event's clip with it, and must leave the
// clip of an event held by an evidence lock alone.
func TestRetentionSweepDeletesClipsWithTheirEvents(t *testing.T) {
	f := newRetentionFixture(t)

	storage := filepath.Join(t.TempDir(), "storage")
	if err := os.MkdirAll(storage, 0o755); err != nil {
		t.Fatalf("mkdir storage: %v", err)
	}
	f.relay.config = &Config{StorageDir: storage}
	f.relay.clips = NewClipService(f.relay, ClipConfig{SegmentSeconds: 2})
	f.relay.clips.EnsureSchema()

	oldClip := writeClip(t, f.relay.clips, f.oldEvent, "2026-01-01/clip_evt-old.mp4", "ready")
	lockedClip := writeClip(t, f.relay.clips, f.lockedEvent, "2026-01-01/clip_evt-locked.mp4", "ready")
	freshClip := writeClip(t, f.relay.clips, f.newEvent, "2026-01-02/clip_evt-new.mp4", "ready")

	svc := NewRetentionService(f.relay, RetentionConfig{
		Enabled:       true,
		SnapshotDays:  7,
		EventDays:     30,
		SweepInterval: time.Hour,
	})
	result, err := svc.Sweep()
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if result.ClipsRemoved != 1 {
		t.Fatalf("expected 1 clip removed, got %d", result.ClipsRemoved)
	}
	if _, err := os.Stat(oldClip); !os.IsNotExist(err) {
		t.Fatalf("clip for the expired event survived: %v", err)
	}
	if _, err := os.Stat(lockedClip); err != nil {
		t.Fatalf("clip for the locked event was deleted: %v", err)
	}
	if _, err := os.Stat(freshClip); err != nil {
		t.Fatalf("clip for the in-window event was deleted: %v", err)
	}
	if _, err := f.relay.clips.clipForEvent(f.lockedEvent); err != nil {
		t.Fatalf("clip row for the locked event is gone: %v", err)
	}
}
