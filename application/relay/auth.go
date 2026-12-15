package relay

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// generateRandomPassword generates a random 32-character password
func generateRandomPassword() string {
	const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	const length = 32

	result := make([]byte, length)
	for i := range result {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
		if err != nil {
			// Fallback to simple random if crypto rand fails
			result[i] = charset[i%len(charset)]
			continue
		}
		result[i] = charset[n.Int64()]
	}
	return string(result)
}

// User represents a user in the system
type User struct {
	ID       int64  `json:"id"`
	Email    string `json:"email"`
	Username string `json:"username,omitempty"`
	Name     string `json:"name"`
	// Role is owner, admin or viewer. The first account on a fresh install is the
	// owner; accounts created through signup start as viewers.
	Role string `json:"role"`
}

// Roles, most privileged first.
const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleViewer = "viewer"
)

// ValidRole reports whether a role name is one this build understands.
func ValidRole(role string) bool {
	switch role {
	case RoleOwner, RoleAdmin, RoleViewer:
		return true
	}
	return false
}

// CanManage reports whether a role may change the platform: cameras, agents,
// alerts, retention, nodes. Viewers are read-only.
func (u *User) CanManage() bool {
	if u == nil {
		return false
	}
	return u.Role == RoleOwner || u.Role == RoleAdmin
}

// AuthStore handles authentication operations
type AuthStore struct {
	db *sql.DB
}

// NewAuthStore creates a new AuthStore
func NewAuthStore(db *sql.DB) *AuthStore {
	return &AuthStore{db: db}
}

// Register creates a new user with email, password, name, and optional username
func (s *AuthStore) Register(email, password, name, username string) (*User, error) {
	return s.RegisterWithRole(email, password, name, username, RoleViewer)
}

// RegisterWithRole creates an account with an explicit role.
func (s *AuthStore) RegisterWithRole(email, password, name, username, role string) (*User, error) {
	if !ValidRole(role) {
		return nil, fmt.Errorf("unknown role %q", role)
	}
	// Hash password
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}

	var usernameVal interface{}
	if username != "" {
		usernameVal = username
	}

	// Insert user
	result, err := s.db.Exec(
		"INSERT INTO users (email, password_hash, name, username, role) VALUES (?, ?, ?, ?, ?)",
		email, string(hash), name, usernameVal, role,
	)
	if err != nil {
		return nil, err
	}

	// Get the user ID
	id, err := result.LastInsertId()
	if err != nil {
		return nil, err
	}

	return &User{
		ID:       id,
		Email:    email,
		Username: username,
		Role:     role,
		Name:     name,
	}, nil
}

// Login authenticates a user with email (or username) and password
func (s *AuthStore) Login(identifier, password string) (*User, error) {
	var user User
	var passwordHash string
	var usernameNull sql.NullString

	var err error
	if strings.Contains(identifier, "@") {
		// Query by email
		err = s.db.QueryRow(
			"SELECT id, email, COALESCE(username, ''), password_hash, name, COALESCE(role, 'viewer') FROM users WHERE email = ?",
			identifier,
		).Scan(&user.ID, &user.Email, &usernameNull, &passwordHash, &user.Name, &user.Role)
	} else {
		// Query by username
		err = s.db.QueryRow(
			"SELECT id, email, COALESCE(username, ''), password_hash, name, COALESCE(role, 'viewer') FROM users WHERE username = ?",
			identifier,
		).Scan(&user.ID, &user.Email, &usernameNull, &passwordHash, &user.Name, &user.Role)
	}

	if err == sql.ErrNoRows {
		return nil, errors.New("invalid credentials")
	}
	if err != nil {
		return nil, err
	}

	if usernameNull.Valid {
		user.Username = usernameNull.String
	}

	// Verify password
	err = bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(password))
	if err != nil {
		return nil, errors.New("invalid credentials")
	}

	return &user, nil
}

// GetUserByID retrieves a user by ID
func (s *AuthStore) GetUserByID(id int64) (*User, error) {
	var user User
	var usernameNull sql.NullString
	err := s.db.QueryRow(
		"SELECT id, email, COALESCE(username, ''), name, COALESCE(role, 'viewer') FROM users WHERE id = ?",
		id,
	).Scan(&user.ID, &user.Email, &usernameNull, &user.Name, &user.Role)

	if err == sql.ErrNoRows {
		return nil, errors.New("user not found")
	}
	if err != nil {
		return nil, err
	}
	if usernameNull.Valid {
		user.Username = usernameNull.String
	}

	return &user, nil
}

