package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSignedURLRoundTrip(t *testing.T) {
	signer := newSignedURLSigner("test-secret")
	url, expires := signer.SignedURLFor("snapshot", "2026-12-15/snapshot_a1.jpg", 7, "cam-1", time.Minute)
	if !strings.HasPrefix(url, "/storage/snapshots/2026-12-15/snapshot_a1.jpg?exp=") {
		t.Fatalf("unexpected URL shape: %s", url)
	}
	if !strings.Contains(url, "uid=7") || !strings.Contains(url, "cam=cam-1") {
		t.Fatalf("URL does not carry the subject: %s", url)
	}
	sig := url[strings.Index(url, "sig=")+4:]
	if !signer.VerifySubject("snapshot", "2026-12-15/snapshot_a1.jpg", expires, 7, "cam-1", sig) {
		t.Fatalf("a freshly minted signature did not verify")
	}
	if signer.VerifySubject("clip", "2026-12-15/snapshot_a1.jpg", expires, 7, "cam-1", sig) {
		t.Fatalf("a snapshot signature verified as a clip signature")
	}
	if signer.VerifySubject("snapshot", "2026-12-15/snapshot_other.jpg", expires, 7, "cam-1", sig) {
		t.Fatalf("a signature verified for a different object")
	}
	if signer.VerifySubject("snapshot", "2026-12-15/snapshot_a1.jpg", expires, 8, "cam-1", sig) {
		t.Fatalf("a signature verified for a different account")
	}
	if signer.VerifySubject("snapshot", "2026-12-15/snapshot_a1.jpg", expires, 7, "cam-2", sig) {
		t.Fatalf("a signature verified for a different camera")
	}
	if signer.VerifySubject("snapshot", "2026-12-15/snapshot_a1.jpg", expires, 7, "cam-1", sig+"00") {
		t.Fatalf("a tampered signature verified")
	}
	other := newSignedURLSigner("different-secret")
	if other.VerifySubject("snapshot", "2026-12-15/snapshot_a1.jpg", expires, 7, "cam-1", sig) {
		t.Fatalf("a signature verified under a different key")
	}
	if signer.VerifySubject("snapshot", "2026-12-15/snapshot_a1.jpg", time.Now().Add(-time.Second).Unix(), 7, "cam-1", sig) {
		t.Fatalf("an expired signature verified")
	}
}

func TestCleanMediaPath(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"2026-12-15/x.jpg", "2026-12-15/x.jpg", true},
		{"/2026-12-15/x.jpg", "2026-12-15/x.jpg", true},
		{"storage/snapshots/2026-12-15/x.jpg", "2026-12-15/x.jpg", true},
		{"storage/clips/2026-12-15/clip_x.mp4", "2026-12-15/clip_x.mp4", true},
		{"../etc/passwd", "", false},
		{"2026-12-15/../../etc/passwd", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := CleanMediaPath(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Fatalf("CleanMediaPath(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestMediaAccessRefusesSessionTokenInQuery(t *testing.T) {
	f := newMediaFixture(t)
	req := httptest.NewRequest(http.MethodGet, "/storage/snapshots/2026-12-15/snapshot_a1.jpg?token=a.b.c", nil)
	rec := httptest.NewRecorder()
	if _, ok := requireMediaAccess(rec, req, f.cfg, f.authStore, f.relay, "snapshot"); ok {
		t.Fatalf("a session token in the query string was accepted")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}
