package relay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func newAlertTestStore(t *testing.T) *AlertStore {
	t.Helper()
	db, err := NewDatabase(filepath.Join(t.TempDir(), "alerts.db"))
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewAlertStore(db.DB)
}

func TestAlertDeliversAndSigns(t *testing.T) {
	store := newAlertTestStore(t)
	if _, err := store.SaveSettings(AlertSettings{
		Enabled:       true,
		WebhookURL:    "http://example.invalid/hook",
		WebhookSecret: "s3cret",
		MinSeverity:   "medium",
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	var bodies [][]byte
	var signatures []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, body)
		signatures = append(signatures, r.Header.Get("X-VYRA-Signature"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	settings, err := store.Settings()
	if err != nil {
		t.Fatalf("Settings: %v", err)
	}
	settings.WebhookURL = srv.URL

	d := &AlertDispatcher{store: store, client: srv.Client(), settingsTTL: 0}
	payload := AlertPayload{EventID: "evt-1", AgentID: "agent-1", Severity: "high", Source: "webhook"}
	job := alertJob{deliveryID: "del-1", channel: alertChannelWebhook, payload: payload, settings: settings}
	if err := store.CreateDelivery(AlertDelivery{ID: "del-1", EventID: "evt-1", Channel: alertChannelWebhook,
		Target: srv.URL, Severity: "high", Status: alertStatusPending, CreatedAt: time.Now().Format(time.RFC3339), UpdatedAt: time.Now().Format(time.RFC3339)}); err != nil {
		t.Fatalf("CreateDelivery: %v", err)
	}
	d.deliverWithRetries(job)

	if len(bodies) != 1 {
		t.Fatalf("expected 1 delivery attempt, got %d", len(bodies))
	}
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(bodies[0])
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if signatures[0] != want {
		t.Fatalf("signature = %q, want %q", signatures[0], want)
	}
	deliveries, err := store.RecentDeliveries(5)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("RecentDeliveries: %v %v", deliveries, err)
	}
	if deliveries[0].Status != alertStatusSent || deliveries[0].Attempts != 1 {
		t.Fatalf("delivery = %+v, want sent after 1 attempt", deliveries[0])
	}
}

func TestAlertRetriesThenSucceeds(t *testing.T) {
	store := newAlertTestStore(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	settings := AlertSettings{Enabled: true, WebhookURL: srv.URL, MinSeverity: "low"}
	d := &AlertDispatcher{store: store, client: srv.Client(), settingsTTL: 0}
	if err := store.CreateDelivery(AlertDelivery{ID: "del-2", EventID: "evt-2", Channel: alertChannelWebhook,
		Target: srv.URL, Severity: "high", Status: alertStatusPending, CreatedAt: time.Now().Format(time.RFC3339), UpdatedAt: time.Now().Format(time.RFC3339)}); err != nil {
		t.Fatalf("CreateDelivery: %v", err)
	}
	d.deliverWithRetries(alertJob{
		deliveryID: "del-2",
		channel:    alertChannelWebhook,
		payload:    AlertPayload{EventID: "evt-2", Severity: "high"},
		settings:   settings,
	})

	if calls.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", calls.Load())
	}
	deliveries, _ := store.RecentDeliveries(5)
	if deliveries[0].Status != alertStatusSent || deliveries[0].Attempts != 3 {
		t.Fatalf("delivery = %+v, want sent after 3 attempts", deliveries[0])
	}
}

func TestAlertRecordsFailure(t *testing.T) {
	store := newAlertTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	d := &AlertDispatcher{store: store, client: srv.Client(), settingsTTL: 0}
	if err := store.CreateDelivery(AlertDelivery{ID: "del-3", EventID: "evt-3", Channel: alertChannelWebhook,
		Target: srv.URL, Severity: "high", Status: alertStatusPending, CreatedAt: time.Now().Format(time.RFC3339), UpdatedAt: time.Now().Format(time.RFC3339)}); err != nil {
		t.Fatalf("CreateDelivery: %v", err)
	}
	d.deliverWithRetries(alertJob{
		deliveryID: "del-3",
		channel:    alertChannelWebhook,
		payload:    AlertPayload{EventID: "evt-3", Severity: "high"},
		settings:   AlertSettings{WebhookURL: srv.URL, MinSeverity: "low"},
	})

	deliveries, _ := store.RecentDeliveries(5)
	if deliveries[0].Status != alertStatusFailed {
		t.Fatalf("status = %q, want failed", deliveries[0].Status)
	}
	if deliveries[0].LastError == "" {
		t.Fatal("expected the last error to be recorded")
	}
}

func TestAlertSeverityThreshold(t *testing.T) {
	store := newAlertTestStore(t)
	if _, err := store.SaveSettings(AlertSettings{Enabled: true, WebhookURL: "http://example.invalid", MinSeverity: "high"}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	d := NewAlertDispatcher(store)
	defer func() { d.InvalidateSettings() }()
	d.InvalidateSettings()

	// A medium event must not be enqueued when the floor is high.
	d.Notify("agent-1", map[string]interface{}{"brief": "person without helmet"},
		map[string]interface{}{"event_id": "evt-low", "severity": "medium"}, time.Now())
	deliveries, err := store.RecentDeliveries(5)
	if err != nil {
		t.Fatalf("RecentDeliveries: %v", err)
	}
	if len(deliveries) != 0 {
		t.Fatalf("expected no deliveries below the severity floor, got %+v", deliveries)
	}
}

func TestAlertSettingsValidation(t *testing.T) {
	store := newAlertTestStore(t)
	if _, err := store.SaveSettings(AlertSettings{Enabled: true, MinSeverity: "urgent"}); err == nil {
		t.Fatal("expected an error for an unknown severity")
	}
	saved, err := store.SaveSettings(AlertSettings{Enabled: true, MinSeverity: ""})
	if err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	if saved.MinSeverity != "medium" {
		t.Fatalf("min_severity = %q, want medium default", saved.MinSeverity)
	}
}

func TestBuildAlertPayload(t *testing.T) {
	payload := buildAlertPayload("agent-9",
		map[string]interface{}{"brief": "fall detected"},
		map[string]interface{}{
			"event_id":         "evt-9",
			"service_id":       "cam-1",
			"severity":         "HIGH",
			"event_kind":       "ppe_violation",
			"snapshot_path":    "2026-12-15/snapshot_1.jpg",
			"violation_count":  float64(2),
			"violation_labels": []interface{}{"NO-Hardhat", "NO-Vest"},
		},
		time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	if payload.Severity != "high" {
		t.Fatalf("severity = %q, want lowercased high", payload.Severity)
	}
	if payload.CameraID != "cam-1" || payload.ViolationCount != 2 {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	if payload.SnapshotURL != "/storage/snapshots/2026-12-15/snapshot_1.jpg" {
		t.Fatalf("snapshot url = %q", payload.SnapshotURL)
	}
	if len(payload.ViolationLabels) != 2 {
		t.Fatalf("labels = %v", payload.ViolationLabels)
	}
}
