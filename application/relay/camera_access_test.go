package relay

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type mediaFixture struct {
	relay     *Relay
	cfg       *Config
	authStore *AuthStore
	ownerID   int64
	otherID   int64
	cameraID  string
}

// newMediaFixture builds a relay with two accounts, a camera owned by the first,
// and one clip and one snapshot that belong to that camera.
func newMediaFixture(t *testing.T) *mediaFixture {
	t.Helper()
	dir := t.TempDir()
	database, err := NewDatabase(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	for _, email := range []string{"owner@vyra.local", "other@vyra.local"} {
		if _, err := database.Exec(
			"INSERT INTO users (email, password_hash, name) VALUES (?, 'x', 'Tester')", email); err != nil {
			t.Fatalf("insert user %s: %v", email, err)
		}
	}
	var ownerID, otherID int64
	_ = database.QueryRow("SELECT id FROM users WHERE email = 'owner@vyra.local'").Scan(&ownerID)
	_ = database.QueryRow("SELECT id FROM users WHERE email = 'other@vyra.local'").Scan(&otherID)

	cfg := &Config{JWTSecret: "0123456789abcdef0123456789abcdef"}
	relay := &Relay{
		db:         database,
		config:     cfg,
		signedURLs: newSignedURLSigner(cfg.JWTSecret),
	}
	relay.cameraTable = NewCameraTable(database.DB)
	box, _ := NewSecretBox("0123456789abcdef0123456789abcdef")
	relay.cameraTable.SetSecretBox(box)

	// event_clips is created by the clip service, not the base schema.
	relay.clips = NewClipService(relay, ClipConfig{SegmentSeconds: 2})
	relay.clips.EnsureSchema()

	cam, err := relay.cameraTable.CreateCamera("Lobby", "rtsp", "10.0.0.5", 554, "/s", "", "", ownerID)
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	if _, err := database.Exec(
		`INSERT INTO event_clips (id, event_id, service_id, path, duration_seconds, size_bytes, status, created_at, updated_at)
		 VALUES ('clip-1', 'evt-1', ?, '2026-12-15/clip_evt-1.mp4', 60, 9, 'ready', ?, ?)`,
		cam.ID, time.Now(), time.Now()); err != nil {
		t.Fatalf("insert clip: %v", err)
	}
	if _, err := database.Exec(
		`INSERT INTO person_sightings (id, user_id, global_person_id, service_id, snapshot_path, created_at)
		 VALUES ('sight-1', ?, 'unknown:test', ?, '2026-12-15/snapshot_a1.jpg', ?)`,
		ownerID, cam.ID, time.Now()); err != nil {
		t.Fatalf("insert sighting: %v", err)
	}

	return &mediaFixture{relay: relay, cfg: cfg, authStore: &AuthStore{}, ownerID: ownerID, otherID: otherID, cameraID: cam.ID}
}

func TestCameraForMediaObjectResolvesBothKinds(t *testing.T) {
	f := newMediaFixture(t)
	for _, tc := range []struct{ kind, path string }{
		{"clip", "2026-12-15/clip_evt-1.mp4"},
		{"snapshot", "2026-12-15/snapshot_a1.jpg"},
	} {
		got, err := f.relay.cameraForMediaObject(tc.kind, tc.path)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.kind, tc.path, err)
		}
		if got != f.cameraID {
			t.Fatalf("%s %s resolved to camera %q, want %q", tc.kind, tc.path, got, f.cameraID)
		}
	}
	if _, err := f.relay.cameraForMediaObject("snapshot", "2026-12-15/unknown.jpg"); err == nil {
		t.Fatalf("an unattributable snapshot resolved to a camera")
	}
}

func TestSignMediaURLRequiresCameraAccess(t *testing.T) {
	f := newMediaFixture(t)
	if _, _, cam, err := f.relay.signMediaForUser(f.ownerID, "clip", "2026-12-15/clip_evt-1.mp4", time.Minute); err != nil || cam != f.cameraID {
		t.Fatalf("owner could not sign their own clip: %v", err)
	}
	if _, _, _, err := f.relay.signMediaForUser(f.otherID, "clip", "2026-12-15/clip_evt-1.mp4", time.Minute); err != errCameraForbidden {
		t.Fatalf("expected errCameraForbidden for a non-owner, got %v", err)
	}
	if _, _, _, err := f.relay.signMediaForUser(f.otherID, "snapshot", "2026-12-15/snapshot_a1.jpg", time.Minute); err != errCameraForbidden {
		t.Fatalf("expected errCameraForbidden for a non-owner snapshot, got %v", err)
	}
}

func TestMediaAccessChecksTheSubjectAndCurrentOwnership(t *testing.T) {
	f := newMediaFixture(t)

	url, _ := f.relay.signedURLs.SignedURLFor("snapshot", "2026-12-15/snapshot_a1.jpg", f.ownerID, f.cameraID, time.Minute)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, url, nil)
	userID, ok := requireMediaAccess(rec, req, f.cfg, f.authStore, f.relay, "snapshot")
	if !ok || userID != f.ownerID {
		t.Fatalf("owner's signed URL was refused: %d %s", rec.Code, rec.Body.String())
	}

	foreign, _ := f.relay.signedURLs.SignedURLFor("snapshot", "2026-12-15/snapshot_a1.jpg", f.otherID, f.cameraID, time.Minute)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, foreign, nil)
	if _, ok := requireMediaAccess(rec, req, f.cfg, f.authStore, f.relay, "snapshot"); ok {
		t.Fatalf("a signed URL minted for a non-owner was accepted")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}

	otherCam, _ := f.relay.signedURLs.SignedURLFor("snapshot", "2026-12-15/snapshot_a1.jpg", f.ownerID, "cam-other", time.Minute)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, otherCam, nil)
	if _, ok := requireMediaAccess(rec, req, f.cfg, f.authStore, f.relay, "snapshot"); ok {
		t.Fatalf("a signed URL for another camera was accepted")
	}

	if _, err := f.relay.db.Exec(`UPDATE cameras SET user_id = ? WHERE id = ?`, f.otherID, f.cameraID); err != nil {
		t.Fatalf("transfer camera: %v", err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, url, nil)
	if _, ok := requireMediaAccess(rec, req, f.cfg, f.authStore, f.relay, "snapshot"); ok {
		t.Fatalf("a signed URL kept working after the camera changed owner")
	}
}

func TestAlertSnapshotSignerIsScopedToTheOwner(t *testing.T) {
	f := newMediaFixture(t)
	url, _, _, err := f.relay.signMediaForUser(f.ownerID, "snapshot", "2026-12-15/snapshot_a1.jpg", alertSnapshotURLTTL)
	if err != nil {
		t.Fatalf("signMediaForUser: %v", err)
	}
	for _, part := range []string{"exp=", "uid=", "cam=", "sig="} {
		if !strings.Contains(url, part) {
			t.Fatalf("alert URL is missing %s: %s", part, url)
		}
	}
}
