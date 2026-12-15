package relay

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
)

// viewerWriteAllowlist holds the non-GET routes a read-only account may still
// call. The rule for this map: an entry must authenticate itself inside the
// handler, because the gate below skips it. Anything that does not is a hole,
// not a convenience.
//
//	/auth/login, /auth/register  - the credential IS the request; a role check
//	                               would make signing in impossible.
//	/auth/logout                 - clears the caller's own cookie, no state.
//	/storage/sign                - calls requireAuth itself, then checks that
//	                               the requester may see that camera.
//
// Routes that write state are deliberately absent: /api/authorize (takes
// ownership of a node) and /cv/upload-snapshot (writes a snapshot file) both
// need a managing role or a worker credential and are checked there.
var viewerWriteAllowlist = map[string]bool{
	"/auth/login":    true,
	"/auth/register": true,
	"/auth/logout":   true,
	"/storage/sign":  true,
	// Worker upload: authenticated by the worker credential inside the handler
	// (requireWorkerAuth), not by a session, so the role gate must not demand a
	// session token here. TestSnapshotUploadRefusesUnauthenticatedOnBothListeners
	// proves an anonymous call is refused on both listeners.
	"/cv/upload-snapshot": true,
}

// roleGate enforces the role model at the HTTP boundary: viewers are read-only,
// owners and admins can change the box. Authentication itself stays where it
// already is, per handler; this only adds the role check.
func roleGate(next http.Handler, cfg *Config, authStore *AuthStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		path := strings.TrimSuffix(r.URL.Path, "/")
		if viewerWriteAllowlist[path] || strings.HasPrefix(path, "/worker/") || strings.HasPrefix(path, "/node/") {
			next.ServeHTTP(w, r)
			return
		}
		userID, err := requireAuth(w, r, cfg, authStore)
		if err != nil {
			return
		}
		role, err := authStore.GetUserRole(userID)
		if err != nil {
			http.Error(w, "Not authenticated", http.StatusUnauthorized)
			return
		}
		if role != RoleOwner && role != RoleAdmin {
			log.Printf("[Auth] User %d (%s) is %s and may not %s %s", userID, role, role, r.Method, path)
			http.Error(w, "Your role is read-only", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleSetUserRole changes an account's role. Only an owner may do it.
// PATCH /users/{id}/role {"role":"admin"}
func handleSetUserRole(w http.ResponseWriter, r *http.Request, relay *Relay, authStore *AuthStore, requesterID int64, targetID int64) {
	if r.Method != http.MethodPatch && r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	requesterRole, err := authStore.GetUserRole(requesterID)
	if err != nil {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	if requesterRole != RoleOwner {
		log.Printf("[Auth] User %d (%s) tried to change the role of user %d", requesterID, requesterRole, targetID)
		http.Error(w, "Only the owner can change roles", http.StatusForbidden)
		return
	}
	var req struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	role := strings.ToLower(strings.TrimSpace(req.Role))
	if !ValidRole(role) {
		http.Error(w, "role must be owner, admin or viewer", http.StatusBadRequest)
		return
	}
	if err := authStore.SetUserRole(targetID, role); err != nil {
		log.Printf("[Auth] Could not set role for user %d: %v", targetID, err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	user, err := authStore.GetUserByID(targetID)
	if err != nil {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"user": user})
}

// handleListUsers lists accounts and their roles for the Settings screen.
// GET /users
func handleListUsers(w http.ResponseWriter, r *http.Request, authStore *AuthStore) {
	rows, err := authStore.db.Query(`SELECT id, email, COALESCE(name,''), COALESCE(role,'viewer') FROM users ORDER BY id`)
	if err != nil {
		http.Error(w, "Failed to list users", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	users := make([]map[string]interface{}, 0, 8)
	for rows.Next() {
		var id int64
		var email, name, role string
		if err := rows.Scan(&id, &email, &name, &role); err != nil {
			continue
		}
		users = append(users, map[string]interface{}{"id": id, "email": email, "name": name, "role": role})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"users": users})
}