// GetUserByEmail retrieves a user by email
func (s *AuthStore) GetUserByEmail(email string) (*User, error) {
	var user User
	var usernameNull sql.NullString
	err := s.db.QueryRow(
		"SELECT id, email, COALESCE(username, ''), name, COALESCE(role, 'viewer') FROM users WHERE email = ?",
		email,
	).Scan(&user.ID, &user.Email, &usernameNull, &user.Name, &user.Role)

	if err == sql.ErrNoRows {
		return nil, errors.New("user not found")
	}
	if err != nil {
		return nil, err
	}
	if usernameNull.Valid {
		user.Username = usernameNull.String
	}

	return &user, nil
}

// CheckUsernameAvailable checks if a username is available
func (s *AuthStore) CheckUsernameAvailable(username string) (bool, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM users WHERE username = ?", username).Scan(&count)
	if err != nil {
		return false, err
	}
	return count == 0, nil
}

// EnsureDevUser creates a dev user if it doesn't exist
func (s *AuthStore) EnsureDevUser() (*User, error) {
	// Check if dev user exists
	user, err := s.GetUserByEmail("dev@local")
	if err == nil {
		return user, nil // Already exists
	}

	// Generate a random password (won't be used in dev mode)
	randomPassword := generateRandomPassword()

	// Create dev user
	return s.Register("dev@local", randomPassword, "Dev User", "")
}

// CountUsers returns how many accounts exist.
func (s *AuthStore) CountUsers() (int, error) {
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM users").Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// BootstrapAdmin creates the first account on an empty install.
//
// Signups are disabled by default, so a fresh database with no account cannot
// be logged into at all. If password is empty a random one is generated and
// returned; created is false when the database already has a user (nothing is
// written in that case).
func (s *AuthStore) BootstrapAdmin(email, password, name string) (user *User, generatedPassword string, created bool, err error) {
	count, err := s.CountUsers()
	if err != nil {
		return nil, "", false, err
	}
	if count > 0 {
		return nil, "", false, nil
	}

	email = strings.TrimSpace(email)
	if email == "" {
		email = defaultBootstrapAdminEmail
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Administrator"
	}

	password = strings.TrimSpace(password)
	if password == "" {
		password = generateRandomPassword()
		generatedPassword = password
	} else if len(password) < 8 {
		return nil, "", false, errors.New("ADMIN_PASSWORD must be at least 8 characters")
	}

	user, err = s.RegisterWithRole(email, password, name, "", RoleOwner)
	if err != nil {
		return nil, "", false, err
	}
	return user, generatedPassword, true, nil
}

const defaultBootstrapAdminEmail = "admin@vyra.local"

// GetUserRole returns the role stored for an account.
func (s *AuthStore) GetUserRole(userID int64) (string, error) {
	var role string
	err := s.db.QueryRow("SELECT COALESCE(role, 'viewer') FROM users WHERE id = ?", userID).Scan(&role)
	if err == sql.ErrNoRows {
		return "", errors.New("user not found")
	}
	if err != nil {
		return "", err
	}
	return role, nil
}

// SetUserRole changes an account's role. It refuses to remove the last owner, so
// a box cannot be left with nobody able to administer it.
func (s *AuthStore) SetUserRole(userID int64, role string) error {
	if !ValidRole(role) {
		return fmt.Errorf("unknown role %q", role)
	}
	if role != RoleOwner {
		var owners int
		if err := s.db.QueryRow("SELECT COUNT(*) FROM users WHERE COALESCE(role,'viewer') = 'owner' AND id != ?", userID).Scan(&owners); err != nil {
			return err
		}
		if owners == 0 {
			return errors.New("refusing to remove the last owner")
		}
	}
	res, err := s.db.Exec("UPDATE users SET role = ? WHERE id = ?", role, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("user not found")
	}
	return nil
}

// EnsureRolesMigration adds the role column to an existing database and makes
// the oldest account the owner, which is the account bootstrap created.
func (s *AuthStore) EnsureRolesMigration() error {
	var hasRole bool
	rows, err := s.db.Query("PRAGMA table_info(users)")
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "role" {
			hasRole = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if !hasRole {
		if _, err := s.db.Exec("ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT 'viewer'"); err != nil {
			return fmt.Errorf("add users.role: %w", err)
		}
	}
	// Existing installs have no owner yet: promote the oldest account.
	var ownerCount int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM users WHERE COALESCE(role,'viewer') = 'owner'").Scan(&ownerCount); err != nil {
		return err
	}
	if ownerCount == 0 {
		if _, err := s.db.Exec(
			"UPDATE users SET role = 'owner' WHERE id = (SELECT MIN(id) FROM users)"); err != nil {
			return fmt.Errorf("promote first user to owner: %w", err)
		}
	}
	return nil
}
