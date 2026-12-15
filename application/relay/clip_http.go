package relay

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// handleGetClip serves a recorded clip. Same auth and shape as snapshots:
// GET /storage/clips/<YYYY-MM-DD>/clip_<event>.mp4
func handleGetClip(w http.ResponseWriter, r *http.Request, relay *Relay) {
	if relay == nil || relay.clips == nil {
		http.Error(w, "clips are not available", http.StatusServiceUnavailable)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/storage/clips/")
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || strings.Contains(rel, "..") {
		http.Error(w, "Invalid clip path", http.StatusBadRequest)
		return
	}
	base := relay.clips.clipsDir()
	full := filepath.Join(base, filepath.Clean(rel))
	if !strings.HasPrefix(full, base) {
		http.Error(w, "Invalid clip path", http.StatusBadRequest)
		return
	}
	serveClipFile(w, r, full)
}

// serveClipFile streams one clip off disk, optionally as an attachment so a
// browser saves it instead of playing it inline.
func serveClipFile(w http.ResponseWriter, r *http.Request, full string) {
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		http.Error(w, "Clip not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	if r.URL.Query().Get("download") != "" {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(full)))
	}
	http.ServeFile(w, r, full)
}

// handleEventClip returns the clip row for one event, so a client can poll until
// the clip is ready.
// GET /events/{eventId}/clip
func handleEventClip(w http.ResponseWriter, r *http.Request, relay *Relay, eventID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if relay == nil || relay.clips == nil {
		http.Error(w, "clips are not available", http.StatusServiceUnavailable)
		return
	}
	clip, err := relay.clips.clipForEvent(eventID)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "pending"})
		return
	}
	if r.URL.Query().Get("download") != "" {
		base := relay.clips.clipsDir()
		full := filepath.Join(base, filepath.Clean(clip.Path))
		if strings.HasPrefix(full, base) {
			serveClipFile(w, r, full)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(clip)
}
