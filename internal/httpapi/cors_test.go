package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProtocolCORSMiddlewareDefaultDisabled(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()

	req := httptest.NewRequest(http.MethodOptions, "/wxapp/getCode", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("expected no CORS header by default, got %q", got)
	}
}

func TestProtocolCORSMiddlewareWildcardAllowsPreflightAndExcludesConsole(t *testing.T) {
	t.Setenv("GIN_MODE", "test")
	app, err := NewApp(Config{
		ResourceRoot:     t.TempDir(),
		ProtocolToken:    "secret-token",
		CORSAllowOrigins: []string{"*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	pre := httptest.NewRequest(http.MethodOptions, "/wxapp/getCode", nil)
	pre.Header.Set("Origin", "http://localhost:5173")
	pre.Header.Set("Access-Control-Request-Method", "POST")
	preRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(preRec, pre)
	if preRec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", preRec.Code)
	}
	if preRec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("preflight Allow-Origin = %q, want *", preRec.Header().Get("Access-Control-Allow-Origin"))
	}

	health := httptest.NewRequest(http.MethodGet, "/health", nil)
	health.Header.Set("Origin", "http://localhost:5173")
	healthRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(healthRec, health)
	if healthRec.Code != http.StatusOK || healthRec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("health CORS mismatch: code=%d hdr=%q", healthRec.Code, healthRec.Header().Get("Access-Control-Allow-Origin"))
	}

	console := httptest.NewRequest(http.MethodGet, "/accounts", nil)
	console.Header.Set("Origin", "http://localhost:5173")
	consoleRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(consoleRec, console)
	if got := consoleRec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("console route must not emit CORS header, got %q", got)
	}
}

func TestProtocolCORSMiddlewareAllowlist(t *testing.T) {
	t.Setenv("GIN_MODE", "test")
	app, err := NewApp(Config{
		ResourceRoot:     t.TempDir(),
		CORSAllowOrigins: []string{"http://localhost:5173"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	okReq := httptest.NewRequest(http.MethodOptions, "/wx/oauth", nil)
	okReq.Header.Set("Origin", "http://localhost:5173")
	okReq.Header.Set("Access-Control-Request-Method", "POST")
	okRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusNoContent || okRec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" {
		t.Fatalf("allowed origin preflight = (%d, %q)", okRec.Code, okRec.Header().Get("Access-Control-Allow-Origin"))
	}
	if okRec.Header().Get("Vary") != "Origin" {
		t.Fatalf("expected Vary: Origin, got %q", okRec.Header().Get("Vary"))
	}

	badReq := httptest.NewRequest(http.MethodOptions, "/wx/oauth", nil)
	badReq.Header.Set("Origin", "http://evil.example")
	badReq.Header.Set("Access-Control-Request-Method", "POST")
	badRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden || badRec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("disallowed origin preflight = (%d, %q)", badRec.Code, badRec.Header().Get("Access-Control-Allow-Origin"))
	}
}
