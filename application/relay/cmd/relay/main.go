package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/unblink/unblink/relay"
)

func shutdownSignals() []os.Signal {
	return []os.Signal{
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGQUIT,
	}
}

func main() {
	// Load .env file if it exists (optional, won't error if missing)
	if err := godotenv.Load(); err != nil {
		log.Printf("[Main] No .env file found or error loading it (this is optional): %v", err)
	} else {
		log.Println("[Main] Loaded .env file")
	}

	// Load config to get ports from environment
	config, err := relay.LoadConfig()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	// Parse subcommands
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "database":
			handleDatabaseCommand()
			return
		case "node":
			handleNodeCommand(config)
			return
		case "-h", "--help", "help":
			printUsage()
			return
		}
	}

	// Run relay server
	relayAddr := ":" + config.RelayPort // WebSocket server for node connections (port 9020)
	apiAddr := ":" + config.APIPort     // HTTP API for browser clients (port 8020)

	launcherTag := os.Getenv("VYRA_LAUNCHER_TAG")
	guard, err := acquireRelayInstanceGuard(config.AppDir, os.Args, launcherTag)
	if err != nil {
		log.Fatalf("[Main] %v", err)
	}
	defer func() {
		if err := guard.Release(); err != nil {
			log.Printf("[Main] Failed to release relay lock: %v", err)
		}
	}()

	r := relay.NewRelay()

	authStore := relay.NewAuthStore(r.GetDB().DB)
	// Roles: add the column on an existing database and make the oldest account
	// the owner, which is the account bootstrap created.
	if err := authStore.EnsureRolesMigration(); err != nil {
		log.Fatalf("[Main] Could not set up user roles: %v", err)
	}
	r.SetAuthStore(authStore)

	// The dev@local account only exists for dev impersonation. Creating it on
	// every install leaves a seeded account whose random password nobody ever
	// sees, so it is gated behind DEV_IMPERSONATE.
	var devUser *relay.User
	if config.DevImpersonate != "" {
		devUser, err = authStore.EnsureDevUser()
		if err != nil {
			log.Printf("[Main] Warning: Failed to ensure dev user: %v", err)
		} else {
			log.Printf("[Main] Dev user 'dev@local' is ready")
		}
	}

	if err := bootstrapFirstAdmin(authStore, config); err != nil {
		log.Fatalf("[Main] %v", err)
	}

	// Rewrite any camera password still stored in the clear. This is a no-op
	// when CREDENTIAL_KEY is unset (the table keeps the plaintext row and refuses
	// new writes) or when every row is already ciphertext.
	if migrated, err := r.EncryptLegacyCameraPasswords(); err != nil {
		log.Printf("[Main] WARNING: could not encrypt existing camera passwords: %v", err)
	} else if migrated > 0 {
		log.Printf("[Main] Encrypted %d existing camera password(s) at rest", migrated)
	}

	// Create mock node for dev mode (for testing UI with impersonation)
	if config.DevImpersonate != "" && devUser != nil {
		nodeTable := relay.NewNodeTable(r.GetDB().DB)
		mockNode, devToken, err := nodeTable.EnsureDevMockNode(devUser.ID)
		if err != nil {
			log.Printf("[Main] Warning: Failed to ensure mock node: %v", err)
		} else {
			log.Printf("[Main] Mock node '%s' ready", mockNode.ID)

			// Write dev config file for the node
			devConfigPath, err := writeDevNodeConfig(devToken)
			if err != nil {
				log.Printf("[Main] Warning: Failed to write dev node config: %v", err)
			} else {
				log.Printf("[Main] Wrote dev node config: %s", devConfigPath)
			}
		}
	}

	// Start HTTP API server
	apiServer, err := relay.StartHTTPAPIServer(r, apiAddr, config)
	if err != nil {
		log.Printf("Failed to start HTTP API: %v", err)
		return
	}

	// Start WebSocket server
	wsServer, err := relay.StartWebSocketServerAsync(r, relayAddr)
	if err != nil {
		log.Printf("Failed to start WebSocket server: %v", err)
		return
	}

	// Handle shutdown signals
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, shutdownSignals()...)

	sig := <-sigChan
	log.Printf("[Main] Received %s, shutting down...", sig)

	// Create shutdown context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Shutdown HTTP API server
	if err := apiServer.Shutdown(ctx); err != nil {
		log.Printf("[Main] HTTP API shutdown error: %v", err)
	}

	// Shutdown WebSocket server
	if err := wsServer.Shutdown(ctx); err != nil {
		log.Printf("[Main] WebSocket server shutdown error: %v", err)
	}

	// Shutdown relay (close node connections)
	r.Shutdown()

	log.Println("[Main] Shutdown complete")
}

func handleDatabaseCommand() {
	if len(os.Args) < 3 {
		fmt.Println("Usage: relay database <command>")
		fmt.Println("Commands:")
		fmt.Println("  delete  Delete the database directory")
		os.Exit(1)
	}

	switch os.Args[2] {
	case "delete":
		deleteDatabase()
	default:
		fmt.Printf("Unknown database command: %s\n", os.Args[2])
		fmt.Println("Available commands: delete")
		os.Exit(1)
	}
}

