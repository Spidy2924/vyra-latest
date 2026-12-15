package relay

import (
	"net/http"
	"testing"
)

func TestValidateWorkerSecret(t *testing.T) {
	cases := []struct {
		name    string
		secret  string
		wantErr bool
	}{
		{"empty", "", true},
		{"placeholder", "change-me", true},
		{"placeholder mixed case", "Change-Me", true},
		{"placeholder changeme", "changeme", true},
		{"too short", "abc123", true},
		{"real", "9f2c1d7e4b8a4c6f9e0d3b7a5c8e1f2d", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateWorkerSecret(c.secret)
			if c.wantErr && err == nil {
				t.Fatalf("expected %q to be rejected", c.secret)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("expected %q to be accepted, got %v", c.secret, err)
			}
		})
	}
}

func TestParseAllowedOrigins(t *testing.T) {
	got := parseAllowedOrigins("http://localhost:5173/", "https://cam.example.com, http://localhost:5173, not a url")
	want := []string{"http://localhost:5173", "https://cam.example.com"}
	if len(got) != len(want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
	if only := parseAllowedOrigins("", ""); len(only) != 0 {
		t.Fatalf("expected an empty allowlist, got %v", only)
	}
}

func TestOriginAllowed(t *testing.T) {
	allowed := []string{"http://localhost:5173", "https://cam.example.com"}

	cases := []struct {
		name   string
		origin string
		want   bool
	}{
		{"no origin is a native client", "", true},
		{"exact match", "http://localhost:5173", true},
		{"case insensitive host", "HTTP://LOCALHOST:5173", true},
		{"trailing slash tolerated", "https://cam.example.com/", true},
		{"different port", "http://localhost:5174", false},
		{"other site", "https://evil.example", false},
		{"scheme mismatch", "https://localhost:5173", false},
		{"garbage", "null", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := newTestRequestWithOrigin(c.origin)
			if got := OriginAllowed(req, allowed); got != c.want {
				t.Fatalf("origin %q: expected %v, got %v", c.origin, c.want, got)
			}
		})
	}
}

func newTestRequestWithOrigin(origin string) *http.Request {
	req, _ := http.NewRequest(http.MethodGet, "/node/connect", nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return req
}
