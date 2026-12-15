package relay

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSecretBoxRoundTrip(t *testing.T) {
	box, err := NewSecretBox("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("NewSecretBox: %v", err)
	}
	sealed, err := box.Seal("hunter2")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !IsEncrypted(sealed) {
		t.Fatalf("sealed value is not marked encrypted: %q", sealed)
	}
	if strings.Contains(sealed, "hunter2") {
		t.Fatalf("ciphertext contains the plaintext")
	}
	plain, err := box.Open(sealed)
	if err != nil || plain != "hunter2" {
		t.Fatalf("Open: %q, %v", plain, err)
	}
	// Two seals of the same value differ: the nonce is random.
	again, _ := box.Seal("hunter2")
	if again == sealed {
		t.Fatalf("two seals produced the same ciphertext")
	}
	// A different key cannot read it.
	other, _ := NewSecretBox("ffffffffffffffffffffffffffffffff")
	if _, err := other.Open(sealed); err == nil {
		t.Fatalf("a different key decrypted the value")
	}
	// Plaintext rows written before encryption still read back unchanged.
	if legacy, err := box.Open("plain-old-password"); err != nil || legacy != "plain-old-password" {
		t.Fatalf("legacy plaintext row: %q, %v", legacy, err)
	}
}

func TestSecretBoxMissingKey(t *testing.T) {
	if _, err := NewSecretBox(""); err != ErrNoCredentialKey {
		t.Fatalf("expected ErrNoCredentialKey, got %v", err)
	}
	if _, err := NewSecretBox("short"); err == nil {
		t.Fatalf("expected a short passphrase to be rejected")
	}
	// A nil box refuses to seal and still reads plaintext.
	var nilBox *SecretBox
	if _, err := nilBox.Seal("x"); err != ErrNoCredentialKey {
		t.Fatalf("expected ErrNoCredentialKey from a nil box, got %v", err)
	}
}

func TestCameraPasswordEncryptedAtRestAndMigrated(t *testing.T) {
	dir := t.TempDir()
	db, err := NewDatabase(filepath.Join(dir, "cameras.db"))
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	defer db.Close()

	table := NewCameraTable(db.DB)
	// Without a key a password is refused, not stored in the clear.
	if _, err := table.CreateCamera("Lobby", "rtsp", "10.0.0.5", 554, "/stream", "admin", "secret-pass", 1); err != ErrNoCredentialKey {
		t.Fatalf("expected ErrNoCredentialKey without a key, got %v", err)
	}

	box, _ := NewSecretBox("0123456789abcdef0123456789abcdef")
	table.SetSecretBox(box)
	cam, err := table.CreateCamera("Lobby", "rtsp", "10.0.0.5", 554, "/stream", "admin", "secret-pass", 1)
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	if cam.AuthPassword != "secret-pass" {
		t.Fatalf("returned camera lost its password: %q", cam.AuthPassword)
	}

	var stored string
	if err := db.QueryRow(`SELECT auth_password FROM cameras WHERE id = ?`, cam.ID).Scan(&stored); err != nil {
		t.Fatalf("read stored password: %v", err)
	}
	if !IsEncrypted(stored) || strings.Contains(stored, "secret-pass") {
		t.Fatalf("password is not encrypted at rest: %q", stored)
	}

	// Reads decrypt it again.
	loaded, err := table.GetCameraByID(cam.ID)
	if err != nil {
		t.Fatalf("GetCameraByID: %v", err)
	}
	if loaded.AuthPassword != "secret-pass" {
		t.Fatalf("decrypted password = %q", loaded.AuthPassword)
	}

	// A legacy plaintext row is migrated by EncryptLegacyPasswords.
	if _, err := db.Exec(`INSERT INTO cameras (id, name, type, addr, port, path, auth_username, auth_password, processing_fps, vlm_fps, user_id, created_at)
		VALUES ('legacy-1', 'Old', 'rtsp', '10.0.0.9', 554, '/s', 'admin', 'old-pass', 5, 5, 1, ?)`, time.Now()); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	migrated, err := table.EncryptLegacyPasswords()
	if err != nil {
		t.Fatalf("EncryptLegacyPasswords: %v", err)
	}
	if migrated != 1 {
		t.Fatalf("expected 1 row migrated, got %d", migrated)
	}
	var legacyStored string
	if err := db.QueryRow(`SELECT auth_password FROM cameras WHERE id = 'legacy-1'`).Scan(&legacyStored); err != nil {
		t.Fatalf("read migrated row: %v", err)
	}
	if !IsEncrypted(legacyStored) {
		t.Fatalf("legacy row still plaintext: %q", legacyStored)
	}
	legacyCam, err := table.GetCameraByID("legacy-1")
	if err != nil || legacyCam.AuthPassword != "old-pass" {
		t.Fatalf("migrated row did not decrypt: %q, %v", legacyCam.AuthPassword, err)
	}
}
