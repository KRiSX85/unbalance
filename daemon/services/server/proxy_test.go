package server

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func testProxies(t *testing.T, entries ...string) []netip.Prefix {
	t.Helper()
	prefixes, err := ParseTrustedProxies(entries)
	if err != nil {
		t.Fatal(err)
	}
	return prefixes
}

func TestParseTrustedProxies(t *testing.T) {
	if got := testProxies(t, " 192.168.1.10", "172.18.0.0/16", "", "fd00::/8"); len(got) != 3 {
		t.Fatalf("parsed %v", got)
	}
	for _, bad := range []string{"0.0.0.0/0", "::/0", "proxy.lan", "*", "10.0.0.0/33", "fe80::1%eth0", "::ffff:10.0.0.0/104"} {
		if got, err := ParseTrustedProxies([]string{"192.168.1.10", bad}); err == nil || got != nil {
			t.Fatalf("%q must reject the whole list, got %v", bad, got)
		}
	}
}

// Every case runs with authentication on (valid session and token, so only the
// origin decides) and off, through the real routes and a full handshake check.
func TestWebsocketOriginTrustBoundary(t *testing.T) {
	const proxy, stranger = "172.18.0.5", "192.168.1.66"
	cases := map[string]struct {
		peer, host, origin string
		header             map[string]string
		trusted            []string
		onlyAuth           bool // the scheme is compared only when authentication is on
		want               bool
	}{
		"direct LAN by IP":   {peer: stranger, host: "192.168.1.5:7090", origin: "http://192.168.1.5:7090", want: true},
		"direct LAN by name": {peer: stranger, host: "tower:7090", origin: "http://tower:7090", want: true},
		"direct LAN with a proxy configured": {peer: stranger, host: "tower:7090", origin: "http://tower:7090",
			trusted: []string{proxy}, want: true},
		"another site": {peer: stranger, host: "tower:7090", origin: "http://evil.example"},
		"forged X-Forwarded-Host, nothing trusted": {peer: stranger, host: "tower:7090", origin: "http://evil.example",
			header: map[string]string{"X-Forwarded-Host": "evil.example"}},
		"forged Forwarded, nothing trusted": {peer: stranger, host: "tower:7090", origin: "http://evil.example",
			header: map[string]string{"Forwarded": "host=evil.example;proto=http"}},
		"forged header from a peer that is not the proxy": {peer: stranger, host: "tower:7090", origin: "https://evil.example",
			header: map[string]string{"X-Forwarded-Host": "evil.example", "X-Forwarded-Proto": "https"}, trusted: []string{proxy}},
		"peer claims the proxy's address in a header": {peer: stranger, host: "tower:7090", origin: "http://evil.example",
			header: map[string]string{"X-Forwarded-For": proxy, "X-Real-IP": proxy, "X-Forwarded-Host": "evil.example"}, trusted: []string{proxy}},
		"proxy not configured, host rewritten": {peer: proxy, host: "tower:7090", origin: "https://unbalanced.example",
			header: map[string]string{"X-Forwarded-Host": "unbalanced.example", "X-Forwarded-Proto": "https"}},
		"trusted proxy": {peer: proxy, host: "tower:7090", origin: "https://unbalanced.example",
			header: map[string]string{"X-Forwarded-Host": "unbalanced.example", "X-Forwarded-Proto": "https"}, trusted: []string{proxy}, want: true},
		"trusted proxy range, websocket scheme": {peer: proxy, host: "unbalanced.example", origin: "https://unbalanced.example",
			header: map[string]string{"X-Forwarded-Proto": "wss"}, trusted: []string{"172.18.0.0/16"}, want: true},
		"trusted proxy, standard header": {peer: proxy, host: "tower:7090", origin: "https://unbalanced.example",
			header: map[string]string{"Forwarded": `for=10.0.0.1;host="unbalanced.example";proto=https`}, trusted: []string{proxy}, want: true},
		"trusted proxy, another site": {peer: proxy, host: "tower:7090", origin: "https://evil.example",
			header: map[string]string{"X-Forwarded-Host": "unbalanced.example", "X-Forwarded-Proto": "https"}, trusted: []string{proxy}},
		"trusted proxy, client value kept in front": {peer: proxy, host: "tower:7090", origin: "https://evil.example",
			header: map[string]string{"X-Forwarded-Host": "evil.example, unbalanced.example", "X-Forwarded-Proto": "https"}, trusted: []string{proxy}},
		"trusted IPv4 proxy over IPv6 socket": {peer: "::ffff:" + proxy, host: "tower:7090", origin: "https://unbalanced.example",
			header: map[string]string{"X-Forwarded-Host": "unbalanced.example", "X-Forwarded-Proto": "https"}, trusted: []string{proxy}, want: true},
		"wrong scheme": {peer: stranger, host: "tower:7090", origin: "https://tower:7090", onlyAuth: true},
	}
	for name, tc := range cases {
		for _, auth := range []bool{true, false} {
			if tc.onlyAuth && !auth {
				continue
			}
			mode := map[bool]string{true: "auth on", false: "auth off"}[auth]
			t.Run(name+"/"+mode, func(t *testing.T) {
				ts := newTestServer(t, auth, mustHash(t, testPassword))
				ts.ctx.TrustedProxies = testProxies(t, tc.trusted...)
				ts.sessions["sid"] = session{Username: "admin", CSRF: "token", Expires: time.Now().Add(time.Hour)}
				req := websocketRequest(tc.host, tc.origin, tc.peer)
				for k, v := range tc.header {
					req.Header.Set(k, v)
				}
				rec := httptest.NewRecorder()
				ts.engine.ServeHTTP(rec, req)
				// A recorder cannot be hijacked, so an accepted handshake ends in
				// 500 after every check has passed; a refused one is 403.
				if got := rec.Code != http.StatusForbidden; got != tc.want {
					t.Fatalf("origin accepted=%v (status %d), want %v", got, rec.Code, tc.want)
				}
			})
		}
	}
}

