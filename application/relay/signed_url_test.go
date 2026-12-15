package relay

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSignedURLRoundTrip(t *testing.T) {
	signer := newSignedURLSigner("test-secret")
	url, expires := signer.SignedURL("snapshot", "2026-12-15/snapshot_a1.jpg", time.Minute)
	if !strings.HasPrefix(url, "/storage/snapshots/2026-12-15/snapshot_a1.jpg?exp=") {
		t.Fatalf("unexpected URL shape: %s", url)
	}
	sig := url[strings.Index(url, "sig=")+4:]
	if !signer.Verify("snapshot", "2026-12-15/snapshot_a1.jpg", expires, sig) {
		t.Fatalf("a freshly minted signature did not verify")
	}
	// Same object, different kind: rejected.
	if signer.Verify("clip", "2026-12-15/snapshot_a1.jpg", expires, sig) {
		t.Fatalf("a snapshot signature verified as a clip signature")
	}
	// Same kind, different object: rejected.
	if signer.Verify("snapshot", "2026-12-15/snapshot_other.jpg", expires, sig) {
		t.Fatalf("a signature verified for a different object")
	}
	// Tampered signature: rejected.
	if signer.Verify("snapshot", "2026-12-15/snapshot_a1.jpg", expires, sig+"00") {
		t.Fatalf("a tampered signature verified")
	}
	// Another key: rejected.
	other := newSignedURLSigner("different-secret")
	if other.Verify("snapshot", "2026-12-15/snapshot_a1.jpg", expires, sig) {
		t.Fatalf("a signature verified under a different key")
	}
	// Expired: rejected.
	if signer.Verify("snapshot", "2026-12-15/snapshot_a1.jpg", time.Now().Add(-time.Second).Unix(), sig) {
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

func TestMediaAccessAcceptsSignatureAndRefusesSessionToken(t *testing.T) {
	cfg := &Config{JWTSecret: "test-secret"}
	authStore := &AuthStore{}
	signer := newSignedURLSigner("test-secret")

	// A session token in the query string is not accepted any more.
	token := "a.b.c"
	req := httptest.NewRequest(http.MethodGet, "/storage/snapshots/2026-12-15/snapshot_a1.jpg?token="+token, nil)
	if requireMediaAccess(httptest.NewRecorder(), req, cfg, authStore, signer, "snapshot") {
		t.Fatalf("a session token in the query string was accepted")
	}

	// A valid signature for this object is.
	url, _ := signer.SignedURL("snapshot", "2026-12-15/snapshot_a1.jpg", time.Minute)
	req = httptest.NewRequest(http.MethodGet, url, nil)
	rec := httptest.NewRecorder()
	if !requireMediaAccess(rec, req, cfg, authStore, signer, "snapshot") {
		t.Fatalf("a valid signature was refused: %d %s", rec.Code, rec.Body.String())
	}

	// The same signature on a different object is not.
	q := url[strings.Index(url, "?"):]
	req = httptest.NewRequest(http.MethodGet, "/storage/snapshots/2026-12-15/snapshot_b2.jpg"+q, nil)
	rec = httptest.NewRecorder()
	if requireMediaAccess(rec, req, cfg, authStore, signer, "snapshot") {
		t.Fatalf("a signature was accepted for a different object")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestSignedURLExpiryIsInTheFuture(t *testing.T) {
	signer := newSignedURLSigner("test-secret")
	_, expires := signer.SignedURL("clip", "2026-12-15/clip_x.mp4", time.Minute)
	if expires <= time.Now().Unix() {
		t.Fatalf("expiry %s is not in the future", strconv.FormatInt(expires, 10))
	}
}
