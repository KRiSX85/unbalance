package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"golang.org/x/crypto/bcrypt"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
	"unbalance/daemon/lib"
)

const testPassword = "correct horse battery"

// testServer is a Server whose files live in a temporary folder and whose
// password store records the last hash it was given.
type testServer struct {
	*Server
	engine    *echo.Echo
	savedHash string
}

func newTestServer(t *testing.T, enabled bool, hash string) *testServer {
	t.Helper()

	dir := t.TempDir()
	ts := &testServer{}
	ts.Server = &Server{
		ctx: &domain.Context{
			Config: domain.Config{
				AuthEnabled:  enabled,
				AuthUsername: "admin",
				AuthPassword: hash,
			},
			SetupCodeFile: filepath.Join(dir, "unbalanced", "setup-code"),
			Paths:         domain.RuntimePaths{SessionsFile: filepath.Join(dir, "unbalanced.sessions")},
		},
		sessions: newSessionStore(),
		limiter:  newLoginLimiter(),
		savePasswordHash: func(hash string) error {
			ts.savedHash = hash
			return nil
		},
	}
	ts.prepareSetupCode()
	ts.engine = ts.routes()

	return ts
}

// codeFromFile reads the setup code the way a user would: from the file.
func (ts *testServer) codeFromFile(t *testing.T) string {
	t.Helper()

	data, err := os.ReadFile(ts.ctx.SetupCodeFile)
	if err != nil {
		t.Fatalf("reading setup code file: %v", err)
	}

	return strings.TrimSpace(string(data))
}

// post sends a JSON body from the given client address.
func (ts *testServer) post(path, body, client string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = client + ":40000"
	rec := httptest.NewRecorder()
	ts.engine.ServeHTTP(rec, req)
	return rec
}

func (ts *testServer) setup(code, password, client string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"code": code, "password": password})
	return ts.post("/api/auth/setup", string(body), client)
}

func TestSetupCodeFormat(t *testing.T) {
	for range 100 {
		code, err := newSetupCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != setupCodeLength {
			t.Fatalf("code %q has %d characters, want %d", code, len(code), setupCodeLength)
		}
		for _, r := range code {
			if !strings.ContainsRune(setupCodeAlphabet, r) {
				t.Fatalf("code %q has %q, which is not in the alphabet", code, r)
			}
		}
	}

	if got := formatSetupCode("ABCDEFGH"); got != "ABCD-EFGH" {
		t.Fatalf("formatSetupCode = %q, want ABCD-EFGH", got)
	}
}

func TestSetupCodeFileWrittenOwnerOnly(t *testing.T) {
	ts := newTestServer(t, true, "")

	info, err := os.Stat(ts.ctx.SetupCodeFile)
	if err != nil {
		t.Fatalf("setup code file missing: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("setup code file mode = %o, want 600", mode)
	}

	code := ts.codeFromFile(t)
	if len(code) != 9 || code[4] != '-' {
		t.Fatalf("setup code file holds %q, want XXXX-XXXX", code)
	}
}

func TestSetupRefusesMissingOrWrongCode(t *testing.T) {
	ts := newTestServer(t, true, "")

	for i, code := range []string{"", "AAAA-AAAA"} {
		rec := ts.setup(code, testPassword, fmt.Sprintf("10.0.0.%d", i))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("setup with code %q answered %d, want 403", code, rec.Code)
		}
	}

	if ts.savedHash != "" || ts.authConfigured() {
		t.Fatal("a refused setup stored a password")
	}
}