func websocketRequest(host, origin, peer string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/ws?csrf=token", nil)
	req.Host = host
	req.RemoteAddr = "[" + peer + "]:51000"
	req.Header.Set("Origin", origin)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	return req
}

// A trusted proxy only supplies the address; it never replaces the session or
// the CSRF token.
func TestTrustedProxyStillNeedsSessionAndToken(t *testing.T) {
	ts := newTestServer(t, true, mustHash(t, testPassword))
	ts.ctx.TrustedProxies = testProxies(t, "172.18.0.5")
	ts.sessions["sid"] = session{Username: "admin", CSRF: "token", Expires: time.Now().Add(time.Hour)}
	for name, tc := range map[string]struct {
		change func(r *http.Request)
		want   int
	}{
		"no session": {func(r *http.Request) { r.Header.Del("Cookie") }, http.StatusUnauthorized},
		"no token":   {func(r *http.Request) { r.URL.RawQuery = "" }, http.StatusForbidden},
	} {
		req := websocketRequest("tower:7090", "https://unbalanced.example", "172.18.0.5")
		req.Header.Set("X-Forwarded-Host", "unbalanced.example")
		req.Header.Set("X-Forwarded-Proto", "https")
		tc.change(req)
		rec := httptest.NewRecorder()
		ts.engine.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("%s: answered %d, want %d", name, rec.Code, tc.want)
		}
	}
}

// A real handshake over a socket, in both modes, against a loopback peer.
func TestWebsocketHandshakeOverSocket(t *testing.T) {
	for _, auth := range []bool{true, false} {
		ts := newTestServer(t, auth, mustHash(t, testPassword))
		ts.sessions["sid"] = session{Username: "admin", CSRF: "token", Expires: time.Now().Add(time.Hour)}
		srv := httptest.NewServer(ts.engine)
		dial := func(origin string, extra http.Header) bool {
			h := http.Header{"Origin": {origin}, "Cookie": {sessionCookieName + "=sid"}}
			for k, v := range extra {
				h[k] = v
			}
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws?csrf=token", h)
			if err == nil {
				conn.Close()
			}
			return err == nil
		}
		forged := http.Header{"X-Forwarded-Host": {"evil.example"}}
		if !dial(srv.URL, nil) || !dial(srv.URL, forged) {
			t.Fatalf("auth=%v: the page's own origin must connect, with or without stray headers", auth)
		}
		if dial("http://evil.example", forged) {
			t.Fatalf("auth=%v: a forged forwarded host must not open the websocket", auth)
		}
		srv.Close()
	}
}

func TestSessionCookieSecureFlagIgnoresUntrustedHeader(t *testing.T) {
	login := func(trusted ...string) string {
		ts := newTestServer(t, true, mustHash(t, testPassword))
		ts.ctx.TrustedProxies = testProxies(t, trusted...)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"`+testPassword+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		ts.engine.ServeHTTP(rec, req)
		return rec.Header().Get("Set-Cookie")
	}
	if c := login(); c == "" || strings.Contains(c, "Secure") {
		t.Fatalf("untrusted: %q", c)
	}
	if c := login("192.0.2.1"); !strings.Contains(c, "Secure") {
		t.Fatalf("trusted: %q", c)
	}
}
