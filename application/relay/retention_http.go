package relay

import (
	"encoding/json"
	"net/http"
)

// handleRetentionStatus reports the policy and the last sweep.
// GET /system/retention
func handleRetentionStatus(w http.ResponseWriter, r *http.Request, relay *Relay) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if relay.retention == nil {
		http.Error(w, "retention is not available", http.StatusServiceUnavailable)
		return
	}
	cfg := relay.retention.config
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"enabled":                 cfg.Enabled,
		"snapshot_retention_days": cfg.SnapshotDays,
		"event_retention_days":    cfg.EventDays,
		"alert_record_days":       cfg.AlertRecordDays,
		"sweep_interval_minutes":  int(cfg.SweepInterval.Minutes()),
		"last_sweep":              relay.retention.LastResult(),
	})
}

// handleRetentionSweep runs the policy immediately.
// POST /system/retention/sweep
func handleRetentionSweep(w http.ResponseWriter, r *http.Request, relay *Relay) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if relay.retention == nil {
		http.Error(w, "retention is not available", http.StatusServiceUnavailable)
		return
	}
	result, err := relay.retention.Sweep()
	if err != nil {
		http.Error(w, "Retention sweep failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}
