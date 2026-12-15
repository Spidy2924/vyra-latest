package relay

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Media objects belong to one camera, and a camera belongs to one account.
// These helpers answer both halves of that question, and they are the only
// place the media handlers learn who is allowed to read an object.

// cameraForMediaObject resolves the camera a snapshot or clip belongs to.
//
// A clip knows its camera directly. A snapshot is matched through the Timeline
// sighting that recorded it, or failing that through the agent event whose
// metadata names the file. An object that cannot be attributed is an error: an
// unattributable file has no owner to check, so it is not served.
func (r *Relay) cameraForMediaObject(kind, objectPath string) (string, error) {
	if r == nil || r.db == nil {
		return "", fmt.Errorf("no database")
	}
	switch kind {
	case "clip":
		var serviceID string
		err := r.db.QueryRow(`SELECT service_id FROM event_clips WHERE path = ? ORDER BY created_at DESC LIMIT 1`, objectPath).Scan(&serviceID)
		if err == sql.ErrNoRows {
			return "", fmt.Errorf("no clip record for %s", objectPath)
		}
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(serviceID), nil
	case "snapshot":
		var serviceID string
		err := r.db.QueryRow(
			`SELECT COALESCE(service_id,'') FROM person_sightings WHERE snapshot_path = ? ORDER BY created_at DESC LIMIT 1`,
			objectPath).Scan(&serviceID)
		if err == nil && strings.TrimSpace(serviceID) != "" {
			return strings.TrimSpace(serviceID), nil
		}
		if err != nil && err != sql.ErrNoRows {
			return "", err
		}
		// Fall back to the agent event that carried this snapshot.
		rows, err := r.db.Query(
			`SELECT metadata FROM agent_events WHERE metadata LIKE ? ORDER BY created_at DESC LIMIT 5`,
			`%`+objectPath+`%`)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			var raw sql.NullString
			if err := rows.Scan(&raw); err != nil {
				continue
			}
			if !raw.Valid {
				continue
			}
			var md map[string]interface{}
			if err := json.Unmarshal([]byte(raw.String), &md); err != nil {
				continue
			}
			path, _ := md["snapshot_path"].(string)
			if strings.TrimPrefix(path, "/") != objectPath {
				continue
			}
			for _, key := range []string{"service_id", "camera_id"} {
				if v, ok := md[key].(string); ok && strings.TrimSpace(v) != "" {
					return strings.TrimSpace(v), nil
				}
			}
		}
		return "", fmt.Errorf("no camera record for snapshot %s", objectPath)
	default:
		return "", fmt.Errorf("unknown media kind %q", kind)
	}
}

// cameraOwner returns the account that owns a camera.
func (r *Relay) cameraOwner(cameraID string) (int64, error) {
	if r == nil || r.db == nil || strings.TrimSpace(cameraID) == "" {
		return 0, fmt.Errorf("no camera")
	}
	var owner int64
	err := r.db.QueryRow(`SELECT user_id FROM cameras WHERE id = ?`, cameraID).Scan(&owner)
	if err == sql.ErrNoRows {
		return 0, fmt.Errorf("camera %s not found", cameraID)
	}
	return owner, err
}

// userCanAccessCamera reports whether this account may read a camera: the owner
// of the camera, or an account with a managing role (owner/admin), which
// administers the whole box.
func (r *Relay) userCanAccessCamera(userID int64, cameraID string) bool {
	owner, err := r.cameraOwner(cameraID)
	if err != nil {
		return false
	}
	if owner == userID {
		return true
	}
	if r.authStore != nil {
		if role, err := r.authStore.GetUserRole(userID); err == nil {
			if role == RoleOwner || role == RoleAdmin {
				return true
			}
		}
	}
	return false
}

// signMediaForUser mints a URL for an object only if this account owns the
// camera the object belongs to. The camera and the account are bound into the
// signature, so a URL cannot be reused by another account or for another file.
func (r *Relay) signMediaForUser(userID int64, kind, objectPath string, ttl time.Duration) (string, int64, string, error) {
	cameraID, err := r.cameraForMediaObject(kind, objectPath)
	if err != nil {
		return "", 0, "", err
	}
	if !r.userCanAccessCamera(userID, cameraID) {
		return "", 0, cameraID, errCameraForbidden
	}
	if r.signedURLs == nil {
		return "", 0, cameraID, fmt.Errorf("signed URLs are not configured")
	}
	url, expires := r.signedURLs.SignedURLFor(kind, objectPath, userID, cameraID, ttl)
	return url, expires, cameraID, nil
}

// errCameraForbidden is returned when the requester does not own the camera.
var errCameraForbidden = fmt.Errorf("you do not have access to this camera")
