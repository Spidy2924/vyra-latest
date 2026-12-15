package relay

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type ICEServerConfig struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// Config holds all relay configuration loaded from environment
type Config struct {
	// Base directory
	AppDir          string
	StorageDir      string // Computed: AppDir + "/storage"
	DatabasePath    string // Computed: AppDir + "/database/relay.db"
	FrontendDistDir string // Built app dist directory served by the relay in local production mode

	// CV Configuration
	FrameInterval time.Duration
	BatchSize     int // Number of frames per batch

	// Ports
	RelayPort string // Port for WebSocket connections (nodes + workers) (e.g., "9020")
	APIPort   string // Port for HTTP API for browsers (e.g., "8020")

	// Dashboard
	DashboardURL string

	// Realtime Streams
	AutoRequestRealtimeStream bool // Auto-create streams for RTSP/MJPEG
	WebRTCIceServers          []ICEServerConfig

	// Security
	JWTSecret string // Secret for signing JWT tokens

	// Dev Mode
	DevImpersonate string // "", "true", or specific email like "dev@local"
	SignupEnabled  bool   // SIGNUP_ENABLED (default: false)

	// First-run admin bootstrap. Used only when the users table is empty.
	BootstrapAdminEmail    string // ADMIN_EMAIL (default: admin@vyra.local)
	BootstrapAdminPassword string // ADMIN_PASSWORD (default: generate a random one)
	BootstrapAdminName     string // ADMIN_NAME (default: Administrator)

	// Snapshot retention
	SnapshotRetentionDays int // Days to keep snapshots before auto-delete (default 7)

	// Process manager (optional — disabled when RootDir is empty)
	RootDir      string // VYRA_ROOT: absolute path to the VYRA project root
	EnginePort   string // ENGINE_PORT: port Bun engine listens on (default "5000")
	WorkerSecret string // WORKER_SECRET: shared secret for engine workers
	// AllowedOrigins is the WebSocket Origin allowlist: DASHBOARD_URL plus
	// anything in ALLOWED_ORIGINS. An upgrade with no Origin header (a native
	// client, a node, curl) is allowed; a browser origin must be on the list.
	AllowedOrigins []string
	// PublicAPIURL, when set, makes outbound links (the signed snapshot URL in an
	// alert) absolute instead of relative to whatever the receiver assumes.
	PublicAPIURL string

	// Process lifecycle policy
	ProcessSelfHealEnabled       bool          // PROCESS_SELF_HEAL_ENABLED (default: false)
	ProcessAutoStartDependencies bool          // PROCESS_AUTO_START_DEPENDENCIES (default: false)
	ProcessAutoStartEngine       bool          // PROCESS_AUTO_START_ENGINE (default: true)
	ProcessCleanupStaleWorkers   bool          // PROCESS_CLEANUP_STALE_WORKERS_ON_START (default: true)
	ProcessAutoScaleEnabled      bool          // PROCESS_AUTO_SCALE_ENABLED (default: false)
	ProcessAutoScaleMax          int           // PROCESS_AUTO_SCALE_MAX (default: 6)
	ProcessAutoScaleInterval     time.Duration // PROCESS_AUTO_SCALE_INTERVAL_SECONDS (default: 3s)
}

