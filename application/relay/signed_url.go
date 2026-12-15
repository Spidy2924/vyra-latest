package relay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// mediaKinds are the object families that can be signed. Each kind is bound into
// the signature, so a snapshot signature cannot be replayed against a clip.
var mediaKinds = map[string]string{
	"snapshot": "/storage/snapshots/",
	"clip":     "/storage/clips/",
}

// signedMediaURLTTL is how long a minted object URL stays valid.
const signedMediaURLTTL = 10 * time.Minute

// signedURLSigner mints short-lived, single-object URLs.
//
// The session JWT used to be accepted in the query string for <img src> URLs,
// which put a full session token in logs, browser history and referrers. A
// signed URL instead carries only an expiry and an HMAC over the one object it
// unlocks, so a leaked URL cannot be used for anything else and stops working.
type signedURLSigner struct {
	key []byte
}

// newSignedURLSigner derives the signing key from the JWT secret, so no extra
// configuration is required and rotating the JWT secret rotates these too.
func newSignedURLSigner(jwtSecret string) *signedURLSigner {
	mac := hmac.New(sha256.New, []byte(jwtSecret))
	mac.Write([]byte("vyra-signed-media-url-v1"))
	return &signedURLSigner{key: mac.Sum(nil)}
}

// signature binds the object to the account and camera it was minted for, so a
// URL cannot be reused by another account or pointed at another file.
func (s *signedURLSigner) signature(kind, objectPath string, expires int64, userID int64, cameraID string) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(kind))
	mac.Write([]byte("\n"))
	mac.Write([]byte(objectPath))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strconv.FormatInt(expires, 10)))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strconv.FormatInt(userID, 10)))
	mac.Write([]byte("\n"))
	mac.Write([]byte(cameraID))
	return hex.EncodeToString(mac.Sum(nil))
}

// SignedURLFor returns a relative URL for one object, minted for one account and
// one camera, valid for ttl.
func (s *signedURLSigner) SignedURLFor(kind, objectPath string, userID int64, cameraID string, ttl time.Duration) (string, int64) {
	expires := time.Now().Add(ttl).Unix()
	prefix, ok := mediaKinds[kind]
	if !ok {
		return "", 0
	}
	q := "?exp=" + strconv.FormatInt(expires, 10) +
		"&uid=" + strconv.FormatInt(userID, 10) +
		"&cam=" + url.QueryEscape(cameraID) +
		"&sig=" + s.signature(kind, objectPath, expires, userID, cameraID)
	return prefix + objectPath + q, expires
}

// VerifySubject checks a presented signature and returns who it was minted for.
// The caller still has to check that the account can see that camera now, so
// revoking access kills URLs that are already out there.
func (s *signedURLSigner) VerifySubject(kind, objectPath string, expires int64, userID int64, cameraID, sig string) bool {
	if s == nil || sig == "" || expires < time.Now().Unix() || userID <= 0 || cameraID == "" {
		return false
	}
	want := s.signature(kind, objectPath, expires, userID, cameraID)
	return hmac.Equal([]byte(want), []byte(sig))
}

// CleanMediaPath normalizes an object path and refuses anything that could walk
// out of its directory.
func CleanMediaPath(raw string) (string, bool) {
	p := strings.TrimSpace(raw)
	p = strings.TrimPrefix(p, "/")
	for _, prefix := range []string{"storage/snapshots/", "storage/clips/"} {
		p = strings.TrimPrefix(p, prefix)
	}
	if p == "" || strings.Contains(p, "..") || strings.HasPrefix(p, "/") {
		return "", false
	}
	return p, true
}

// mediaObjectPath returns the object path a request is asking for, given the
// kind's URL prefix.
func mediaObjectPath(r *http.Request, kind string) (string, bool) {
	prefix := mediaKinds[kind]
	if !strings.HasPrefix(r.URL.Path, prefix) {
		return "", false
	}
	return CleanMediaPath(strings.TrimPrefix(r.URL.Path, prefix))
}

// requireMediaAccess authorizes a byte request and returns the account it was
// authorized for.
//
// Two ways in: a normal Authorization header (curl, API clients), or a signature
// minted for this one object. Either way the requester must own the camera the
// object belongs to, and a signature is re-checked against current ownership so
// that removing a camera or its owner kills URLs that are already in the wild.
func requireMediaAccess(w http.ResponseWriter, r *http.Request, cfg *Config, authStore *AuthStore, relay *Relay, kind string) (int64, bool) {
	objectPath, ok := mediaObjectPath(r, kind)
	if !ok {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return 0, false
	}

	if r.Header.Get("Authorization") != "" {
		userID, err := requireAuth(w, r, cfg, authStore)
		if err != nil {
			return 0, false
		}
		cameraID, err := relay.cameraForMediaObject(kind, objectPath)
		if err != nil {
			log.Printf("[Media] Refused %s %s: %v", kind, objectPath, err)
			http.Error(w, "Not found", http.StatusNotFound)
			return 0, false
		}
		if !relay.userCanAccessCamera(userID, cameraID) {
			log.Printf("[Media] User %d is not allowed camera %s (%s %s)", userID, cameraID, kind, objectPath)
			http.Error(w, "Forbidden", http.StatusForbidden)
			return 0, false
		}
		return userID, true
	}

	q := r.URL.Query()
	expires, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return 0, false
	}
	userID, err := strconv.ParseInt(q.Get("uid"), 10, 64)
	if err != nil {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return 0, false
	}
	cameraID := q.Get("cam")
	if !relay.signedURLs.VerifySubject(kind, objectPath, expires, userID, cameraID, q.Get("sig")) {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return 0, false
	}
	if !relay.userCanAccessCamera(userID, cameraID) {
		log.Printf("[Media] Signed URL for user %d camera %s is no longer valid (%s %s)", userID, cameraID, kind, objectPath)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return 0, false
	}
	return userID, true
}

// handleSignMediaURL mints a signed URL for one snapshot or clip.
// POST /storage/sign {"kind":"snapshot","path":"2026-02-11/x.jpg"}
func handleSignMediaURL(w http.ResponseWriter, r *http.Request, relay *Relay, userID int64) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Kind string `json:"kind"`
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	if _, ok := mediaKinds[req.Kind]; !ok {
		http.Error(w, "kind must be snapshot or clip", http.StatusBadRequest)
		return
	}
	objectPath, ok := CleanMediaPath(req.Path)
	if !ok {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}
	if relay == nil || relay.signedURLs == nil {
		http.Error(w, "signed URLs are not configured", http.StatusServiceUnavailable)
		return
	}
	url, expires, cameraID, err := relay.signMediaForUser(userID, req.Kind, objectPath, signedMediaURLTTL)
	if err == errCameraForbidden {
		log.Printf("[Media] Refused to sign %s %s for user %d: camera %s is not theirs", req.Kind, objectPath, userID, cameraID)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if err != nil {
		log.Printf("[Media] Cannot sign %s %s: %v", req.Kind, objectPath, err)
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"url":        url,
		"expires_at": time.Unix(expires, 0).UTC().Format(time.RFC3339),
		"camera_id":  cameraID,
	})
}

// logSignedURLState records that byte URLs are signed rather than token-bearing.
func logSignedURLState(signer *signedURLSigner) {
	if signer == nil {
		log.Printf("[Media] Signed media URLs are disabled")
		return
	}
	log.Printf("[Media] Snapshot and clip URLs are signed per object, valid for %s", signedMediaURLTTL)
}

// alertSnapshotURLTTL is longer than the dashboard's TTL because a webhook
// receiver may fetch the image well after the alert was delivered.
const alertSnapshotURLTTL = 24 * time.Hour
