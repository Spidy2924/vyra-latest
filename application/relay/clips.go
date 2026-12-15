package relay

import (
	"bufio"
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/unblink/unblink/node"
)

// Clips turn an event into a short video: 15 seconds before it and 45 seconds
// after, cut from a rolling cache of fMP4 segments with `ffmpeg -c copy`.
//
// Nothing is re-encoded, so this costs no GPU and very little CPU: the segments
// are the camera's own H.264 stream, and cutting is a container-level copy.
type ClipConfig struct {
	Enabled        bool
	SegmentSeconds int   // length of each cached segment
	CacheSeconds   int   // how much video the rolling cache keeps per camera
	CacheMaxBytes  int64 // total size of all segment caches
	PreSeconds     int   // seconds kept before the event
	PostSeconds    int   // seconds kept after the event
}

func LoadClipConfig() ClipConfig {
	return ClipConfig{
		Enabled:        parseBoolEnv(os.Getenv("CLIPS_ENABLED"), true),
		SegmentSeconds: envInt("CLIP_SEGMENT_SECONDS", 2, 1, 60),
		CacheSeconds:   envInt("CLIP_CACHE_SECONDS", 120, 10, 3600),
		CacheMaxBytes:  int64(envInt("CLIP_CACHE_MAX_MB", 512, 32, 102400)) * 1024 * 1024,
		PreSeconds:     envInt("CLIP_PRE_SECONDS", 15, 0, 120),
		PostSeconds:    envInt("CLIP_POST_SECONDS", 45, 0, 300),
	}
}

// ClipService owns one segment recorder per processing camera and cuts clips
// when events are persisted.
type ClipService struct {
	relay  *Relay
	config ClipConfig
	mu     sync.Mutex
	recs   map[string]*segmentRecorder
	stop   chan struct{}
	once   sync.Once
}

func NewClipService(r *Relay, cfg ClipConfig) *ClipService {
	return &ClipService{relay: r, config: cfg, recs: make(map[string]*segmentRecorder), stop: make(chan struct{})}
}

func (s *ClipService) segmentsDir() string {
	return filepath.Join(s.relay.config.StorageDir, "segments")
}

func (s *ClipService) clipsDir() string {
	return filepath.Join(s.relay.config.StorageDir, "clips")
}

// EnsureSchema creates the clip bookkeeping table.
func (s *ClipService) EnsureSchema() {
	if s == nil || s.relay == nil || s.relay.db == nil {
		return
	}
	if _, err := s.relay.db.Exec(`
	CREATE TABLE IF NOT EXISTS event_clips (
		id TEXT PRIMARY KEY,
		event_id TEXT NOT NULL,
		service_id TEXT NOT NULL DEFAULT '',
		path TEXT NOT NULL,
		duration_seconds REAL NOT NULL DEFAULT 0,
		size_bytes INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'pending',
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_event_clips_event ON event_clips(event_id);
	`); err != nil {
		log.Printf("[Clips] Failed to create event_clips table: %v", err)
	}
}

// StartRecorder begins caching segments for a camera. Idempotent.
func (s *ClipService) StartRecorder(service node.Service, nodeID string) {
	if s == nil || !s.config.Enabled {
		return
	}
	s.mu.Lock()
	if _, exists := s.recs[service.ID]; exists {
		s.mu.Unlock()
		return
	}
	nc := s.relay.GetNode(nodeID)
	if nc == nil {
		s.mu.Unlock()
		return
	}
	rec, err := newSegmentRecorder(s, service, nc)
	if err != nil {
		s.mu.Unlock()
		log.Printf("[Clips] Could not start segment recorder for %s: %v", service.ID, err)
		return
	}
	s.recs[service.ID] = rec
	s.mu.Unlock()
	log.Printf("[Clips] Recording %ss segments for camera %s in %s", strconv.Itoa(s.config.SegmentSeconds), service.ID, rec.dir)
}

// StopRecorder stops caching for a camera and removes its segments.
func (s *ClipService) StopRecorder(serviceID string) {
	s.mu.Lock()
	rec, ok := s.recs[serviceID]
	delete(s.recs, serviceID)
	s.mu.Unlock()
	if !ok {
		return
	}
	rec.Close()
	_ = os.RemoveAll(rec.dir)
}

