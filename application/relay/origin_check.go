package relay

import (
	"net/http"
	"strings"
)

// OriginAllowed decides whether a WebSocket upgrade may proceed.
//
// A browser always sends Origin, so a request with an Origin header is checked
// against the allowlist; that is what stops another site from opening a socket
// to this relay with the user's cookies. A request with no Origin header at all
// is a non-browser client (a node agent, a worker, curl), which cannot be driven
// by a hostile page, so it is allowed and the connection still has to
// authenticate.
func OriginAllowed(r *http.Request, allowed []string) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	normalized := normalizeOrigin(origin)
	if normalized == "" {
		return false
	}
	for _, a := range allowed {
		if a == normalized {
			return true
		}
	}
	return false
}
