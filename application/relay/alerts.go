package relay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Alerts are the outbound half of the product: an event that gets persisted also
// gets pushed to a person through a webhook and, when SMTP is configured, email.
// Delivery attempts are recorded in alert_deliveries so a silent failure is
// visible in the UI and in the log.

const (
	alertChannelWebhook = "webhook"
	alertChannelEmail   = "email"

	alertStatusPending = "pending"
	alertStatusSent    = "sent"
	alertStatusFailed  = "failed"

	// Retries: three attempts with a short backoff. A demo or a local webhook
	// recovers from a restart in a few seconds; a permanently broken endpoint is
	// recorded as failed instead of retrying forever.
	alertMaxAttempts = 3
)

var alertBackoff = []time.Duration{1 * time.Second, 5 * time.Second}

var alertSeverityRank = map[string]int{"low": 1, "medium": 2, "high": 3}

// AlertSettings is the single row of alert configuration, edited from the
// dashboard's Alerts tab.
type AlertSettings struct {
	Enabled       bool   `json:"enabled"`
	WebhookURL    string `json:"webhook_url"`
	WebhookSecret string `json:"webhook_secret"`
	MinSeverity   string `json:"min_severity"`
	EmailTo       string `json:"email_to"`
	UpdatedAt     string `json:"updated_at,omitempty"`
}

// AlertDelivery is one attempted delivery, kept for the UI and for debugging.
type AlertDelivery struct {
	ID        string `json:"id"`
	EventID   string `json:"event_id"`
	AgentID   string `json:"agent_id"`
	Channel   string `json:"channel"`
	Target    string `json:"target"`
	Severity  string `json:"severity"`
	Status    string `json:"status"`
	Attempts  int    `json:"attempts"`
	LastError string `json:"last_error,omitempty"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// ── storage ──────────────────────────────────────────────────────────────────

type AlertStore struct {
	db *sql.DB
}

func NewAlertStore(db *sql.DB) *AlertStore {
	s := &AlertStore{db: db}
	if err := s.ensureSchema(); err != nil {
		log.Printf("[Alerts] Failed to create alert tables: %v", err)
	}
	return s
}

func (s *AlertStore) ensureSchema() error {
	if s == nil || s.db == nil {
		return errors.New("alert store has no database")
	}
	_, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS alert_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		enabled INTEGER NOT NULL DEFAULT 0,
		webhook_url TEXT NOT NULL DEFAULT '',
		webhook_secret TEXT NOT NULL DEFAULT '',
		min_severity TEXT NOT NULL DEFAULT 'medium',
		email_to TEXT NOT NULL DEFAULT '',
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS alert_deliveries (
		id TEXT PRIMARY KEY,
		event_id TEXT NOT NULL DEFAULT '',
		agent_id TEXT NOT NULL DEFAULT '',
		channel TEXT NOT NULL,
		target TEXT NOT NULL DEFAULT '',
		severity TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_alert_deliveries_created ON alert_deliveries(created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_alert_deliveries_event ON alert_deliveries(event_id);
	`)
	if err != nil {
		return err
	}

	// Seed from the environment the first time only, so an operator can set
	// ALERT_WEBHOOK_URL in .env and still edit it in the UI afterwards.
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM alert_settings").Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		enabled := 0
		url := strings.TrimSpace(os.Getenv("ALERT_WEBHOOK_URL"))
		secret := strings.TrimSpace(os.Getenv("ALERT_WEBHOOK_SECRET"))
		minSev := strings.TrimSpace(os.Getenv("ALERT_MIN_SEVERITY"))
		emailTo := strings.TrimSpace(os.Getenv("ALERT_EMAIL_TO"))
		if url != "" {
			enabled = 1
		}
		if minSev == "" {
			minSev = "medium"
		}
		if _, err := s.db.Exec(
			`INSERT INTO alert_settings (id, enabled, webhook_url, webhook_secret, min_severity, email_to, updated_at)
			 VALUES (1, ?, ?, ?, ?, ?, ?)`,
			enabled, url, secret, minSev, emailTo, time.Now(),
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *AlertStore) Settings() (AlertSettings, error) {
	var out AlertSettings
	var enabled int
	var updated time.Time
	err := s.db.QueryRow(
		`SELECT enabled, webhook_url, webhook_secret, min_severity, email_to, updated_at
		 FROM alert_settings WHERE id = 1`,
	).Scan(&enabled, &out.WebhookURL, &out.WebhookSecret, &out.MinSeverity, &out.EmailTo, &updated)
	if err != nil {
		return out, err
	}
	out.Enabled = enabled == 1
	out.UpdatedAt = updated.UTC().Format(time.RFC3339)
	return out, nil
}

