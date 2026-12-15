package relay

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// EnrollNode registers (or re-registers) a node for an existing user and returns
// its id and a fresh authorization token.
//
// The browser flow (node connects without a token, user approves it in the
// dashboard) needs a human in front of a browser. This is the scripted path: an
// operator names the account that will own the node and gets back the token the
// node process puts in its config. Running it again for the same name rotates
// the token instead of creating a duplicate node.
func EnrollNode(dbPath, email, name string) (*Node, string, error) {
	email = strings.TrimSpace(email)
	name = strings.TrimSpace(name)
	if email == "" {
		return nil, "", fmt.Errorf("--email is required")
	}
	if name == "" {
		name = "VYRA Node"
	}

	db, err := NewDatabase(dbPath)
	if err != nil {
		return nil, "", fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	var ownerID int64
	if err := db.QueryRow("SELECT id FROM users WHERE email = ?", email).Scan(&ownerID); err != nil {
		if err == sql.ErrNoRows {
			return nil, "", fmt.Errorf("no account with email %q (create one first, or use the first-run admin)", email)
		}
		return nil, "", fmt.Errorf("look up user: %w", err)
	}

	nodes := NewNodeTable(db.DB)

	var existingID string
	err = db.QueryRow("SELECT id FROM nodes WHERE owner_id = ? AND name = ?", ownerID, name).Scan(&existingID)
	switch {
	case err == nil:
		token, genErr := generateSecureToken()
		if genErr != nil {
			return nil, "", fmt.Errorf("generate token: %w", genErr)
		}
		if authErr := nodes.AuthorizeNode(existingID, ownerID, name, token); authErr != nil {
			return nil, "", authErr
		}
		node, getErr := nodes.GetNodeByID(existingID)
		if getErr != nil {
			return nil, "", getErr
		}
		return node, token, nil
	case err != sql.ErrNoRows:
		return nil, "", fmt.Errorf("look up node: %w", err)
	}

	token, err := generateSecureToken()
	if err != nil {
		return nil, "", fmt.Errorf("generate token: %w", err)
	}
	nodeID := uuid.New().String()
	if err := nodes.AuthorizeNode(nodeID, ownerID, name, token); err != nil {
		return nil, "", err
	}
	node, err := nodes.GetNodeByID(nodeID)
	if err != nil {
		return nil, "", err
	}
	return node, token, nil
}