func deleteDatabase() {
	// Load config to get database path
	config, err := relay.LoadConfig()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	// Delete the entire database directory (containing relay.db and -wal files)
	dbDir := config.AppDir + "/database"

	// Check if directory exists
	if _, err := os.Stat(dbDir); os.IsNotExist(err) {
		log.Printf("Database directory does not exist: %s", dbDir)
		return
	}

	// Confirm deletion
	fmt.Printf("Are you sure you want to delete the database directory at %s? (yes/no): ", dbDir)
	var response string
	fmt.Scanln(&response)

	if response != "yes" {
		fmt.Println("Deletion cancelled")
		return
	}

	// Delete the entire directory
	if err := os.RemoveAll(dbDir); err != nil {
		log.Fatalf("Failed to delete database directory: %v", err)
	}

	log.Printf("Database directory deleted: %s", dbDir)
}

// bootstrapFirstAdmin creates the first account on a fresh install.
//
// Signups are disabled by default, so without this a clean database has no
// account anyone can log into. ADMIN_EMAIL / ADMIN_PASSWORD drive it when set;
// otherwise a random password is generated and written to
// <APP_DIR>/first-run-admin.txt (0600). It is never logged.
func bootstrapFirstAdmin(authStore *relay.AuthStore, config *relay.Config) error {
	count, err := authStore.CountUsers()
	if err != nil {
		return fmt.Errorf("failed to count users: %w", err)
	}
	if count > 0 {
		return nil
	}

	user, generatedPassword, created, err := authStore.BootstrapAdmin(
		config.BootstrapAdminEmail, config.BootstrapAdminPassword, config.BootstrapAdminName,
	)
	if err != nil {
		return fmt.Errorf("failed to create the first admin account: %w", err)
	}
	if !created {
		return nil
	}

	log.Printf("[Bootstrap] Created the first admin account: %s", user.Email)
	if generatedPassword == "" {
		log.Printf("[Bootstrap] Password taken from ADMIN_PASSWORD")
		return nil
	}

	credentialsPath := filepath.Join(config.AppDir, "first-run-admin.txt")
	body := fmt.Sprintf(
		"VYRA first-run admin\nemail: %s\npassword: %s\n\nStore this password somewhere safe, then delete this file.\nTo choose your own instead, set ADMIN_EMAIL and ADMIN_PASSWORD before the first start.\n",
		user.Email, generatedPassword,
	)
	// The password goes to the file and nowhere else: not the log, not stdout.
	// A relay that logged it would leak the first admin credential into every
	// log shipper and container journal on the box.
	if err := os.WriteFile(credentialsPath, []byte(body), 0600); err != nil {
		return fmt.Errorf(
			"generated a first-run admin password but could not write it to %s: %w\n"+
				"Fix the permissions on APP_DIR, or set ADMIN_EMAIL and ADMIN_PASSWORD "+
				"before the first start to choose the password yourself",
			credentialsPath, err)
	}
	log.Printf("[Bootstrap] Generated admin password written to %s (0600). Read it there, then delete the file.", credentialsPath)
	return nil
}

func writeDevNodeConfig(token string) (string, error) {
	// Use a fixed path in /tmp so the node can find it
	devConfigPath := "/tmp/unblink-dev-config.hujson"

	// Dev node config template
	configContent := `{
  // Relay server WebSocket URL
  "relay_address": "ws://localhost:9020/node/connect",

  // Node ID (matches the mock node created by relay in dev mode)
  "node_id": "mock-dev-1",

  // Dev token (auto-generated by relay)
  "token": "` + token + `",

  // Auto-reconnect configuration
  "reconnect": {
    "enabled": true,
    "max_num_attempts": 10
  },

  // Mock services for development testing
  "services": [
    {
      "id": "mock-cam-1",
      "name": "Dev Camera 1",
      "type": "rtsp",
      "addr": "127.0.0.1",
      "port": 8001,
      "path": "/stream"
    },
    {
      "id": "mock-cam-2",
      "name": "Dev Camera 2",
      "type": "rtsp",
      "addr": "127.0.0.1",
      "port": 8002,
      "path": "/stream"
    },
    {
      "id": "mock-cam-3",
      "name": "Dev Camera 3",
      "type": "mjpeg",
      "addr": "127.0.0.1",
      "port": 8003,
      "path": "/stream"
    }
  ]
}
`
	if err := os.WriteFile(devConfigPath, []byte(configContent), 0644); err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}

	return devConfigPath, nil
}

// handleNodeCommand implements `relay node ...` subcommands.
func handleNodeCommand(config *relay.Config) {
	if len(os.Args) < 3 || os.Args[2] != "enroll" {
		fmt.Println("Usage: relay node enroll --email <account> [--name <node name>] [--json]")
		os.Exit(1)
	}

	fs := flag.NewFlagSet("node enroll", flag.ExitOnError)
	email := fs.String("email", "", "email of the account that will own the node")
	name := fs.String("name", "VYRA Node", "display name for the node")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	_ = fs.Parse(os.Args[3:])

	node, token, err := relay.EnrollNode(config.DatabasePath, *email, *name)
	if err != nil {
		log.Fatalf("[Node] %v", err)
	}

	if *asJSON {
		out := map[string]string{
			"node_id":    node.ID,
			"node_token": token,
			"name":       *name,
			"relay_ws":   "ws://127.0.0.1:" + config.RelayPort + "/node/connect",
		}
		encoded, _ := json.Marshal(out)
		fmt.Println(string(encoded))
		return
	}

	fmt.Printf("Node enrolled\n")
	fmt.Printf("  id:    %s\n", node.ID)
	fmt.Printf("  name:  %s\n", *name)
	fmt.Printf("  token: %s\n", token)
}

func printUsage() {
	fmt.Println("Usage: relay [command]")
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Println("  database delete                          Delete the database file")
	fmt.Println("  node enroll --email <account> [--name N] Enroll a node and print its token")
	fmt.Println("  help, -h                                 Show this help message")
}