func TestSetupAcceptsCodeInAnyCaseWithOrWithoutDash(t *testing.T) {
	variants := map[string]func(string) string{
		"as shown":        func(c string) string { return c },
		"lower case":      strings.ToLower,
		"without dash":    func(c string) string { return strings.ReplaceAll(c, "-", "") },
		"lower, no dash":  func(c string) string { return strings.ToLower(strings.ReplaceAll(c, "-", "")) },
		"padded by space": func(c string) string { return " " + c + " " },
	}

	for name, variant := range variants {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t, true, "")

			rec := ts.setup(variant(ts.codeFromFile(t)), testPassword, "10.0.0.1")
			if rec.Code != http.StatusOK {
				t.Fatalf("setup answered %d: %s", rec.Code, rec.Body.String())
			}

			ok, _, err := verifyPassword(ts.savedHash, testPassword)
			if err != nil || !ok {
				t.Fatalf("stored hash does not verify the password (ok=%v, err=%v)", ok, err)
			}
			if !strings.Contains(rec.Header().Get("Set-Cookie"), sessionCookieName+"=") {
				t.Fatal("setup did not start a session")
			}
		})
	}
}

func TestSetupRemovesCodeAndRefusesReuse(t *testing.T) {
	ts := newTestServer(t, true, "")
	code := ts.codeFromFile(t)

	if rec := ts.setup(code, testPassword, "10.0.0.1"); rec.Code != http.StatusOK {
		t.Fatalf("setup answered %d: %s", rec.Code, rec.Body.String())
	}

	if _, err := os.Stat(ts.ctx.SetupCodeFile); !os.IsNotExist(err) {
		t.Fatalf("setup code file still exists after setup (err=%v)", err)
	}

	if rec := ts.setup(code, "another password", "10.0.0.2"); rec.Code != http.StatusConflict {
		t.Fatalf("second setup with the used code answered %d, want 409", rec.Code)
	}
}

