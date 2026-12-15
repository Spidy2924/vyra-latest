package relay

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/unblink/unblink/relay/cv"
)

// snapshotFixture builds a relay with a real snapshot directory and the two
// handlers exactly as the two listeners wire them: the API mux wrapped in the
// role gate, and the worker/node mux as-is.
type snapshotFixture struct {
	cfg   *Config
	relay *Relay
	store *AuthStore
	api   http.Handler
	ws    http.Handler
	dir   string
}

func newSnapshotFixture(t *testing.T) *snapshotFixture {
	t.Helper()
	f := newRoleFixture(t)
	dir := t.TempDir()
	f.cfg.WorkerSecret = "worker-secret-under-test"
	f.relay.snapshotManager = cv.NewSnapshotManager(dir)

	apiMux := http.NewServeMux()
	mountSnapshotUpload(apiMux, f.relay)
	wsMux := http.NewServeMux()
	mountSnapshotUpload(wsMux, f.relay)

	return &snapshotFixture{
		cfg:   f.cfg,
		relay: f.relay,
		store: f.authStore,
		api:   corsMiddleware(roleGate(apiMux, f.cfg, f.authStore)),
		ws:    wsMux,
		dir:   dir,
	}
}

func (f *snapshotFixture) post(t *testing.T, h http.Handler, secret string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/cv/upload-snapshot", bytes.NewReader([]byte("jpeg-bytes")))
	req.Header.Set("Content-Type", "image/jpeg")
	if secret != "" {
		req.Header.Set("X-Worker-Secret", secret)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func (f *snapshotFixture) storedFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	_ = filepath.Walk(f.dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	return files
}

func mustUserID(t *testing.T, store *AuthStore, email string) int64 {
	t.Helper()
	u, err := store.GetUserByEmail(email)
	if err != nil || u == nil {
		t.Fatalf("GetUserByEmail(%q): %v", email, err)
	}
	return u.ID
}

// An unauthenticated caller must not be able to write a snapshot on either
// listener: the API port and the worker/node port both expose this route.
func TestSnapshotUploadRefusesUnauthenticatedOnBothListeners(t *testing.T) {
	f := newSnapshotFixture(t)
	for name, h := range map[string]http.Handler{"api listener": f.api, "worker listener": f.ws} {
		for _, secret := range []string{"", "not-the-secret"} {
			rec := f.post(t, h, secret)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s, secret %q: status = %d, want 401 (body %q)", name, secret, rec.Code, strings.TrimSpace(rec.Body.String()))
			}
		}
	}
	if files := f.storedFiles(t); len(files) != 0 {
		t.Fatalf("refused uploads still wrote files: %v", files)
	}
}

// The adapter's own upload must still work, and it is accepted on both
// listeners because it sends the worker credential.
func TestSnapshotUploadAcceptsWorkerSecretOnBothListeners(t *testing.T) {
	f := newSnapshotFixture(t)
	for name, h := range map[string]http.Handler{"api listener": f.api, "worker listener": f.ws} {
		rec := f.post(t, h, f.cfg.WorkerSecret)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200 (body %q)", name, rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		if !strings.Contains(rec.Body.String(), "snapshot_path") {
			t.Fatalf("%s: response did not name the stored snapshot: %q", name, rec.Body.String())
		}
	}
	if files := f.storedFiles(t); len(files) != 2 {
		t.Fatalf("authenticated uploads stored %d files, want 2: %v", len(files), files)
	}
}

// Bearer form is accepted too, so the header name is not the only option.
func TestSnapshotUploadAcceptsBearerWorkerSecret(t *testing.T) {
	f := newSnapshotFixture(t)
	req := httptest.NewRequest(http.MethodPost, "/cv/upload-snapshot", bytes.NewReader([]byte("jpeg-bytes")))
	req.Header.Set("Authorization", "Bearer "+f.cfg.WorkerSecret)
	rec := httptest.NewRecorder()
	f.ws.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bearer upload status = %d, want 200 (body %q)", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
}

// No configured secret means the route is closed, not open.
func TestSnapshotUploadRefusesWhenWorkerSecretUnset(t *testing.T) {
	f := newSnapshotFixture(t)
	f.cfg.WorkerSecret = ""
	rec := f.post(t, f.ws, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status with no configured secret = %d, want 503", rec.Code)
	}
}

// The adapter source must send the credential, otherwise the route it needs is
// the one it cannot reach.
func TestAdapterSendsWorkerSecretOnUpload(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "engine", "src", "relay_worker_adapter.ts"))
	if err != nil {
		t.Skipf("adapter source not available: %v", err)
	}
	text := string(src)
	if strings.Count(text, "/cv/upload-snapshot") == 0 {
		t.Fatalf("adapter no longer references the upload route")
	}
	if n := strings.Count(text, "'X-Worker-Secret': WORKER_SECRET"); n < 2 {
		t.Fatalf("adapter sends the worker secret on %d upload call sites, want 2", n)
	}
}

// A viewer must not be able to authorize a node: it writes the node's owner.
func TestViewerCannotAuthorizeANode(t *testing.T) {
	f := newSnapshotFixture(t)
	viewerToken, err := GenerateToken(mustUserID(t, f.store, "viewer@vyra.local"), "viewer@vyra.local", f.cfg.JWTSecret)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	gateMux := http.NewServeMux()
	gateMux.HandleFunc("/api/authorize", func(w http.ResponseWriter, r *http.Request) {
		handleAuthorizeAPI(w, r, f.cfg, f.relay)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/authorize", strings.NewReader(`{"node_id":"node-1"}`))
	req.Header.Set("Authorization", "Bearer "+viewerToken)
	rec := httptest.NewRecorder()
	roleGate(gateMux, f.cfg, f.store).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer authorize through the role gate = %d, want 403 (body %q)", rec.Code, strings.TrimSpace(rec.Body.String()))
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/authorize", strings.NewReader(`{"node_id":"node-1"}`))
	req2.Header.Set("Authorization", "Bearer "+viewerToken)
	rec2 := httptest.NewRecorder()
	handleAuthorizeAPI(rec2, req2, f.cfg, f.relay)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("viewer authorize called directly on the handler = %d, want 403 (body %q)", rec2.Code, strings.TrimSpace(rec2.Body.String()))
	}
}

// The allowlist is the recurring bug class in this codebase: a route that does
// not authenticate itself gets waved through. Pin the exact set and say why.
func TestViewerAllowlistHoldsOnlySelfAuthenticatingRoutes(t *testing.T) {
	want := []string{"/auth/login", "/auth/logout", "/auth/register", "/cv/upload-snapshot", "/storage/sign"}
	var got []string
	for path := range viewerWriteAllowlist {
		got = append(got, path)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("viewer write allowlist = %v, want %v; every entry is skipped by the role gate, so it must authenticate itself inside the handler", got, want)
	}
}
