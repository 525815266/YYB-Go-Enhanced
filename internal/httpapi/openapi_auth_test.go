package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDocumentationRoutesConcealUnauthenticatedRequests(t *testing.T) {
	const protocolToken = "synthetic-protocol-token"
	for _, browserAuth := range []bool{false, true} {
		name := "local_mode"
		cfg := Config{ResourceRoot: t.TempDir(), ProtocolToken: protocolToken}
		if browserAuth {
			name = "browser_auth"
			cfg.AuthDriver = "sqlite"
			cfg.AdminUser, cfg.AdminPassword = "owner", "local-test-password"
		}
		t.Run(name, func(t *testing.T) {
			app, err := NewApp(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			handler := app.Handler()
			unknown := httptest.NewRecorder()
			handler.ServeHTTP(unknown, httptest.NewRequest(http.MethodGet, "/nonexistent", nil))

			for _, path := range []string{"/openapi.json", "/openapi.json/", "/docs", "/docs/", "/docs/index.html", "/docs/doc.json", "/docs/swagger-ui-bundle.js", "/swagger", "/swagger.json", "/api/docs", "/api/openapi.json"} {
				for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPost} {
					req := httptest.NewRequest(method, path, nil)
					if method == http.MethodGet {
						req.Header.Set("Authorization", "Bearer "+protocolToken)
						req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "invalid"})
					}
					got := httptest.NewRecorder()
					handler.ServeHTTP(got, req)
					if got.Code != http.StatusNotFound || got.Header().Get("Location") != "" || got.Body.String() != unknown.Body.String() {
						t.Errorf("%s %s: status=%d location=%q; want ordinary 404", method, path, got.Code, got.Header().Get("Location"))
					}
				}
			}
			if !browserAuth {
				return
			}
			cookie := documentationTestSession(t, app, cfg, time.Hour)
			for _, path := range []string{"/openapi.json", "/docs/index.html", "/docs/swagger-ui-bundle.js"} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.AddCookie(cookie)
				got := httptest.NewRecorder()
				handler.ServeHTTP(got, req)
				if got.Code != http.StatusOK || got.Header().Get("Cache-Control") != "no-store" {
					t.Errorf("authenticated %s: status=%d cache=%q", path, got.Code, got.Header().Get("Cache-Control"))
				}
			}

			expired := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
			expired.AddCookie(documentationTestSession(t, app, cfg, -time.Hour))
			got := httptest.NewRecorder()
			handler.ServeHTTP(got, expired)
			if got.Code != http.StatusNotFound {
				t.Errorf("expired browser session: status=%d; want 404", got.Code)
			}

			req := httptest.NewRequest(http.MethodGet, "/wx/getuserinfo", nil)
			req.AddCookie(cookie)
			got = httptest.NewRecorder()
			handler.ServeHTTP(got, req)
			if got.Code != http.StatusUnauthorized {
				t.Errorf("browser session without protocol token: status=%d; want 401", got.Code)
			}
		})
	}
}

func documentationTestSession(t *testing.T, app *App, cfg Config, ttl time.Duration) *http.Cookie {
	t.Helper()
	ctx := context.Background()
	user, err := app.auth.Authenticate(ctx, cfg.AdminUser, cfg.AdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := app.auth.CreateSession(ctx, user.ID, "", "", ttl)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: sessionCookie, Value: token}
}

func TestOpenAPIProtocolBearerAuthorization(t *testing.T) {
	const secret = "synthetic-secret-not-for-documentation"
	cfg := Config{ResourceRoot: t.TempDir(), ProtocolToken: secret, AuthDriver: "sqlite", AdminUser: "owner", AdminPassword: "local-test-password"}
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
	req.AddCookie(documentationTestSession(t, app, cfg, time.Hour))
	app.Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), secret) {
		t.Fatal("OpenAPI must remain readable for a logged-in user without exposing the configured token")
	}
	var spec struct {
		Security   json.RawMessage `json:"security"`
		Components struct {
			SecuritySchemes map[string]struct {
				Type   string `json:"type"`
				Scheme string `json:"scheme"`
			} `json:"securitySchemes"`
		} `json:"components"`
		Paths map[string]map[string]struct {
			Security  []map[string][]string `json:"security"`
			Responses map[string]any        `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &spec); err != nil {
		t.Fatal(err)
	}
	scheme, exists := spec.Components.SecuritySchemes["ProtocolBearer"]
	if !exists || scheme.Type != "http" || scheme.Scheme != "bearer" {
		t.Error("Swagger Authorize needs an HTTP Bearer security scheme")
	}
	if len(spec.Security) != 0 {
		t.Error("protocol authorization must not apply globally to browser management and public routes")
	}
	protocolCount := 0
	for path, methods := range spec.Paths {
		for method, operation := range methods {
			if strings.HasPrefix(path, "/wx/") || strings.HasPrefix(path, "/wxapp/") {
				protocolCount++
				if len(operation.Security) != 1 {
					t.Errorf("%s %s: protocol Bearer requirement missing", method, path)
					continue
				}
				if scopes, ok := operation.Security[0]["ProtocolBearer"]; !ok || len(scopes) != 0 {
					t.Errorf("%s %s: invalid Bearer requirement", method, path)
				}
				if _, ok := operation.Responses["401"]; !ok {
					t.Errorf("%s %s: missing unauthorized response", method, path)
				}
			} else if len(operation.Security) != 0 {
				t.Errorf("%s %s: protocol token must not be sent to non-protocol operations", method, path)
			}
		}
	}
	if protocolCount < 18 {
		t.Errorf("protocol operation coverage unexpectedly small: %d", protocolCount)
	}
}
