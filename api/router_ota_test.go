package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gigliofr/mana-wise/api/middleware"
)

// Con OTA attivo, pubblicare un firmware deve richiedere il segreto admin:
// un qualunque utente registrato non può distribuire un binario ai dispositivi.
// Manifest e report-boot restano per gli utenti autenticati.
func TestOTARelease_RequiresAdminSecret(t *testing.T) {
	const jwtSecret = "test-jwt-secret-with-enough-length-0123456789"
	t.Setenv("OTA_ENABLED", "true")
	t.Setenv("ADMIN_SECRET", "admin-secret-for-tests")
	router := NewRouter(RouterDeps{JWTSecret: jwtSecret, SessionTTLMinutes: 15})

	tok, err := middleware.GenerateToken("u-1", "user@example.com", "free", jwtSecret, 15)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, admin string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"version":"9.9.9","platform":"esp32","binary_base64":"AA==","sha256":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		if admin != "" {
			req.Header.Set("X-Admin-Secret", admin)
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr.Code
	}

	if code := call(http.MethodPost, "/api/v1/ota/release", ""); code != http.StatusUnauthorized {
		t.Errorf("release da utente normale: %d, atteso 401", code)
	}
	if code := call(http.MethodPost, "/api/v1/ota/release", "sbagliato"); code != http.StatusUnauthorized {
		t.Errorf("release con segreto sbagliato: %d, atteso 401", code)
	}
	// Con il segreto giusto la richiesta arriva al gestore (qui senza use case: 503).
	if code := call(http.MethodPost, "/api/v1/ota/release", "admin-secret-for-tests"); code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusNotFound {
		t.Errorf("release da admin: %d, attesa la risposta del gestore", code)
	}
	if code := call(http.MethodGet, "/api/v1/ota/manifest", ""); code == http.StatusUnauthorized || code == http.StatusNotFound {
		t.Errorf("manifest da utente autenticato: %d", code)
	}
}