// LoadConfig loads and validates all configuration from environment
func LoadConfig() (*Config, error) {
	var missingVars []string
	var errors []string

	// ALL variables are required - no defaults
	appDir := os.Getenv("APP_DIR")
	if appDir == "" {
		missingVars = append(missingVars, "APP_DIR")
	}

	frameIntervalStr := os.Getenv("FRAME_INTERVAL_SECONDS")
	if frameIntervalStr == "" {
		missingVars = append(missingVars, "FRAME_INTERVAL_SECONDS")
	}

	relayPort := os.Getenv("RELAY_PORT")
	if relayPort == "" {
		missingVars = append(missingVars, "RELAY_PORT")
	}

	apiPort := os.Getenv("API_PORT")
	if apiPort == "" {
		missingVars = append(missingVars, "API_PORT")
	}

	dashboardURL := os.Getenv("DASHBOARD_URL")
	if dashboardURL == "" {
		missingVars = append(missingVars, "DASHBOARD_URL")
	}

	// Optional: Auto-request realtime streams (default: true)
	autoRequestRealtimeStream := true
	if val := os.Getenv("AUTO_REQUEST_REALTIME_STREAM"); val != "" {
		autoRequestRealtimeStream = val == "true" || val == "1"
	}

	webRTCIceServers := []ICEServerConfig{
		{URLs: []string{"stun:stun.l.google.com:19302"}},
	}
	if val := os.Getenv("WEBRTC_ICE_SERVERS_JSON"); val != "" {
		var parsed []ICEServerConfig
		if err := json.Unmarshal([]byte(val), &parsed); err != nil {
			errors = append(errors, fmt.Sprintf("WEBRTC_ICE_SERVERS_JSON must be valid JSON, got error: %v", err))
		} else {
			validated := make([]ICEServerConfig, 0, len(parsed))
			for i, srv := range parsed {
				urls := make([]string, 0, len(srv.URLs))
				for _, url := range srv.URLs {
					if url != "" {
						urls = append(urls, url)
					}
				}
				if len(urls) == 0 {
					errors = append(errors, fmt.Sprintf("WEBRTC_ICE_SERVERS_JSON[%d] must include at least one url", i))
					continue
				}
				validated = append(validated, ICEServerConfig{
					URLs:       urls,
					Username:   srv.Username,
					Credential: srv.Credential,
				})
			}
			if len(validated) > 0 {
				webRTCIceServers = validated
			}
		}
	}

	// Optional: Batch size (default: 10)
	batchSize := 10
	if val := os.Getenv("CV_FRAME_BATCH_SIZE"); val != "" {
		if parsed, err := strconv.Atoi(val); err == nil && parsed > 0 {
			batchSize = parsed
		} else {
			errors = append(errors, fmt.Sprintf("CV_FRAME_BATCH_SIZE must be a positive number, got: %s", val))
		}
	}

	// Optional: snapshot retention (default 7 days)
	snapshotRetentionDays := 7
	if val := os.Getenv("SNAPSHOT_RETENTION_DAYS"); val != "" {
		if parsed, err := strconv.Atoi(val); err == nil && parsed > 0 {
			snapshotRetentionDays = parsed
		}
	}

	// JWT secret for token signing
	jwtSecret := strings.TrimSpace(os.Getenv("JWT_SECRET"))

	// Dev impersonation mode (optional, default: disabled)
	devImpersonate := os.Getenv("DEV_IMPERSONATE")

	// Public signups are disabled by default; explicitly enable with SIGNUP_ENABLED=true.
	signupEnabled := parseBoolEnv(os.Getenv("SIGNUP_ENABLED"), false)

	// First-run admin bootstrap (only used when no account exists yet).
	bootstrapAdminEmail := strings.TrimSpace(os.Getenv("ADMIN_EMAIL"))
	bootstrapAdminPassword := os.Getenv("ADMIN_PASSWORD")
	bootstrapAdminName := strings.TrimSpace(os.Getenv("ADMIN_NAME"))
	if bootstrapAdminPassword != "" && len(strings.TrimSpace(bootstrapAdminPassword)) < 8 {
		errors = append(errors, "ADMIN_PASSWORD must be at least 8 characters")
	}

	// Stop if any required variables are missing
	if len(missingVars) > 0 {
		return nil, fmt.Errorf("missing required environment variables: %v\nPlease set them in .env file or environment", missingVars)
	}

	// Parse and validate durations (supports fractional seconds like 0.2 for 5 FPS)
	frameIntervalSeconds, err := strconv.ParseFloat(frameIntervalStr, 64)
	if err != nil || frameIntervalSeconds <= 0 {
		errors = append(errors, fmt.Sprintf("FRAME_INTERVAL_SECONDS must be a positive number, got: %s", frameIntervalStr))
	}
	frameInterval := time.Duration(frameIntervalSeconds * float64(time.Second))

	// Validate port number
	if _, err := strconv.Atoi(relayPort); err != nil {
		errors = append(errors, fmt.Sprintf("RELAY_PORT must be a number, got: %s", relayPort))
	}

	if _, err := strconv.Atoi(apiPort); err != nil {
		errors = append(errors, fmt.Sprintf("API_PORT must be a number, got: %s", apiPort))
	}

	if len(errors) > 0 {
		return nil, fmt.Errorf("configuration validation errors:\n%v", errors)
	}

	// Compute paths from APP_DIR
	storageDir := filepath.Join(appDir, "storage")
	databasePath := filepath.Join(appDir, "database", "relay.db")

	// Optional process manager settings
	rootDir := os.Getenv("VYRA_ROOT")
	enginePort := os.Getenv("ENGINE_PORT")
	if enginePort == "" {
		enginePort = "5000"
	}
	workerSecret := strings.TrimSpace(os.Getenv("WORKER_SECRET"))
	processSelfHealEnabled := parseBoolEnv(os.Getenv("PROCESS_SELF_HEAL_ENABLED"), false)
	processAutoStartDependencies := parseBoolEnv(os.Getenv("PROCESS_AUTO_START_DEPENDENCIES"), false)
	processAutoStartEngine := parseBoolEnv(os.Getenv("PROCESS_AUTO_START_ENGINE"), true)
	processCleanupStaleWorkers := parseBoolEnv(os.Getenv("PROCESS_CLEANUP_STALE_WORKERS_ON_START"), true)
	processAutoScaleEnabled := parseBoolEnv(os.Getenv("PROCESS_AUTO_SCALE_ENABLED"), false)
	processAutoScaleMax := 6
	if raw := strings.TrimSpace(os.Getenv("PROCESS_AUTO_SCALE_MAX")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			processAutoScaleMax = parsed
		} else {
			errors = append(errors, fmt.Sprintf("PROCESS_AUTO_SCALE_MAX must be a positive number, got: %s", raw))
		}
	}
	autoScaleIntervalSeconds := 3.0
	if raw := strings.TrimSpace(os.Getenv("PROCESS_AUTO_SCALE_INTERVAL_SECONDS")); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil && parsed > 0 {
			autoScaleIntervalSeconds = parsed
		} else {
			errors = append(errors, fmt.Sprintf("PROCESS_AUTO_SCALE_INTERVAL_SECONDS must be a positive number, got: %s", raw))
		}
	}
	autoScaleInterval := time.Duration(autoScaleIntervalSeconds * float64(time.Second))

	frontendDistDir := strings.TrimSpace(os.Getenv("FRONTEND_DIST_DIR"))
	if frontendDistDir == "" && strings.TrimSpace(rootDir) != "" {
		candidate := filepath.Join(rootDir, "application", "app", "dist")
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			frontendDistDir = candidate
		}
	}

	allowedOrigins := parseAllowedOrigins(dashboardURL, os.Getenv("ALLOWED_ORIGINS"))

	config := &Config{
		AppDir:                       appDir,
		StorageDir:                   storageDir,
		DatabasePath:                 databasePath,
		FrontendDistDir:              frontendDistDir,
		FrameInterval:                frameInterval,
		BatchSize:                    batchSize,
		RelayPort:                    relayPort,
		APIPort:                      apiPort,
		DashboardURL:                 dashboardURL,
		AutoRequestRealtimeStream:    autoRequestRealtimeStream,
		WebRTCIceServers:             webRTCIceServers,
		JWTSecret:                    jwtSecret,
		DevImpersonate:               devImpersonate,
		SignupEnabled:                signupEnabled,
		BootstrapAdminEmail:          bootstrapAdminEmail,
		BootstrapAdminPassword:       bootstrapAdminPassword,
		BootstrapAdminName:           bootstrapAdminName,
		SnapshotRetentionDays:        snapshotRetentionDays,
		RootDir:                      rootDir,
		EnginePort:                   enginePort,
		WorkerSecret:                 workerSecret,
		AllowedOrigins:               allowedOrigins,
		PublicAPIURL:                 strings.TrimSpace(os.Getenv("PUBLIC_API_URL")),
		ProcessSelfHealEnabled:       processSelfHealEnabled,
		ProcessAutoStartDependencies: processAutoStartDependencies,
		ProcessAutoStartEngine:       processAutoStartEngine,
		ProcessCleanupStaleWorkers:   processCleanupStaleWorkers,
		ProcessAutoScaleEnabled:      processAutoScaleEnabled,
		ProcessAutoScaleMax:          processAutoScaleMax,
		ProcessAutoScaleInterval:     autoScaleInterval,
	}

	// Log loaded configuration
	log.Printf("[Config] Loaded configuration:")
	log.Printf("[Config]   APP_DIR: %s", config.AppDir)
	log.Printf("[Config]   STORAGE_DIR: %s", config.StorageDir)
	log.Printf("[Config]   DATABASE_PATH: %s", config.DatabasePath)
	log.Printf("[Config]   FRAME_INTERVAL: %v", config.FrameInterval)
	log.Printf("[Config]   RELAY_PORT: %s (nodes + workers)", config.RelayPort)
	log.Printf("[Config]   API_PORT: %s", config.APIPort)
	log.Printf("[Config]   CV_FRAME_BATCH_SIZE: %d", config.BatchSize)
	log.Printf("[Config]   DASHBOARD_URL: %s", config.DashboardURL)
	log.Printf("[Config]   SIGNUP_ENABLED: %v", config.SignupEnabled)
	if config.BootstrapAdminEmail != "" || config.BootstrapAdminPassword != "" {
		email := config.BootstrapAdminEmail
		if email == "" {
			email = "admin@vyra.local (default)"
		}
		log.Printf("[Config]   ADMIN_EMAIL: %s (used only when no account exists)", email)
		if config.BootstrapAdminPassword == "" {
			log.Printf("[Config]   ADMIN_PASSWORD: not set, a random password will be generated on first run")
		}
	}
	log.Printf("[Config]   AUTO_REQUEST_REALTIME_STREAM: %v", config.AutoRequestRealtimeStream)
	log.Printf("[Config]   WEBRTC_ICE_SERVERS: %d configured", len(config.WebRTCIceServers))
	if config.FrontendDistDir != "" {
		log.Printf("[Config]   FRONTEND_DIST_DIR: %s", config.FrontendDistDir)
	}
	log.Printf("[Config]   PROCESS_SELF_HEAL_ENABLED: %v", config.ProcessSelfHealEnabled)
	log.Printf("[Config]   PROCESS_AUTO_START_DEPENDENCIES: %v", config.ProcessAutoStartDependencies)
	log.Printf("[Config]   PROCESS_AUTO_START_ENGINE: %v", config.ProcessAutoStartEngine)
	log.Printf("[Config]   PROCESS_CLEANUP_STALE_WORKERS_ON_START: %v", config.ProcessCleanupStaleWorkers)
	log.Printf("[Config]   PROCESS_AUTO_SCALE_ENABLED: %v", config.ProcessAutoScaleEnabled)
	log.Printf("[Config]   PROCESS_AUTO_SCALE_MAX: %d", config.ProcessAutoScaleMax)
	log.Printf("[Config]   PROCESS_AUTO_SCALE_INTERVAL: %v", config.ProcessAutoScaleInterval)
	if config.DevImpersonate != "" {
		log.Printf("[Config]   DEV_IMPERSONATE: %s", config.DevImpersonate)
	}

	// Both secrets are validated last, once every other value is in place, so a
	// placeholder fails the start instead of coming up with a known secret.
	if err := validateWorkerSecret(config.WorkerSecret); err != nil {
		return nil, fmt.Errorf("configuration validation errors:\n%v", err)
	}
	if err := validateJWTSecret(config.JWTSecret); err != nil {
		return nil, fmt.Errorf("configuration validation errors:\n%v", err)
	}

	return config, nil
}

