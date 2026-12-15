package relay

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type roleFixture struct {
	authStore *AuthStore
	cfg       *Config
	relay     *Relay
	owner     *User
	viewer    *User
}

func newRoleFixture(t *testing.T) *roleFixture {
	t.Helper()
	dir := t.TempDir()
	database, err := NewDatabase(filepath.Join(dir, "roles.db"))
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	store := NewAuthStore(database.DB)
	if err := store.EnsureRolesMigration(); err != nil {
		t.Fatalf("EnsureRolesMigration: %v", err)
	}
	owner, _, created, err := store.BootstrapAdmin("owner@vyra.local", "owner-pass-123", "Owner")
	if err != nil || !created {
		t.Fatalf("BootstrapAdmin: %v created=%v", err, created)
	}
	viewer, err := store.Register("viewer@vyra.local", "viewer-pass-123", "Viewer", "")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	cfg := &Config{JWTSecret: "0123456789abcdef0123456789abcdef"}
	relay := &Relay{db: database, config: cfg, signedURLs: newSignedURLSigner(cfg.JWTSecret)}
	relay.cameraTable = NewCameraTable(database.DB)
	relay.clips = NewClipService(relay, ClipConfig{SegmentSeconds: 2})
	relay.clips.EnsureSchema()
	relay.SetAuthStore(store)

	return &roleFixture{authStore: store, cfg: cfg, relay: relay, owner: owner, viewer: viewer}
}

func TestFirstAccountIsOwnerAndSignupsAreViewers(t *testing.T) {
	f := newRoleFixture(t)
	if f.owner.Role != RoleOwner {
		t.Fatalf("first account role = %q, want owner", f.owner.Role)
	}
	if f.viewer.Role != RoleViewer {
		t.Fatalf("signed-up account role = %q, want viewer", f.viewer.Role)
	}
	reloaded, err := f.authStore.GetUserByID(f.owner.ID)
	if err != nil || reloaded.Role != RoleOwner {
		t.Fatalf("reloaded owner role = %q, err=%v", reloaded.Role, err)
	}
	if _, err := f.authStore.RegisterWithRole("x@vyra.local", "password-123", "X", "", "superuser"); err == nil {
		t.Fatalf("an unknown role was accepted")
	}
}

func TestRoleMigrationPromotesTheOldestAccount(t *testing.T) {
	dir := t.TempDir()
	database, err := NewDatabase(filepath.Join(dir, "old.db"))
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	defer database.Close()
	store := NewAuthStore(database.DB)

	if _, err := database.Exec("ALTER TABLE users DROP COLUMN role"); err != nil {
		t.Fatalf("drop role column: %v", err)
	}
	if _, err := database.Exec("INSERT INTO users (email, password_hash, name) VALUES ('first@vyra.local','x','First')"); err != nil {
		t.Fatalf("insert first: %v", err)
	}
	if _, err := database.Exec("INSERT INTO users (email, password_hash, name) VALUES ('second@vyra.local','x','Second')"); err != nil {
		t.Fatalf("insert second: %v", err)
	}

	if err := store.EnsureRolesMigration(); err != nil {
		t.Fatalf("EnsureRolesMigration: %v", err)
	}
	var firstRole, secondRole string
	_ = database.QueryRow("SELECT role FROM users WHERE email='first@vyra.local'").Scan(&firstRole)
	_ = database.QueryRow("SELECT role FROM users WHERE email='second@vyra.local'").Scan(&secondRole)
	if firstRole != RoleOwner {
		t.Fatalf("oldest account role = %q, want owner", firstRole)
	}
	if secondRole != RoleViewer {
		t.Fatalf("second account role = %q, want viewer", secondRole)
	}
}

func TestOnlyOwnerChangesRolesAndLastOwnerIsProtected(t *testing.T) {
	f := newRoleFixture(t)
	if err := f.authStore.SetUserRole(f.viewer.ID, RoleAdmin); err != nil {
		t.Fatalf("promote viewer to admin: %v", err)
	}
	if role, _ := f.authStore.GetUserRole(f.viewer.ID); role != RoleAdmin {
		t.Fatalf("viewer role after promotion = %q", role)
	}
	if err := f.authStore.SetUserRole(f.owner.ID, RoleViewer); err == nil {
		t.Fatalf("the last owner was demoted")
	}
	if err := f.authStore.SetUserRole(f.viewer.ID, RoleOwner); err != nil {
		t.Fatalf("promote to owner: %v", err)
	}
	if err := f.authStore.SetUserRole(f.owner.ID, RoleViewer); err != nil {
		t.Fatalf("demote with another owner present: %v", err)
	}
}

