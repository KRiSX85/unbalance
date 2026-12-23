package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"unbalance/daemon/common"
)

// openAPIRoutes answer without a session: they are how a browser gets one.
var openAPIRoutes = map[string]bool{
	common.APIEndpoint + "/auth/status": true,
	common.APIEndpoint + "/auth/login":  true,
	common.APIEndpoint + "/auth/setup":  true,
}

func TestAPIRequiresSession(t *testing.T) {
	states := map[string]string{
		"before setup":     "",
		"password already": mustHash(t, testPassword),
	}

	for state, hash := range states {
		t.Run(state, func(t *testing.T) {
			ts := newTestServer(t, true, hash)

			checked := 0
			for _, route := range ts.engine.Routes() {
				if !strings.HasPrefix(route.Path, common.APIEndpoint+"/") || openAPIRoutes[route.Path] {
					continue
				}

				// Fill the path parameters with a harmless value.
				path := strings.NewReplacer(":route", "user", "*", "x").Replace(route.Path)
				req := httptest.NewRequest(route.Method, path, strings.NewReader("{}"))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				ts.engine.ServeHTTP(rec, req)

				if rec.Code != http.StatusUnauthorized {
					t.Errorf("%s %s without a session answered %d, want 401", route.Method, route.Path, rec.Code)
				}
				checked++
			}

			if checked < 15 {
				t.Fatalf("checked only %d API routes; the route table looks wrong", checked)
			}
		})
	}
}

func TestWebsocketHandshakeRequiresSession(t *testing.T) {
	states := map[string]string{
		"before setup":     "",
		"password already": mustHash(t, testPassword),
	}

	for state, hash := range states {
		t.Run(state, func(t *testing.T) {
			ts := newTestServer(t, true, hash)

			// A handshake that copies the page's own origin, as a script
			// outside a browser can, still needs a session.
			req := httptest.NewRequest(http.MethodGet, "/ws", nil)
			req.Host = "tower:7090"
			req.Header.Set("Origin", "http://tower:7090")
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Version", "13")
			req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			rec := httptest.NewRecorder()
			ts.engine.ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("websocket handshake without a session answered %d, want 401", rec.Code)
			}
		})
	}
}

func TestNoCORSHeaders(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		ts := newTestServer(t, enabled, mustHash(t, testPassword))

		requests := []*http.Request{
			httptest.NewRequest(http.MethodGet, "/", nil),
			httptest.NewRequest(http.MethodGet, "/api/auth/status", nil),
			httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader("{}")),
			httptest.NewRequest(http.MethodGet, "/api/plans", nil),
			httptest.NewRequest(http.MethodOptions, "/api/plans", nil),
			httptest.NewRequest(http.MethodOptions, "/api/config/dryRun", nil),
		}

		for _, req := range requests {
			req.Header.Set("Origin", "http://elsewhere.example")
			req.Header.Set("Access-Control-Request-Method", http.MethodPut)
			rec := httptest.NewRecorder()
			ts.engine.ServeHTTP(rec, req)

			for name := range rec.Header() {
				if strings.HasPrefix(name, "Access-Control-") {
					t.Errorf("auth enabled=%v: %s %s sent %s", enabled, req.Method, req.URL.Path, name)
				}
			}
		}
	}
}

// Every state-changing route, including the fork's Auto Gather routes, needs
// the CSRF token as well as a session.
func TestMutatingRoutesRequireCSRFToken(t *testing.T) {
	ts := newTestServer(t, true, mustHash(t, testPassword))
	ts.sessions["sid"] = session{Username: "admin", CSRF: "token", Expires: time.Now().Add(time.Hour)}

	checked, autoGather := 0, 0
	for _, route := range ts.engine.Routes() {
		if route.Method == http.MethodGet || route.Method == echo.RouteNotFound || !strings.HasPrefix(route.Path, common.APIEndpoint+"/") || openAPIRoutes[route.Path] {
			continue
		}
		for _, token := range []string{"", "wrong"} {
			req := httptest.NewRequest(route.Method, route.Path, strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-CSRF-Token", token)
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
			rec := httptest.NewRecorder()
			ts.engine.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s with token %q answered %d, want 403", route.Method, route.Path, token, rec.Code)
			}
		}
		checked++
		if strings.Contains(route.Path, "/auto-gather/") {
			autoGather++
		}
	}
	if checked < 15 || autoGather < 10 {
		t.Fatalf("checked only %d routes (%d Auto Gather); the route table looks wrong", checked, autoGather)
	}
}

func TestWebsocketRejectsForeignOriginAndBadToken(t *testing.T) {
	cases := map[string]struct {
		origin, forwardedHost, csrf, sid string
		want                             int
	}{
		"no origin":                 {"", "", "token", "sid", http.StatusForbidden},
		"another site":              {"http://evil.example", "", "token", "sid", http.StatusForbidden},
		"another site, proxied":     {"https://evil.example", "tower.lan", "token", "sid", http.StatusForbidden},
		"missing token":             {"http://tower:7090", "", "", "sid", http.StatusForbidden},
		"wrong token":               {"http://tower:7090", "", "nope", "sid", http.StatusForbidden},
		"expired session":           {"http://tower:7090", "", "token", "old", http.StatusUnauthorized},
		"forged session":            {"http://tower:7090", "", "token", "made-up", http.StatusUnauthorized},
		"forged forwarded, no auth": {"http://evil.example", "evil.example", "", "", http.StatusUnauthorized},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t, true, mustHash(t, testPassword))
			ts.sessions["sid"] = session{Username: "admin", CSRF: "token", Expires: time.Now().Add(time.Hour)}
			ts.sessions["old"] = session{Username: "admin", CSRF: "token", Expires: time.Now().Add(-time.Hour)}
			req := httptest.NewRequest(http.MethodGet, "/ws?csrf="+tc.csrf, nil)
			req.Host = "tower:7090"
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Version", "13")
			req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.forwardedHost != "" {
				req.Header.Set("X-Forwarded-Host", tc.forwardedHost)
			}
			if tc.sid != "" {
				req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tc.sid})
			}
			rec := httptest.NewRecorder()
			ts.engine.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("answered %d (%s), want %d", rec.Code, strings.TrimSpace(rec.Body.String()), tc.want)
			}
		})
	}
}
