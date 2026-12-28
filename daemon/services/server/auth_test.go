package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"unbalance/daemon/domain"
)

func TestSessionStillValid(t *testing.T) {
	s := &Server{
		sessions: newSessionStore(),
	}

	now := time.Now()
	s.sessions["good"] = session{Username: "u", CSRF: "c", Expires: now.Add(1 * time.Hour)}
	s.sessions["expired"] = session{Username: "u", CSRF: "c", Expires: now.Add(-1 * time.Minute)}

	cases := []struct {
		name string
		id   string
		want bool
	}{
		{"valid", "good", true},
		{"expired", "expired", false},
		{"missing", "nope", false},
		{"empty", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := s.sessionStillValid(tc.id)
			if got != tc.want {
				t.Fatalf("sessionStillValid(%q) = %v, want %v", tc.id, got, tc.want)
			}
		})
	}
}

func TestUpgraderCheckOrigin(t *testing.T) {
	s := &Server{ctx: &domain.Context{}}
	cases := []struct {
		name   string
		origin string
		host   string
		want   bool
	}{
		{"empty origin rejected", "", "host.example", false},
		{"matching host accepted", "https://host.example", "host.example", true},
		{"matching host with port", "http://host.example:8080", "host.example:8080", true},
		{"scheme difference ignored (proxy)", "http://host.example", "host.example", true},
		{"forwarded host ignored by default", "https://public.example", "internal:7090", false},
		{"different host rejected", "https://attacker.example", "host.example", false},
		{"malformed origin rejected", "://broken", "host.example", false},
		{"opaque origin rejected", "null", "host.example", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &http.Request{
				Host:   tc.host,
				Header: http.Header{},
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.name == "forwarded host ignored by default" {
				req.Header.Set("X-Forwarded-Host", "public.example")
			}
			got := s.checkOrigin(req)
			if got != tc.want {
				t.Fatalf("CheckOrigin(origin=%q,host=%q) = %v, want %v", tc.origin, tc.host, got, tc.want)
			}
		})
	}
}

func TestSessionFileUsesConfiguredSessionsFile(t *testing.T) {
	root := t.TempDir()
	paths, err := domain.ResolveRuntimePaths(
		filepath.Join(root, "data"),
		filepath.Join(root, "logs"),
		domain.ResolveRuntimeOptions{CustomLogsDir: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := domain.EnsureRuntimeDirs(paths); err != nil {
		t.Fatal(err)
	}

	s := &Server{
		ctx:      &domain.Context{Paths: paths},
		sessions: newSessionStore(),
	}

	location, err := s.sessionFile()
	if err != nil {
		t.Fatal(err)
	}
	if location != paths.SessionsFile {
		t.Fatalf("sessionFile = %q, want %q", location, paths.SessionsFile)
	}

	s.sessions["sid"] = session{Username: "admin", CSRF: "token", Expires: time.Now().Add(time.Hour)}
	if err := s.saveSessionsLocked(); err != nil {
		t.Fatalf("saveSessionsLocked: %v", err)
	}
	if _, err := os.Stat(paths.SessionsFile); err != nil {
		t.Fatalf("expected sessions at configured path %s: %v", paths.SessionsFile, err)
	}
	if filepath.Dir(paths.SessionsFile) != paths.DataDir {
		t.Fatalf("sessions not under configured data dir")
	}
}

func TestSessionFileMissingPathReturnsConfigError(t *testing.T) {
	s := &Server{ctx: &domain.Context{}}
	_, err := s.sessionFile()
	if err == nil || !strings.Contains(err.Error(), "internal configuration error") {
		t.Fatalf("expected configuration error, got %v", err)
	}
}

func TestValidateWebsocketRequestAllowsForwardedHTTPSOrigin(t *testing.T) {
	s := &Server{
		ctx: &domain.Context{
			Config: domain.Config{
				AuthEnabled:  true,
				AuthUsername: "admin",
				AuthPassword: "configured",
			},
			TrustedProxies: testProxies(t, "192.0.2.1"), // httptest's peer address
		},
		sessions: newSessionStore(),
	}
	s.sessions["sid"] = session{Username: "admin", CSRF: "token", Expires: time.Now().Add(time.Hour)}

	req := httptest.NewRequest(http.MethodGet, "/ws?csrf=token", nil)
	req.Host = "internal:7090"
	req.Header.Set("Origin", "https://public.example")
	req.Header.Set("X-Forwarded-Host", "public.example")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)

	if err := s.validateWebsocketRequest(c); err != nil {
		t.Fatalf("validateWebsocketRequest() returned error: %v", err)
	}
}

func TestValidateWebsocketRequestAllowsForwardedWSSOrigin(t *testing.T) {
	s := &Server{
		ctx: &domain.Context{
			Config: domain.Config{
				AuthEnabled:  true,
				AuthUsername: "admin",
				AuthPassword: "configured",
			},
			TrustedProxies: testProxies(t, "192.0.2.1"), // httptest's peer address
		},
		sessions: newSessionStore(),
	}
	s.sessions["sid"] = session{Username: "admin", CSRF: "token", Expires: time.Now().Add(time.Hour)}

	req := httptest.NewRequest(http.MethodGet, "/ws?csrf=token", nil)
	req.Host = "unbalanced.unraid.lan"
	req.Header.Set("Origin", "https://unbalanced.unraid.lan")
	req.Header.Set("X-Forwarded-Host", "unbalanced.unraid.lan")
	req.Header.Set("X-Forwarded-Proto", "wss")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)

	if err := s.validateWebsocketRequest(c); err != nil {
		t.Fatalf("validateWebsocketRequest() returned error: %v", err)
	}
}

func TestRequestExternalSecureHonorsForwardedProto(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	req.Header.Set("X-Forwarded-Proto", "https")

	s := &Server{ctx: &domain.Context{TrustedProxies: testProxies(t, "192.0.2.1")}}
	if !s.externalSecure(req) {
		t.Fatal("externalSecure() did not honor X-Forwarded-Proto=https")
	}
}

func TestRequestExternalProtoNormalizesWebsocketSchemes(t *testing.T) {
	cases := []struct {
		proto string
		want  string
	}{
		{"ws", "http"},
		{"wss", "https"},
		{"WS", "http"},
		{"WSS", "https"},
	}

	for _, tc := range cases {
		t.Run(tc.proto, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Forwarded-Proto", tc.proto)

			s := &Server{ctx: &domain.Context{TrustedProxies: testProxies(t, "192.0.2.1")}}
			if got := s.externalProto(req); got != tc.want {
				t.Fatalf("externalProto() = %q, want %q", got, tc.want)
			}
		})
	}
}
