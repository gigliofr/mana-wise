package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewRouter_SecurityHeaders(t *testing.T) {
	router := NewRouter(RouterDeps{JWTSecret: "test-jwt-secret-with-enough-length-0123456789", SessionTTLMinutes: 15})

	for _, path := range []string{"/", "/api/v1/health"} {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		h := rr.Header()
		if got := h.Get("Content-Security-Policy"); got != contentSecurityPolicy {
			t.Errorf("%s: CSP = %q", path, got)
		}
		want := map[string]string{
			"X-Frame-Options":        "SAMEORIGIN",
			"Referrer-Policy":        "strict-origin-when-cross-origin",
			"Permissions-Policy":     permissionsPolicy,
			"X-Content-Type-Options": "nosniff",
		}
		for k, v := range want {
			if got := h.Get(k); got != v {
				t.Errorf("%s: %s = %q, atteso %q", path, k, got, v)
			}
		}
	}

	// Le origini esterne usate dal frontend devono restare ammesse.
	for _, s := range []string{"https://api.scryfall.com", "https://cards.scryfall.io", "https://svgs.scryfall.io", "https://fonts.googleapis.com", "https://fonts.gstatic.com"} {
		if !strings.Contains(contentSecurityPolicy, s) {
			t.Errorf("CSP senza %s", s)
		}
	}
}