func (s *AlertStore) SaveSettings(in AlertSettings) (AlertSettings, error) {
	minSeverity := strings.ToLower(strings.TrimSpace(in.MinSeverity))
	if minSeverity == "" {
		minSeverity = "medium"
	}
	if _, ok := alertSeverityRank[minSeverity]; !ok {
		return AlertSettings{}, fmt.Errorf("min_severity must be one of low, medium, high")
	}
	enabled := 0
	if in.Enabled {
		enabled = 1
	}
	_, err := s.db.Exec(
		`UPDATE alert_settings SET enabled = ?, webhook_url = ?, webhook_secret = ?, min_severity = ?, email_to = ?, updated_at = ?
		 WHERE id = 1`,
		enabled, strings.TrimSpace(in.WebhookURL), strings.TrimSpace(in.WebhookSecret),
		minSeverity, strings.TrimSpace(in.EmailTo), time.Now(),
	)
	if err != nil {
		return AlertSettings{}, err
	}
	return s.Settings()
}

func (s *AlertStore) CreateDelivery(d AlertDelivery) error {
	_, err := s.db.Exec(
		`INSERT INTO alert_deliveries (id, event_id, agent_id, channel, target, severity, status, attempts, last_error, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.EventID, d.AgentID, d.Channel, d.Target, d.Severity, d.Status, d.Attempts, d.LastError, d.CreatedAt, d.UpdatedAt,
	)
	return err
}

func (s *AlertStore) UpdateDelivery(id, status string, attempts int, lastError string) error {
	_, err := s.db.Exec(
		`UPDATE alert_deliveries SET status = ?, attempts = ?, last_error = ?, updated_at = ? WHERE id = ?`,
		status, attempts, lastError, time.Now(), id,
	)
	return err
}

func (s *AlertStore) RecentDeliveries(limit int) ([]AlertDelivery, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(
		`SELECT id, event_id, agent_id, channel, target, severity, status, attempts, last_error, created_at, updated_at
		 FROM alert_deliveries ORDER BY created_at DESC LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AlertDelivery, 0, limit)
	for rows.Next() {
		var d AlertDelivery
		var created, updated time.Time
		if err := rows.Scan(&d.ID, &d.EventID, &d.AgentID, &d.Channel, &d.Target, &d.Severity,
			&d.Status, &d.Attempts, &d.LastError, &created, &updated); err != nil {
			return nil, err
		}
		d.CreatedAt = created.UTC().Format(time.RFC3339)
		d.UpdatedAt = updated.UTC().Format(time.RFC3339)
		out = append(out, d)
	}
	return out, rows.Err()
}

// ── dispatcher ───────────────────────────────────────────────────────────────

// AlertPayload is what a webhook receives.
type AlertPayload struct {
	EventID         string   `json:"event_id"`
	AgentID         string   `json:"agent_id"`
	CameraID        string   `json:"camera_id,omitempty"`
	Severity        string   `json:"severity"`
	EventKind       string   `json:"event_kind,omitempty"`
	ActivityBrief   string   `json:"activity_brief,omitempty"`
	ViolationCount  int      `json:"violation_count,omitempty"`
	ViolationLabels []string `json:"violation_labels,omitempty"`
	SnapshotURL     string   `json:"snapshot_url,omitempty"`
	// SnapshotSignedURL is a short-lived URL an external receiver can actually
	// fetch, scoped to the camera's owner. SnapshotURL stays relative for
	// consumers that already join it with their own relay base.
	SnapshotSignedURL string   `json:"snapshot_signed_url,omitempty"`
	SnapshotPath      string   `json:"snapshot_path,omitempty"`
	PersonNames       []string `json:"person_names,omitempty"`
	CreatedAt         string   `json:"created_at"`
	Source            string   `json:"source"`
}

type alertJob struct {
	deliveryID string
	channel    string
	payload    AlertPayload
	settings   AlertSettings
}