// Close stops every recorder.
func (s *ClipService) Close() {
	s.once.Do(func() { close(s.stop) })
	s.mu.Lock()
	recs := make([]*segmentRecorder, 0, len(s.recs))
	for id, rec := range s.recs {
		recs = append(recs, rec)
		delete(s.recs, id)
	}
	s.mu.Unlock()
	for _, rec := range recs {
		rec.Close()
	}
}

// ScheduleForEvent queues a clip for an event that has just been persisted.
//
// The clip needs video that does not exist yet (PostSeconds after the event), so
// the cut runs on a timer and the event's metadata is marked pending first.
func (s *ClipService) ScheduleForEvent(agentID, eventID, serviceID string, at time.Time) {
	if s == nil || !s.config.Enabled || eventID == "" || serviceID == "" {
		return
	}
	s.mu.Lock()
	rec, ok := s.recs[serviceID]
	s.mu.Unlock()
	if !ok {
		return
	}

	s.setClipStatus(eventID, "pending")
	go func() {
		wait := time.Until(at.Add(time.Duration(s.config.PostSeconds+2) * time.Second))
		if wait > 0 {
			select {
			case <-time.After(wait):
			case <-s.stop:
				return
			}
		}
		if err := s.cutClip(rec, eventID, at); err != nil {
			log.Printf("[Clips] Could not cut clip for event %s: %v", eventID, err)
			s.setClipStatus(eventID, "failed")
		}
	}()
}

func (s *ClipService) setClipStatus(eventID, status string) {
	if s.relay == nil || s.relay.db == nil {
		return
	}
	_, err := s.relay.db.Exec(
		`UPDATE agent_events SET metadata = json_set(COALESCE(metadata,'{}'), '$.clip_status', ?) WHERE id = ?`,
		status, eventID)
	if err != nil {
		log.Printf("[Clips] Failed to set clip status on event %s: %v", eventID, err)
	}
}

// cutClip concatenates the segments covering [at-pre, at+post] into one MP4.
func (s *ClipService) cutClip(rec *segmentRecorder, eventID string, at time.Time) error {
	start := at.Add(-time.Duration(s.config.PreSeconds) * time.Second)
	end := at.Add(time.Duration(s.config.PostSeconds) * time.Second)

	segments := rec.segmentsBetween(start, end)
	if len(segments) == 0 {
		return fmt.Errorf("no cached segments cover %s to %s", start.Format(time.RFC3339), end.Format(time.RFC3339))
	}

	day := at.Format("2006-01-02")
	outDir := filepath.Join(s.clipsDir(), day)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	outPath := filepath.Join(outDir, "clip_"+eventID+".mp4")

	listPath := filepath.Join(rec.dir, "concat_"+eventID+".txt")
	var b strings.Builder
	for _, seg := range segments {
		b.WriteString("file '")
		b.WriteString(strings.ReplaceAll(seg, "'", `'\''`))
		b.WriteString("'\n")
	}
	if err := os.WriteFile(listPath, []byte(b.String()), 0o644); err != nil {
		return err
	}
	defer os.Remove(listPath)

	cmd := exec.Command("ffmpeg",
		"-nostdin", "-loglevel", "error", "-y",
		"-f", "concat", "-safe", "0", "-i", listPath,
		"-c", "copy", "-movflags", "+faststart",
		outPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg concat: %v: %s", err, strings.TrimSpace(string(out)))
	}

	info, err := os.Stat(outPath)
	if err != nil {
		return err
	}
	duration := ffprobeDuration(outPath)

	rel := day + "/" + filepath.Base(outPath)
	now := time.Now()
	if s.relay != nil && s.relay.db != nil {
		if _, err := s.relay.db.Exec(
			`INSERT INTO event_clips (id, event_id, service_id, path, duration_seconds, size_bytes, status, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, 'ready', ?, ?)`,
			uuid.New().String(), eventID, rec.serviceID, rel, duration, info.Size(), now, now,
		); err != nil {
			log.Printf("[Clips] Failed to record clip row for event %s: %v", eventID, err)
		}
		if _, err := s.relay.db.Exec(
			`UPDATE agent_events SET metadata = json_set(COALESCE(metadata,'{}'), '$.clip_path', ?, '$.clip_status', 'ready', '$.clip_seconds', ?) WHERE id = ?`,
			rel, duration, eventID,
		); err != nil {
			log.Printf("[Clips] Failed to attach clip to event %s: %v", eventID, err)
		}
	}
	log.Printf("[Clips] Clip ready for event %s: %s (%.1fs, %d bytes from %d segment(s))",
		eventID, rel, duration, info.Size(), len(segments))
	return nil
}

