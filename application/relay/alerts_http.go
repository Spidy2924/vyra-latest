package relay

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
)

// handleAlertSettings serves the Alerts tab configuration.
// GET   /alerts/settings
// PATCH /alerts/settings  {enabled, webhook_url, webhook_secret, min_severity, email_to}
func handleAlertSettings(w http.ResponseWriter, r *http.Request, relay *Relay) {
	if relay.alerts == nil {
		http.Error(w, "alerts are not available", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		settings, err := relay.alerts.store.Settings()
		if err != nil {
			http.Error(w, "Failed to read alert settings", http.StatusInternalServerError)
			return
		}
		writeAlertJSON(w, settings)

	case http.MethodPatch, http.MethodPost, http.MethodPut:
		current, err := relay.alerts.store.Settings()
		if err != nil {
			http.Error(w, "Failed to read alert settings", http.StatusInternalServerError)
			return
		}
		var req struct {
			Enabled       *bool   `json:"enabled"`
			WebhookURL    *string `json:"webhook_url"`
			WebhookSecret *string `json:"webhook_secret"`
			MinSeverity   *string `json:"min_severity"`
			EmailTo       *string `json:"email_to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.Enabled != nil {
			current.Enabled = *req.Enabled
		}
		if req.WebhookURL != nil {
			current.WebhookURL = *req.WebhookURL
		}
		if req.WebhookSecret != nil {
			current.WebhookSecret = *req.WebhookSecret
		}
		if req.MinSeverity != nil {
			current.MinSeverity = *req.MinSeverity
		}
		if req.EmailTo != nil {
			current.EmailTo = *req.EmailTo
		}
		updated, err := relay.alerts.store.SaveSettings(current)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		relay.alerts.InvalidateSettings()
		log.Printf("[Alerts] Settings updated (enabled=%v, min_severity=%s, webhook=%v, email=%v)",
			updated.Enabled, updated.MinSeverity, updated.WebhookURL != "", updated.EmailTo != "")
		writeAlertJSON(w, updated)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleAlertDeliveries lists recent delivery attempts, newest first.
// GET /alerts/deliveries?limit=50
func handleAlertDeliveries(w http.ResponseWriter, r *http.Request, relay *Relay) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if relay.alerts == nil {
		http.Error(w, "alerts are not available", http.StatusServiceUnavailable)
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	deliveries, err := relay.alerts.store.RecentDeliveries(limit)
	if err != nil {
		http.Error(w, "Failed to read deliveries", http.StatusInternalServerError)
		return
	}
	writeAlertJSON(w, map[string]interface{}{"deliveries": deliveries})
}

// handleAlertTest posts a test payload to the configured webhook and reports the
// result synchronously so the operator sees success or the error immediately.
// POST /alerts/test
func handleAlertTest(w http.ResponseWriter, r *http.Request, relay *Relay) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if relay.alerts == nil {
		http.Error(w, "alerts are not available", http.StatusServiceUnavailable)
		return
	}
	settings, err := relay.alerts.store.Settings()
	if err != nil {
		http.Error(w, "Failed to read alert settings", http.StatusInternalServerError)
		return
	}
	delivery, err := relay.alerts.SendTest(settings)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success":  false,
			"error":    err.Error(),
			"delivery": delivery,
		})
		return
	}
	writeAlertJSON(w, map[string]interface{}{"success": true, "delivery": delivery})
}

func writeAlertJSON(w http.ResponseWriter, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}
