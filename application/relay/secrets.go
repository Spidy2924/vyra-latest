package relay

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
)

// encPrefix marks a stored credential this build encrypted. Anything without
// it is a plaintext row written before encryption existed, which is why reads
// still accept it and the startup migration rewrites it.
const encPrefix = "enc:v1:"

// ErrNoCredentialKey means CREDENTIAL_KEY is not set, so the relay cannot
// encrypt a camera password. Callers must refuse the write rather than store
// plaintext.
var ErrNoCredentialKey = errors.New(
	"CREDENTIAL_KEY is not set, so camera passwords cannot be encrypted. " +
		"Generate one with `openssl rand -base64 32` and set it in .env, then restart the relay")

// SecretBox encrypts small secrets at rest with AES-256-GCM.
type SecretBox struct {
	aead cipher.AEAD
}

// NewSecretBox builds a box from a key string. The value may be a base64-encoded
// 32-byte key (what `openssl rand -base64 32` prints) or any passphrase of at
// least 16 characters, which is hashed to 32 bytes. An empty value returns
// ErrNoCredentialKey so the caller can decide how loudly to fail.
func NewSecretBox(key string) (*SecretBox, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, ErrNoCredentialKey
	}
	var raw []byte
	if decoded, err := base64.StdEncoding.DecodeString(key); err == nil && len(decoded) == 32 {
		raw = decoded
	} else {
		if len(key) < 16 {
			return nil, fmt.Errorf("CREDENTIAL_KEY must be a base64-encoded 32-byte key or a passphrase of at least 16 characters")
		}
		sum := sha256.Sum256([]byte(key))
		raw = sum[:]
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, fmt.Errorf("credential key: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("credential cipher: %w", err)
	}
	return &SecretBox{aead: aead}, nil
}

// NewSecretBoxFromEnv reads CREDENTIAL_KEY.
func NewSecretBoxFromEnv() (*SecretBox, error) {
	return NewSecretBox(os.Getenv("CREDENTIAL_KEY"))
}

// Seal encrypts a plaintext value. An empty plaintext stays empty, so a camera
// with no password does not gain a ciphertext.
func (b *SecretBox) Seal(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if b == nil {
		return "", ErrNoCredentialKey
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("credential nonce: %w", err)
	}
	sealed := b.aead.Seal(nil, nonce, []byte(plaintext), nil)
	payload := append(nonce, sealed...)
	return encPrefix + base64.StdEncoding.EncodeToString(payload), nil
}

// Open decrypts a stored value. Plaintext rows written before encryption are
// returned unchanged so an existing database keeps working.
func (b *SecretBox) Open(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if !strings.HasPrefix(stored, encPrefix) {
		return stored, nil
	}
	if b == nil {
		return "", ErrNoCredentialKey
	}
	payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefix))
	if err != nil {
		return "", fmt.Errorf("credential is not valid base64: %w", err)
	}
	nonceSize := b.aead.NonceSize()
	if len(payload) <= nonceSize {
		return "", fmt.Errorf("credential is truncated")
	}
	plain, err := b.aead.Open(nil, payload[:nonceSize], payload[nonceSize:], nil)
	if err != nil {
		return "", fmt.Errorf("credential could not be decrypted (wrong CREDENTIAL_KEY?): %w", err)
	}
	return string(plain), nil
}

// IsEncrypted reports whether a stored value is already ciphertext.
func IsEncrypted(stored string) bool {
	return strings.HasPrefix(stored, encPrefix)
}

// logCredentialKeyState tells the operator once, at startup, whether camera
// passwords can be written.
func logCredentialKeyState(box *SecretBox, err error) {
	if err != nil {
		log.Printf("[Credentials] WARNING: %v", err)
		log.Printf("[Credentials] Camera passwords cannot be saved until CREDENTIAL_KEY is set; existing plaintext rows still work")
		return
	}
	log.Printf("[Credentials] Camera passwords are encrypted at rest (AES-256-GCM)")
}