func ffprobeDuration(path string) float64 {
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		return 0
	}
	d, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return d
}

// ── segment recorder ─────────────────────────────────────────────────────────

type segmentRecorder struct {
	serviceID string
	dir       string
	cmd       *exec.Cmd
	proxy     *BridgeTCPProxy
	nodeConn  *NodeConn
	stop      chan struct{}
	done      chan struct{}
	once      sync.Once
	clips     *ClipService
}

func newSegmentRecorder(s *ClipService, service node.Service, nc *NodeConn) (*segmentRecorder, error) {
	dir := filepath.Join(s.segmentsDir(), service.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	bridgeID, err := nc.OpenBridge(service)
	if err != nil {
		return nil, fmt.Errorf("open bridge: %w", err)
	}
	proxy, err := NewBridgeTCPProxy(nc, bridgeID, service)
	if err != nil {
		_ = nc.CloseBridge(bridgeID)
		return nil, fmt.Errorf("bridge proxy: %w", err)
	}

	url := "rtsp://"
	if service.Auth != nil {
		url += fmt.Sprintf("%s:%s@", service.Auth.Username, service.Auth.Password)
	}
	url += proxy.Addr() + service.Path

	args := []string{
		"-nostdin", "-loglevel", "warning",
		"-rtsp_transport", "tcp",
		"-i", url,
		"-c", "copy",
		"-f", "segment",
		"-segment_time", strconv.Itoa(s.config.SegmentSeconds),
		"-segment_format", "mp4",
		"-reset_timestamps", "1",
		"-strftime", "1",
		filepath.Join(dir, "seg_%Y%m%d%H%M%S.mp4"),
	}
	cmd := exec.Command("ffmpeg", args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		proxy.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		proxy.Close()
		return nil, err
	}

	rec := &segmentRecorder{
		serviceID: service.ID,
		dir:       dir,
		cmd:       cmd,
		proxy:     proxy,
		nodeConn:  nc,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
		clips:     s,
	}

	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line != "" && !strings.Contains(line, "frame=") {
				log.Printf("[Clips] recorder %s: %s", service.ID, line)
			}
		}
	}()
	go func() {
		_ = cmd.Wait()
		close(rec.done)
	}()
	go rec.pruneLoop()
	return rec, nil
}

// segmentsBetween returns cached segment files whose [start, start+segment] window
// overlaps the requested range, oldest first.
func (r *segmentRecorder) segmentsBetween(start, end time.Time) []string {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return nil
	}
	type seg struct {
		path string
		at   time.Time
	}
	var segs []seg
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "seg_") || !strings.HasSuffix(e.Name(), ".mp4") {
			continue
		}
		stamp := strings.TrimSuffix(strings.TrimPrefix(e.Name(), "seg_"), ".mp4")
		at, err := time.ParseInLocation("20060102150405", stamp, time.Local)
		if err != nil {
			continue
		}
		segs = append(segs, seg{path: filepath.Join(r.dir, e.Name()), at: at})
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].at.Before(segs[j].at) })

	window := time.Duration(r.clips.config.SegmentSeconds) * time.Second
	var out []string
	for _, s := range segs {
		if s.at.Add(window).After(start) && s.at.Before(end) {
			out = append(out, s.path)
		}
	}
	return out
}

// pruneLoop keeps the rolling cache inside its age and size budget.
func (r *segmentRecorder) pruneLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.prune()
			r.clips.pruneGlobal()
		}
	}
}