// AlertDispatcher fans persisted events out to the configured channels.
type AlertDispatcher struct {
	store  *AlertStore
	client *http.Client
	queue  chan alertJob

	// signSnapshot mints a fetchable snapshot URL for a webhook receiver.
	signSnapshot func(cameraID, snapshotPath string) string

	settingsMu  sync.Mutex
	settings    AlertSettings
	settingsAt  time.Time
	settingsTTL time.Duration
	smtp        smtpConfig
	seenMu      sync.Mutex
	seen        map[string]time.Time
}

type smtpConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
}

// SetSnapshotSigner installs the hook that mints a signed snapshot URL for
// outbound alerts.
func (d *AlertDispatcher) SetSnapshotSigner(fn func(cameraID, snapshotPath string) string) {
	if d == nil {
		return
	}
	d.signSnapshot = fn
}

func NewAlertDispatcher(store *AlertStore) *AlertDispatcher {
	d := &AlertDispatcher{
		store:       store,
		client:      &http.Client{Timeout: 10 * time.Second},
		queue:       make(chan alertJob, 128),
		settingsTTL: 5 * time.Second,
		seen:        make(map[string]time.Time),
		smtp: smtpConfig{
			Host:     strings.TrimSpace(os.Getenv("SMTP_HOST")),
			Port:     envInt("SMTP_PORT", 587, 1, 65535),
			Username: os.Getenv("SMTP_USERNAME"),
			Password: os.Getenv("SMTP_PASSWORD"),
			From:     strings.TrimSpace(os.Getenv("SMTP_FROM")),
		},
	}
	if d.smtp.From == "" {
		d.smtp.From = d.smtp.Username
	}
	go d.run()
	return d
}

func (d *AlertDispatcher) settingsSnapshot() AlertSettings {
	d.settingsMu.Lock()
	defer d.settingsMu.Unlock()
	if time.Since(d.settingsAt) < d.settingsTTL {
		return d.settings
	}
	s, err := d.store.Settings()
	if err != nil {
		return d.settings
	}
	d.settings = s
	d.settingsAt = time.Now()
	return s
}

// InvalidateSettings makes the next event re-read the configuration, so a save
// in the dashboard takes effect immediately.
func (d *AlertDispatcher) InvalidateSettings() {
	d.settingsMu.Lock()
	d.settingsAt = time.Time{}
	d.settingsMu.Unlock()
}

func severityRank(severity string) int {
	if rank, ok := alertSeverityRank[strings.ToLower(strings.TrimSpace(severity))]; ok {
		return rank
	}
	// An event with no severity is treated as medium: suppressing a real
	// violation because a worker omitted the field is the worse failure.
	return alertSeverityRank["medium"]
}

// Notify is called after an event has been written to the database. It never
// blocks the caller and never fails the pipeline.
func (d *AlertDispatcher) Notify(agentID string, data, metadata map[string]interface{}, createdAt time.Time) {
	if d == nil {
		return
	}
	settings := d.settingsSnapshot()
	if !settings.Enabled {
		return
	}
	payload := buildAlertPayload(agentID, data, metadata, createdAt)
	if severityRank(payload.Severity) < severityRank(settings.MinSeverity) {
		return
	}
	// A webhook receiver cannot open a snapshot that needs a session, so sign one
	// for the camera's owner. The link expires; SnapshotURL stays as it was.
	if payload.SnapshotPath != "" && d.signSnapshot != nil {
		if signed := d.signSnapshot(payload.CameraID, payload.SnapshotPath); signed != "" {
			payload.SnapshotSignedURL = signed
		}
	}
	if payload.EventID != "" {
		d.seenMu.Lock()
		if _, dup := d.seen[payload.EventID]; dup {
			d.seenMu.Unlock()
			return
		}
		d.seen[payload.EventID] = time.Now()
		// Keep the dedupe map bounded.
		if len(d.seen) > 4096 {
			cutoff := time.Now().Add(-10 * time.Minute)
			for id, at := range d.seen {
				if at.Before(cutoff) {
					delete(d.seen, id)
				}
			}
		}
		d.seenMu.Unlock()
	}

	if settings.WebhookURL != "" {
		d.enqueue(alertChannelWebhook, settings.WebhookURL, payload, settings)
	}
	if emailTo := d.emailTarget(settings); emailTo != "" {
		d.enqueue(alertChannelEmail, emailTo, payload, settings)
	}
}

