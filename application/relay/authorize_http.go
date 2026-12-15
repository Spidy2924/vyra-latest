package relay

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
)

// handleAuthorizeAPI processes the authorization request
func handleAuthorizeAPI(w http.ResponseWriter, r *http.Request, cfg *Config, relay *Relay) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Check authentication via JWT Authorization header
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return
	}

	tokenString := strings.TrimPrefix(authHeader, "Bearer ")
	if tokenString == authHeader {
		http.Error(w, "Invalid authorization header format", http.StatusUnauthorized)
		return
	}

	claims, err := ValidateToken(tokenString, cfg.JWTSecret)
	if err != nil {
		log.Printf("[HTTP] Token validation failed: %v", err)
		http.Error(w, "Invalid token", http.StatusUnauthorized)
		return
	}

	// Parse JSON request
	var req struct {
		NodeID string `json:"node_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	if req.NodeID == "" {
		http.Error(w, "Missing node_id", http.StatusBadRequest)
		return
	}

	// Check if node is already authorized
	var ownerID interface{}
	err = relay.db.DB.QueryRow("SELECT owner_id FROM nodes WHERE id = ?", req.NodeID).Scan(&ownerID)
	if err == nil && ownerID != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": "Node already authorized",
			"node_id": req.NodeID,
		})
		return
	}

	// Generate token
	token, err := generateSecureToken()
	if err != nil {
		log.Printf("[HTTP] Failed to generate token: %v", err)
		http.Error(w, "Authorization failed", http.StatusInternalServerError)
		return
	}

	// Insert or update node with token and owner
	// Use INSERT OR REPLACE to handle case where node row exists but has no owner
	// Try UPDATE first (no conflict clause)
	res, err := relay.db.DB.Exec(
		"UPDATE nodes SET token = ?, owner_id = ?, name = ?, authorized_at = datetime('now') WHERE id = ?",
		token, claims.UserID, nil, req.NodeID,
	)
	if err != nil {
		log.Printf("[HTTP] Failed to update node: %v", err)
		http.Error(w, "Authorization failed", http.StatusInternalServerError)
		return
	}

	rows, err := res.RowsAffected()
	if err != nil {
		log.Printf("[HTTP] Failed to read affected rows: %v", err)
		http.Error(w, "Authorization failed", http.StatusInternalServerError)
		return
	}

	// If no row existed, INSERT (still no conflict clause)
	if rows == 0 {
		_, err = relay.db.DB.Exec(
			"INSERT INTO nodes (id, token, owner_id, name, authorized_at) VALUES (?, ?, ?, ?, datetime('now'))",
			req.NodeID, token, claims.UserID, nil,
		)
		if err != nil {
			log.Printf("[HTTP] Failed to insert node: %v", err)
			http.Error(w, "Authorization failed", http.StatusInternalServerError)
			return
		}
	}

	if err != nil {
		log.Printf("[HTTP] Failed to insert node: %v", err)
		http.Error(w, "Authorization failed", http.StatusInternalServerError)
		return
	}

	// Send token to node via TCP connection
	relay.SendTokenToNode(req.NodeID, token)

	log.Printf("[HTTP] Node %s authorized by user %d", req.NodeID, claims.UserID)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Node authorized successfully",
		"node_id": req.NodeID,
	})
}

// requireAuth is a middleware that requires authentication and returns the userID
func requireAuth(w http.ResponseWriter, r *http.Request, cfg *Config, authStore *AuthStore) (int64, error) {
	// Check for dev impersonation header (ONLY if enabled)
	if cfg.DevImpersonate != "" {
		if email := r.Header.Get("X-Dev-Impersonate"); email != "" {
			user, err := authStore.GetUserByEmail(email)
			if err != nil {
				log.Printf("[HTTP] Dev impersonation failed for email %s: %v", email, err)
				http.Error(w, "User not found for impersonation", http.StatusNotFound)
				return 0, err
			}
			log.Printf("[HTTP] Dev impersonation: %s (ID: %d)", email, user.ID)
			return user.ID, nil
		}
	}

	// Normal JWT authentication, from the Authorization header only. A session
	// token in the query string is refused: it used to be accepted for <img>
	// URLs, which leaked it into logs, history and referrers. Byte URLs use
	// signed per-object URLs instead (see signed_url.go).
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return 0, http.ErrNoCookie
	}
	tokenString := strings.TrimPrefix(authHeader, "Bearer ")
	if tokenString == authHeader {
		http.Error(w, "Invalid authorization header format", http.StatusUnauthorized)
		return 0, http.ErrNoCookie
	}

	claims, err := ValidateToken(tokenString, cfg.JWTSecret)
	if err != nil {
		log.Printf("[HTTP] Token validation failed: %v", err)
		http.Error(w, "Invalid token", http.StatusUnauthorized)
		return 0, err
	}
	return claims.UserID, nil
}