func (r *segmentRecorder) prune() {
	cutoff := time.Now().Add(-time.Duration(r.clips.config.CacheSeconds) * time.Second)
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "seg_") {
			continue
		}
		full := filepath.Join(r.dir, e.Name())
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(full)
		}
	}
}

// pruneGlobal enforces the total cache budget across all cameras, oldest first.
func (s *ClipService) pruneGlobal() {
	root := s.segmentsDir()
	var files []string
	var total int64
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || !strings.HasSuffix(path, ".mp4") {
			return nil
		}
		files = append(files, path)
		total += info.Size()
		return nil
	})
	if total <= s.config.CacheMaxBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		fi, _ := os.Stat(files[i])
		fj, _ := os.Stat(files[j])
		if fi == nil || fj == nil {
			return false
		}
		return fi.ModTime().Before(fj.ModTime())
	})
	for _, f := range files {
		if total <= s.config.CacheMaxBytes {
			break
		}
		if info, err := os.Stat(f); err == nil {
			if err := os.Remove(f); err == nil {
				total -= info.Size()
			}
		}
	}
	log.Printf("[Clips] Segment cache trimmed to %d bytes (limit %d)", total, s.config.CacheMaxBytes)
}

func (r *segmentRecorder) Close() {
	r.once.Do(func() {
		close(r.stop)
		if r.cmd != nil && r.cmd.Process != nil {
			_ = r.cmd.Process.Kill()
		}
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
		}
		if r.proxy != nil {
			r.proxy.Close()
		}
	})
}

// clipForEvent returns the stored clip row for an event, if any.
func (s *ClipService) clipForEvent(eventID string) (*EventClip, error) {
	if s.relay == nil || s.relay.db == nil {
		return nil, sql.ErrNoRows
	}
	var c EventClip
	var created time.Time
	err := s.relay.db.QueryRow(
		`SELECT id, event_id, service_id, path, duration_seconds, size_bytes, status, created_at
		 FROM event_clips WHERE event_id = ? ORDER BY created_at DESC LIMIT 1`, eventID,
	).Scan(&c.ID, &c.EventID, &c.ServiceID, &c.Path, &c.DurationSeconds, &c.SizeBytes, &c.Status, &created)
	if err != nil {
		return nil, err
	}
	c.CreatedAt = created.UTC().Format(time.RFC3339)
	return &c, nil
}

// EventClip is one recorded clip.
type EventClip struct {
	ID              string  `json:"id"`
	EventID         string  `json:"event_id"`
	ServiceID       string  `json:"service_id"`
	Path            string  `json:"path"`
	DurationSeconds float64 `json:"duration_seconds"`
	SizeBytes       int64   `json:"size_bytes"`
	Status          string  `json:"status"`
	CreatedAt       string  `json:"created_at"`
}

// clipPathsForEvents returns the on-disk clip paths attached to the given events,
// used by retention so clips die with their events.
func (s *ClipService) clipPathsForEvents(eventIDs []string) map[string][]string {
	out := make(map[string][]string)
	if s == nil || s.relay == nil || s.relay.db == nil || len(eventIDs) == 0 {
		return out
	}
	for _, id := range eventIDs {
		rows, err := s.relay.db.Query(`SELECT path FROM event_clips WHERE event_id = ?`, id)
		if err != nil {
			continue
		}
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err == nil && p != "" {
				out[id] = append(out[id], p)
			}
		}
		rows.Close()
	}
	return out
}

// DeleteClipsForEvents removes clip files and rows for events that retention
// deleted. Callers must have excluded events held by evidence locks.
func (s *ClipService) DeleteClipsForEvents(eventIDs []string) int {
	if s == nil || len(eventIDs) == 0 {
		return 0
	}
	paths := s.clipPathsForEvents(eventIDs)
	removed := 0
	for _, list := range paths {
		for _, rel := range list {
			if err := os.Remove(filepath.Join(s.clipsDir(), rel)); err == nil {
				removed++
			}
		}
	}
	for _, id := range eventIDs {
		_, _ = s.relay.db.Exec(`DELETE FROM event_clips WHERE event_id = ?`, id)
	}
	return removed
}