func TestRoleGateBlocksViewerWrites(t *testing.T) {
	f := newRoleFixture(t)
	viewerToken, err := GenerateToken(f.viewer.ID, f.viewer.Email, f.cfg.JWTSecret)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	adminToken, err := GenerateToken(f.owner.ID, f.owner.Email, f.cfg.JWTSecret)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	reached := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})
	gate := roleGate(next, f.cfg, f.authStore)

	cases := []struct {
		name   string
		method string
		path   string
		token  string
		want   int
		pass   bool
	}{
		{"viewer read is fine", http.MethodGet, "/cameras", viewerToken, http.StatusOK, true},
		{"viewer write is refused", http.MethodPost, "/cameras", viewerToken, http.StatusForbidden, false},
		{"viewer delete is refused", http.MethodDelete, "/agents/x", viewerToken, http.StatusForbidden, false},
		{"viewer may sign a media url", http.MethodPost, "/storage/sign", viewerToken, http.StatusOK, true},
		{"viewer may log in", http.MethodPost, "/auth/login", "", http.StatusOK, true},
		{"manager may write", http.MethodPost, "/cameras", adminToken, http.StatusOK, true},
		{"anonymous write is refused", http.MethodPost, "/cameras", "", http.StatusUnauthorized, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reached = false
			req := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
			if c.token != "" {
				req.Header.Set("Authorization", "Bearer "+c.token)
			}
			rec := httptest.NewRecorder()
			gate.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("%s %s: status %d, want %d", c.method, c.path, rec.Code, c.want)
			}
			if reached != c.pass {
				t.Fatalf("%s %s: reached next = %v, want %v", c.method, c.path, reached, c.pass)
			}
		})
	}
}

func TestManagersSeeEveryCameraViewersSeeTheirOwn(t *testing.T) {
	f := newRoleFixture(t)
	box, _ := NewSecretBox("0123456789abcdef0123456789abcdef")
	f.relay.cameraTable.SetSecretBox(box)
	cam, err := f.relay.cameraTable.CreateCamera("Lobby", "rtsp", "10.0.0.5", 554, "/s", "", "", f.owner.ID)
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	if !f.relay.userCanAccessCamera(f.owner.ID, cam.ID) {
		t.Fatalf("owner cannot read their own camera")
	}
	if f.relay.userCanAccessCamera(f.viewer.ID, cam.ID) {
		t.Fatalf("a viewer can read another account's camera")
	}
	if err := f.authStore.SetUserRole(f.viewer.ID, RoleAdmin); err != nil {
		t.Fatalf("promote to admin: %v", err)
	}
	if !f.relay.userCanAccessCamera(f.viewer.ID, cam.ID) {
		t.Fatalf("an admin cannot read a camera on the box")
	}
}

func TestSignedURLForAnotherAccountsCameraIsRefused(t *testing.T) {
	f := newRoleFixture(t)
	box, _ := NewSecretBox("0123456789abcdef0123456789abcdef")
	f.relay.cameraTable.SetSecretBox(box)
	cam, err := f.relay.cameraTable.CreateCamera("Lobby", "rtsp", "10.0.0.5", 554, "/s", "", "", f.owner.ID)
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	if _, err := f.relay.db.Exec(
		`INSERT INTO event_clips (id, event_id, service_id, path, duration_seconds, size_bytes, status, created_at, updated_at)
		 VALUES ('c1','e1',?, '2026-12-15/clip_e1.mp4', 60, 9, 'ready', ?, ?)`,
		cam.ID, time.Now(), time.Now()); err != nil {
		t.Fatalf("insert clip: %v", err)
	}
	if _, _, _, err := f.relay.signMediaForUser(f.viewer.ID, "clip", "2026-12-15/clip_e1.mp4", time.Minute); err != errCameraForbidden {
		t.Fatalf("viewer signing another account's clip: err = %v, want errCameraForbidden", err)
	}
	if _, _, _, err := f.relay.signMediaForUser(f.owner.ID, "clip", "2026-12-15/clip_e1.mp4", time.Minute); err != nil {
		t.Fatalf("owner signing their own clip: %v", err)
	}
}