func TestSetupKeepsCodeWhenPasswordIsRejected(t *testing.T) {
	ts := newTestServer(t, true, "")
	code := ts.codeFromFile(t)

	if rec := ts.setup(code, "short", "10.0.0.1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("setup with a short password answered %d, want 400", rec.Code)
	}

	if rec := ts.setup(code, testPassword, "10.0.0.1"); rec.Code != http.StatusOK {
		t.Fatalf("setup after a rejected password answered %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSetupWrongCodesAreThrottledPerClient(t *testing.T) {
	ts := newTestServer(t, true, "")

	for range maxLoginAttempts {
		ts.setup("AAAA-AAAA", testPassword, "10.0.0.1")
	}

	// Even the right code is refused while the client is locked out.
	if rec := ts.setup(ts.codeFromFile(t), testPassword, "10.0.0.1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("locked-out client answered %d, want 429", rec.Code)
	}

	if rec := ts.setup(ts.codeFromFile(t), testPassword, "10.0.0.2"); rec.Code != http.StatusOK {
		t.Fatalf("another client answered %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSetupReplacesCodeAfterTooManyFailures(t *testing.T) {
	ts := newTestServer(t, true, "")
	oldCode := ts.codeFromFile(t)

	// Spread the attempts over clients so the per-client throttle does not
	// stop them first.
	for i := range maxSetupFailures {
		rec := ts.setup("AAAA-AAAA", testPassword, fmt.Sprintf("10.0.1.%d", i))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("wrong code %d answered %d, want 403", i+1, rec.Code)
		}
	}

	newCode := ts.codeFromFile(t)
	if newCode == oldCode {
		t.Fatalf("setup code is still %s after %d wrong codes", oldCode, maxSetupFailures)
	}

	if rec := ts.setup(oldCode, testPassword, "10.0.2.1"); rec.Code != http.StatusForbidden {
		t.Fatalf("the replaced code answered %d, want 403", rec.Code)
	}

	if rec := ts.setup(newCode, testPassword, "10.0.2.2"); rec.Code != http.StatusOK {
		t.Fatalf("the new code answered %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSetupCodeAtStart(t *testing.T) {
	t.Run("new code when the password hash was cleared", func(t *testing.T) {
		first := newTestServer(t, true, "")
		code := first.codeFromFile(t)

		// A restart with the hash still empty writes a different code.
		first.prepareSetupCode()
		if again := first.codeFromFile(t); again == code {
			t.Fatalf("restart kept setup code %s", code)
		}
	})

	t.Run("stale code removed once a password exists", func(t *testing.T) {
		ts := newTestServer(t, true, "")
		ts.ctx.AuthPassword = mustHash(t, testPassword)

		ts.prepareSetupCode()
		if _, err := os.Stat(ts.ctx.SetupCodeFile); !os.IsNotExist(err) {
			t.Fatalf("setup code file kept with a password set (err=%v)", err)
		}
	})

	t.Run("no code while authentication is disabled", func(t *testing.T) {
		ts := newTestServer(t, false, "")

		if _, err := os.Stat(ts.ctx.SetupCodeFile); !os.IsNotExist(err) {
			t.Fatalf("setup code file written with authentication disabled (err=%v)", err)
		}
		if rec := ts.setup("", testPassword, "10.0.0.1"); rec.Code != http.StatusBadRequest {
			t.Fatalf("setup with authentication disabled answered %d, want 400", rec.Code)
		}
	})
}

func TestExistingPasswordHashSignsIn(t *testing.T) {
	bcryptHash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	hashes := map[string]string{
		"argon2id": mustHash(t, testPassword),
		"bcrypt":   string(bcryptHash),
	}

	for name, hash := range hashes {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t, true, hash)

			if _, err := os.Stat(ts.ctx.SetupCodeFile); !os.IsNotExist(err) {
				t.Fatalf("setup code written although a password exists (err=%v)", err)
			}

			body := fmt.Sprintf(`{"username":"admin","password":%q}`, testPassword)
			rec := ts.post("/api/auth/login", body, "10.0.0.1")
			if rec.Code != http.StatusOK {
				t.Fatalf("login answered %d: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Header().Get("Set-Cookie"), sessionCookieName+"=") {
				t.Fatal("login did not start a session")
			}

			wrong := ts.post("/api/auth/login", `{"username":"admin","password":"wrong password"}`, "10.0.0.2")
			if wrong.Code != http.StatusUnauthorized {
				t.Fatalf("login with a wrong password answered %d, want 401", wrong.Code)
			}
		})
	}
}

func mustHash(t *testing.T, password string) string {
	t.Helper()

	hash, err := hashPassword(password)
	if err != nil {
		t.Fatal(err)
	}

	return hash
}

func TestThrottleIgnoresForwardedFor(t *testing.T) {
	cases := map[string]struct {
		hash    string
		path    string
		body    string
		refused int
	}{
		"login": {mustHash(t, testPassword), "/api/auth/login", `{"username":"admin","password":"wrong password"}`, http.StatusUnauthorized},
		"setup": {"", "/api/auth/setup", `{"code":"AAAA-AAAA","password":"correct horse battery"}`, http.StatusForbidden},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t, true, tc.hash)

			// Every attempt comes over the same connection address but
			// claims a different client in X-Forwarded-For and X-Real-IP.
			attempt := func(i int) int {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", i))
				req.Header.Set("X-Real-IP", fmt.Sprintf("198.51.100.%d", i))
				req.RemoteAddr = fmt.Sprintf("10.0.0.1:%d", 40000+i)
				rec := httptest.NewRecorder()
				ts.engine.ServeHTTP(rec, req)
				return rec.Code
			}

			for i := range maxLoginAttempts {
				if code := attempt(i); code != tc.refused {
					t.Fatalf("attempt %d answered %d, want %d", i+1, code, tc.refused)
				}
			}

			if code := attempt(maxLoginAttempts); code != http.StatusTooManyRequests {
				t.Fatalf("attempt after %d failures with a new forwarded address answered %d, want 429", maxLoginAttempts, code)
			}
		})
	}
}