func (d *AlertDispatcher) emailTarget(settings AlertSettings) string {
	if strings.TrimSpace(settings.EmailTo) != "" {
		return strings.TrimSpace(settings.EmailTo)
	}
	if d.smtp.Host != "" {
		return strings.TrimSpace(os.Getenv("ALERT_EMAIL_TO"))
	}
	return ""
}

func (d *AlertDispatcher) enqueue(channel, target string, payload AlertPayload, settings AlertSettings) {
	delivery := AlertDelivery{
		ID:        uuid.New().String(),
		EventID:   payload.EventID,
		AgentID:   payload.AgentID,
		Channel:   channel,
		Target:    target,
		Severity:  payload.Severity,
		Status:    alertStatusPending,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := d.store.CreateDelivery(delivery); err != nil {
		log.Printf("[Alerts] Failed to record %s delivery: %v", channel, err)
	}
	job := alertJob{deliveryID: delivery.ID, channel: channel, payload: payload, settings: settings}
	select {
	case d.queue <- job:
	default:
		log.Printf("[Alerts] Delivery queue full, dropping %s alert for event %s", channel, payload.EventID)
		_ = d.store.UpdateDelivery(delivery.ID, alertStatusFailed, 0, "delivery queue full")
	}
}

func (d *AlertDispatcher) run() {
	for job := range d.queue {
		d.deliverWithRetries(job)
	}
}

func (d *AlertDispatcher) deliverWithRetries(job alertJob) {
	var lastErr error
	for attempt := 1; attempt <= alertMaxAttempts; attempt++ {
		var err error
		if job.channel == alertChannelEmail {
			err = d.sendEmail(job.settings, job.payload)
		} else {
			err = d.postWebhook(job.settings, job.payload)
		}
		if err == nil {
			_ = d.store.UpdateDelivery(job.deliveryID, alertStatusSent, attempt, "")
			log.Printf("[Alerts] Delivered %s alert for event %s (attempt %d)", job.channel, job.payload.EventID, attempt)
			return
		}
		lastErr = err
		_ = d.store.UpdateDelivery(job.deliveryID, alertStatusPending, attempt, err.Error())
		log.Printf("[Alerts] %s delivery for event %s failed (attempt %d/%d): %v",
			job.channel, job.payload.EventID, attempt, alertMaxAttempts, err)
		if attempt < alertMaxAttempts {
			time.Sleep(alertBackoff[minInt(attempt-1, len(alertBackoff)-1)])
		}
	}
	_ = d.store.UpdateDelivery(job.deliveryID, alertStatusFailed, alertMaxAttempts, lastErr.Error())
	log.Printf("[Alerts] Giving up on %s alert for event %s after %d attempts: %v",
		job.channel, job.payload.EventID, alertMaxAttempts, lastErr)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (d *AlertDispatcher) postWebhook(settings AlertSettings, payload AlertPayload) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, settings.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "vyra-alerts/1")
	req.Header.Set("X-VYRA-Event", payload.EventID)
	req.Header.Set("X-VYRA-Severity", payload.Severity)
	if settings.WebhookSecret != "" {
		mac := hmac.New(sha256.New, []byte(settings.WebhookSecret))
		mac.Write(body)
		req.Header.Set("X-VYRA-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (d *AlertDispatcher) sendEmail(settings AlertSettings, payload AlertPayload) error {
	if d.smtp.Host == "" {
		return errors.New("SMTP_HOST is not configured")
	}
	to := d.emailTarget(settings)
	if to == "" {
		return errors.New("no email recipient configured")
	}
	subject := fmt.Sprintf("[VYRA] %s alert: %s", strings.ToUpper(payload.Severity), firstNonEmpty(payload.EventKind, "detection"))
	body := fmt.Sprintf(
		"Event: %s\nCamera: %s\nSeverity: %s\nKind: %s\n%s\nSnapshot: %s\nTime: %s\n",
		payload.EventID, payload.CameraID, payload.Severity, payload.EventKind,
		payload.ActivityBrief, firstNonEmpty(payload.SnapshotSignedURL, payload.SnapshotURL), payload.CreatedAt,
	)
	msg := strings.Join([]string{
		"From: " + d.smtp.From,
		"To: " + to,
		"Subject: " + subject,
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"",
		body,
	}, "\r\n")

	addr := fmt.Sprintf("%s:%d", d.smtp.Host, d.smtp.Port)
	var auth smtp.Auth
	if d.smtp.Username != "" {
		auth = smtp.PlainAuth("", d.smtp.Username, d.smtp.Password, d.smtp.Host)
	}
	return smtp.SendMail(addr, auth, d.smtp.From, []string{to}, []byte(msg))
}

// SendTest posts a synthetic payload and returns the outcome synchronously, so
// the dashboard can tell the operator immediately whether the endpoint works.
func (d *AlertDispatcher) SendTest(settings AlertSettings) (AlertDelivery, error) {
	payload := AlertPayload{
		EventID:       "test-" + uuid.New().String(),
		AgentID:       "test",
		CameraID:      "test-camera",
		Severity:      "high",
		EventKind:     "test_alert",
		ActivityBrief: "VYRA test alert from the dashboard",
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		Source:        "webhook",
	}
	delivery := AlertDelivery{
		ID:        uuid.New().String(),
		EventID:   payload.EventID,
		Channel:   alertChannelWebhook,
		Target:    settings.WebhookURL,
		Severity:  payload.Severity,
		Status:    alertStatusPending,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if settings.WebhookURL == "" {
		return delivery, errors.New("no webhook URL configured")
	}
	_ = d.store.CreateDelivery(delivery)

	var lastErr error
	for attempt := 1; attempt <= alertMaxAttempts; attempt++ {
		lastErr = d.postWebhook(settings, payload)
		if lastErr == nil {
			delivery.Status = alertStatusSent
			delivery.Attempts = attempt
			_ = d.store.UpdateDelivery(delivery.ID, alertStatusSent, attempt, "")
			return delivery, nil
		}
		delivery.Attempts = attempt
		delivery.LastError = lastErr.Error()
		_ = d.store.UpdateDelivery(delivery.ID, alertStatusPending, attempt, lastErr.Error())
		if attempt < alertMaxAttempts {
			time.Sleep(alertBackoff[minInt(attempt-1, len(alertBackoff)-1)])
		}
	}
	delivery.Status = alertStatusFailed
	_ = d.store.UpdateDelivery(delivery.ID, alertStatusFailed, alertMaxAttempts, lastErr.Error())
	return delivery, lastErr
}

// ── payload construction ─────────────────────────────────────────────────────

func buildAlertPayload(agentID string, data, metadata map[string]interface{}, createdAt time.Time) AlertPayload {
	get := func(key string) string {
		if metadata != nil {
			if v, ok := metadata[key].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		if data != nil {
			if v, ok := data[key].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		return ""
	}
	payload := AlertPayload{
		EventID:       get("event_id"),
		AgentID:       agentID,
		CameraID:      firstNonEmpty(get("service_id"), get("camera_id")),
		Severity:      strings.ToLower(firstNonEmpty(get("severity"), "medium")),
		EventKind:     get("event_kind"),
		ActivityBrief: firstNonEmpty(get("activity_brief"), get("event_brief"), get("brief")),
		SnapshotPath:  get("snapshot_path"),
		CreatedAt:     createdAt.UTC().Format(time.RFC3339),
		Source:        "webhook",
	}
	if payload.SnapshotPath != "" {
		payload.SnapshotURL = "/storage/snapshots/" + strings.TrimPrefix(payload.SnapshotPath, "/")
	}
	if metadata != nil {
		if v, ok := metadata["violation_count"]; ok {
			payload.ViolationCount = toInt(v)
		}
		if labels, ok := metadata["violation_labels"].([]interface{}); ok {
			for _, l := range labels {
				if s, ok := l.(string); ok {
					payload.ViolationLabels = append(payload.ViolationLabels, s)
				}
			}
		}
		if names, ok := metadata["person_names"].([]interface{}); ok {
			for _, n := range names {
				if s, ok := n.(string); ok {
					payload.PersonNames = append(payload.PersonNames, s)
				}
			}
		}
	}
	return payload
}

func toInt(v interface{}) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case string:
		i, _ := strconv.Atoi(strings.TrimSpace(n))
		return i
	default:
		return 0
	}
}