func parseBoolEnv(raw string, fallback bool) bool {
	switch raw {
	case "1", "true", "TRUE", "yes", "YES", "on", "ON":
		return true
	case "0", "false", "FALSE", "no", "NO", "off", "OFF":
		return false
	default:
		return fallback
	}
}

// validateWorkerSecret refuses the placeholder the images shipped with, so a
// box cannot come up with a known shared secret between the relay, the engine
// and the workers.
func validateWorkerSecret(secret string) error {
	if secret == "" {
		return fmt.Errorf("WORKER_SECRET is not set. Generate one with `openssl rand -hex 24` and set it in .env")
	}
	lowered := strings.ToLower(secret)
	if lowered == "change-me" || lowered == "changeme" || lowered == "changeme123" {
		return fmt.Errorf("WORKER_SECRET is still the placeholder %q. Generate a real one with `openssl rand -hex 24`", secret)
	}
	if len(secret) < 16 {
		return fmt.Errorf("WORKER_SECRET must be at least 16 characters, got %d", len(secret))
	}
	return nil
}

// parseAllowedOrigins builds the WebSocket origin allowlist: the dashboard URL
// first, then any comma-separated extras from ALLOWED_ORIGINS. Entries are
// scheme://host[:port], lowercased, without a trailing slash.
func parseAllowedOrigins(dashboardURL, extra string) []string {
	out := make([]string, 0, 4)
	seen := make(map[string]struct{})
	add := func(raw string) {
		o := normalizeOrigin(raw)
		if o == "" {
			return
		}
		if _, dup := seen[o]; dup {
			return
		}
		seen[o] = struct{}{}
		out = append(out, o)
	}
	add(dashboardURL)
	for _, part := range strings.Split(extra, ",") {
		add(part)
	}
	return out
}

// normalizeOrigin reduces a URL or origin to scheme://host[:port].
func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + strings.ToLower(u.Host)
}

// validateJWTSecret refuses the placeholder this box used to ship with.
//
// The session JWTs and the signed snapshot/clip URLs are both signed with this
// value, so a deployment that kept the default had forgeable sessions and
// forgeable media URLs. There is no safe fallback: the relay refuses to start.
func validateJWTSecret(secret string) error {
	if secret == "" {
		return fmt.Errorf("JWT_SECRET is not set. Generate one with `openssl rand -hex 32` and set it in .env")
	}
	switch strings.ToLower(secret) {
	case "change-me-in-production", "change-me", "changeme", "change-me-in-prod", "secret", "jwt-secret":
		return fmt.Errorf("JWT_SECRET is still a known placeholder (%q). Generate a real one with `openssl rand -hex 32`", secret)
	}
	if len(secret) < 16 {
		return fmt.Errorf("JWT_SECRET must be at least 16 characters, got %d. Generate one with `openssl rand -hex 32`", len(secret))
	}
	return nil
}