func TestSetupCodeFileIsRecognized(t *testing.T) {
	code, err := newSetupCode()
	if err != nil {
		t.Fatal(err)
	}
	if !isSetupCodeFile([]byte(formatSetupCode(code) + "\n")) {
		t.Fatalf("own code %s not recognized", code)
	}
	for _, other := range []string{"", "ABCD-EFGH", "abcd-efgh\n", "ABCDE-FGH\n", "ABCD-EFG0\n", "ABCD-EFGH\nX", "AUTH_PASS\n", "DRY_RUN=1\n"} {
		if isSetupCodeFile([]byte(other)) {
			t.Errorf("%q recognized as a setup code", other)
		}
	}
}

// A wrong --setup-code-file must not cost the administrator a file at start-up.
func TestStartUpLeavesUnrelatedFileAtSetupCodePath(t *testing.T) {
	for _, hash := range []string{"", mustHash(t, testPassword)} {
		ts := newTestServer(t, true, hash)
		if err := os.MkdirAll(filepath.Dir(ts.ctx.SetupCodeFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ts.ctx.SetupCodeFile, []byte("something important\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts.prepareSetupCode()
		if got, err := os.ReadFile(ts.ctx.SetupCodeFile); err != nil || string(got) != "something important\n" {
			t.Fatalf("file changed: %q %v", got, err)
		}
		if hash == "" {
			if rec := ts.setup("", testPassword, "10.0.0.1"); rec.Code != http.StatusForbidden {
				t.Fatalf("without a stored code nothing may be accepted: %d", rec.Code)
			}
		}
	}
}

func TestIsolatedInstanceCannotReachOfficialAuthentication(t *testing.T) {
	official := t.TempDir()
	files := map[string]string{"unbalanced.sessions": `{"items":{}}`, "setup-code": "ABCD-EFGH\n"}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(official, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ts := newTestServer(t, true, "")
	lib.ProtectDirs(official)
	t.Cleanup(func() { lib.ProtectDirs() })

	// Both locations are redirected after start-up.
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(official), alias); err != nil {
		t.Fatal(err)
	}
	ts.ctx.SetupCodeFile = filepath.Join(alias, filepath.Base(official), "setup-code")
	ts.ctx.Paths.SessionsFile = filepath.Join(alias, filepath.Base(official), "unbalanced.sessions")
	ts.prepareSetupCode()
	ts.sessions["mine"] = session{Username: "admin"}
	if err := ts.saveSessionsLocked(); err == nil {
		t.Fatal("saving sessions into the official directory must fail")
	}
	ts.removeSetupCodeLocked()
	for name, want := range files {
		if got, err := os.ReadFile(filepath.Join(official, name)); err != nil || string(got) != want {
			t.Fatalf("official %s changed: %q %v", name, got, err)
		}
	}
	if rec := ts.setup("ABCD-EFGH", testPassword, "10.0.0.1"); rec.Code != http.StatusForbidden {
		t.Fatalf("the official code must not work here: %d", rec.Code)
	}
}

func TestStatusSaysWhetherSetupCodeIsAtOfficialLocation(t *testing.T) {
	status := func(ts *testServer) string {
		rec := httptest.NewRecorder()
		ts.engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
		return rec.Body.String()
	}
	custom := newTestServer(t, true, "")
	if body := status(custom); !strings.Contains(body, `"setupCodeElsewhere":true`) || strings.Contains(body, filepath.Dir(custom.ctx.SetupCodeFile)) {
		t.Fatalf("custom location is announced without its path: %s", body)
	}
	custom.ctx.SetupCodeFile = common.DefaultSetupCodeFile
	if body := status(custom); strings.Contains(body, "setupCodeElsewhere") {
		t.Fatalf("official location: %s", body)
	}
	if body := status(newTestServer(t, true, mustHash(t, testPassword))); strings.Contains(body, "setupCodeElsewhere") {
		t.Fatalf("nothing to announce once a password exists: %s", body)
	}
}
