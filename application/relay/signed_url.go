package relay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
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

func (s *signedURLSigner) signature(kind, objectPath string, expires int64) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(kind))
	mac.Write([]byte("\n"))
	mac.Write([]byte(objectPath))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strconv.FormatInt(expires, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// SignedURL returns a relative URL for one object, valid for ttl.
func (s *signedURLSigner) SignedURL(kind, objectPath string, ttl time.Duration) (string, int64) {
	expires := time.Now().Add(ttl).Unix()
	prefix, ok := mediaKinds[kind]
	if !ok {
		return "", 0
	}
	q := "?exp=" + strconv.FormatInt(expires, 10) + "&sig=" + s.signature(kind, objectPath, expires)
	return prefix + objectPath + q, expires
}

// Verify checks a presented signature for one object.
func (s *signedURLSigner) Verify(kind, objectPath string, expires int64, sig string) bool {
	if s == nil || sig == "" || expires < time.Now().Unix() {
		return false
	}
	want := s.signature(kind, objectPath, expires)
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

// requireMediaAccess authorizes a byte request: either a normal Authorization
// header (curl, API clients) or a signature scoped to this one object.
func requireMediaAccess(w http.ResponseWriter, r *http.Request, cfg *Config, authStore *AuthStore, signer *signedURLSigner, kind string) bool {
	if r.Header.Get("Authorization") != "" {
		if _, err := requireAuth(w, r, cfg, authStore); err != nil {
			return false
		}
		return true
	}
	objectPath, ok := mediaObjectPath(r, kind)
	if !ok {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return false
	}
	q := r.URL.Query()
	expires, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || !signer.Verify(kind, objectPath, expires, q.Get("sig")) {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return false
	}
	return true
}

// handleSignMediaURL mints a signed URL for one snapshot or clip.
// POST /storage/sign {"kind":"snapshot","path":"2026-02-11/x.jpg"}
func handleSignMediaURL(w http.ResponseWriter, r *http.Request, relay *Relay) {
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
	url, expires := relay.signedURLs.SignedURL(req.Kind, objectPath, signedMediaURLTTL)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"url":        url,
		"expires_at": time.Unix(expires, 0).UTC().Format(time.RFC3339),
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
