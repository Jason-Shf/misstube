package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newAuthTestServer(t *testing.T, enabled bool, user, pass string) *Server {
	t.Helper()
	mgr := &Manager{cfg: appConfig{
		DataDir:     t.TempDir(),
		AuthEnabled: enabled,
	}}
	s, err := NewServer(mgr)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if s.authEnabled != enabled {
		t.Fatalf("authEnabled = %v, want %v", s.authEnabled, enabled)
	}
	if enabled && user != "" {
		if err := s.auth.setCredentials(user, pass); err != nil {
			t.Fatalf("setCredentials: %v", err)
		}
	}
	return s
}

func postJSON(h http.Handler, path string, body any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func doLogin(h http.Handler, username, password string) *httptest.ResponseRecorder {
	return postJSON(h, "/api/login", map[string]string{"username": username, "password": password})
}

func doSetup(h http.Handler, username, password string) *httptest.ResponseRecorder {
	return postJSON(h, "/api/auth/setup", map[string]string{"username": username, "password": password})
}

func findSessionCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	return nil
}

func TestRequireAuthReturnsJSONWithoutBrowserChallenge(t *testing.T) {
	s := newAuthTestServer(t, true, "Jason", "secret")
	h := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != "" {
		t.Fatalf("WWW-Authenticate = %q, want empty", got)
	}
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	if payload["error"] == "" {
		t.Fatal("expected error message in JSON response")
	}
}

func TestPublicPageAndStaticAssetsNeedNoLogin(t *testing.T) {
	s := newAuthTestServer(t, true, "Jason", "secret")
	h := s.Handler()

	for _, path := range []string{"/", "/login", "/static/app.js", "/static/style.css"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "" {
			t.Fatalf("GET %s set WWW-Authenticate", path)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "login-view") || !strings.Contains(body, "login-username") {
		t.Fatal("index page does not contain the login form")
	}
}

func TestLoginCreatesSessionAndProtectsAPI(t *testing.T) {
	s := newAuthTestServer(t, true, "Jason", "secret")
	h := s.Handler()

	wrong := doLogin(h, "Jason", "wrong")
	if wrong.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status = %d, want 401", wrong.Code)
	}
	if len(wrong.Result().Cookies()) != 0 {
		t.Fatal("failed login should not set a cookie")
	}
	if got := wrong.Header().Get("WWW-Authenticate"); got != "" {
		t.Fatalf("failed login set WWW-Authenticate: %q", got)
	}

	ok := doLogin(h, "Jason", "secret")
	if ok.Code != http.StatusOK {
		t.Fatalf("login status = %d, want 200", ok.Code)
	}
	cookie := findSessionCookie(ok)
	if cookie == nil {
		t.Fatal("login did not set session cookie")
	}
	if !cookie.HttpOnly {
		t.Fatal("session cookie must be HttpOnly")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("SameSite = %v, want Lax", cookie.SameSite)
	}
	if cookie.MaxAge <= 0 {
		t.Fatalf("MaxAge = %d, want positive", cookie.MaxAge)
	}

	protected := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authorized request status = %d, want 200", rec.Code)
	}

	tampered := *cookie
	tampered.Value += "x"
	req = httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.AddCookie(&tampered)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered cookie status = %d, want 401", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var status map[string]bool
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("auth status decode: %v", err)
	}
	if !status["auth_enabled"] || !status["authenticated"] || status["setup_required"] {
		t.Fatalf("auth status = %v, want enabled, authenticated, not setup_required", status)
	}

	logout := httptest.NewRecorder()
	h.ServeHTTP(logout, httptest.NewRequest(http.MethodPost, "/api/logout", nil))
	logoutCookie := findSessionCookie(logout)
	if logoutCookie == nil || logoutCookie.MaxAge >= 0 {
		t.Fatal("logout should expire the session cookie")
	}
}

func TestSetupFlow(t *testing.T) {
	s := newAuthTestServer(t, true, "", "")
	h := s.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
	var status map[string]bool
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("auth status decode: %v", err)
	}
	if !status["auth_enabled"] || status["authenticated"] || !status["setup_required"] {
		t.Fatalf("auth status = %v, want enabled, not authenticated, setup_required", status)
	}

	if resp := doLogin(h, "Jason", "secret"); resp.Code != http.StatusConflict {
		t.Fatalf("login before setup status = %d, want 409", resp.Code)
	}
	if resp := doSetup(h, "", "secret"); resp.Code != http.StatusBadRequest {
		t.Fatalf("empty username setup status = %d, want 400", resp.Code)
	}
	if resp := doSetup(h, "Jason", ""); resp.Code != http.StatusBadRequest {
		t.Fatalf("empty password setup status = %d, want 400", resp.Code)
	}

	setup := doSetup(h, "Jason", "secret")
	if setup.Code != http.StatusOK {
		t.Fatalf("setup status = %d, want 200", setup.Code)
	}
	if cookie := findSessionCookie(setup); cookie == nil {
		t.Fatal("setup did not set session cookie")
	}
	if resp := doSetup(h, "Other", "secret"); resp.Code != http.StatusConflict {
		t.Fatalf("second setup status = %d, want 409", resp.Code)
	}

	path := filepath.Join(s.mgr.cfg.DataDir, "auth.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("auth.json not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("auth.json mode = %o, want 600", perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read auth.json: %v", err)
	}
	if strings.Contains(string(data), "secret") {
		t.Fatal("auth.json must not contain the plaintext password")
	}
}

func TestUpdateCredentials(t *testing.T) {
	s := newAuthTestServer(t, true, "Jason", "secret")
	h := s.Handler()

	login := doLogin(h, "Jason", "secret")
	if login.Code != http.StatusOK {
		t.Fatalf("initial login status = %d, want 200", login.Code)
	}
	cookie := findSessionCookie(login)
	if cookie == nil {
		t.Fatal("login did not set cookie")
	}

	update := postJSON(h, "/api/auth/credentials", map[string]string{
		"username": "NewUser",
		"password": "newpass",
	})
	if update.Code != http.StatusUnauthorized {
		t.Fatalf("credentials update without session status = %d, want 401", update.Code)
	}

	update = postJSON(h, "/api/auth/credentials", map[string]string{
		"username": "NewUser",
		"password": "newpass",
	})
	// add cookie manually since postJSON has no cookie support
	data, _ := json.Marshal(map[string]string{"username": "NewUser", "password": "newpass"})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/credentials", strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("credentials update status = %d, want 200", rec.Code)
	}
	var updated map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("update response decode: %v", err)
	}
	if updated["username"] != "NewUser" {
		t.Fatalf("updated username = %q, want NewUser", updated["username"])
	}

	if resp := doLogin(h, "Jason", "secret"); resp.Code != http.StatusUnauthorized {
		t.Fatalf("old credentials login status = %d, want 401", resp.Code)
	}
	newLogin := doLogin(h, "NewUser", "newpass")
	if newLogin.Code != http.StatusOK {
		t.Fatalf("new credentials login status = %d, want 200", newLogin.Code)
	}
	newCookie := findSessionCookie(newLogin)
	if newCookie == nil {
		t.Fatal("new login did not set cookie")
	}

	// Password left empty keeps the current password.
	req = httptest.NewRequest(http.MethodPost, "/api/auth/credentials", strings.NewReader(`{"username":"Renamed","password":""}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(newCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename without password status = %d, want 200", rec.Code)
	}
	if resp := doLogin(h, "Renamed", "newpass"); resp.Code != http.StatusOK {
		t.Fatalf("renamed login status = %d, want 200", resp.Code)
	}
}

func TestAuthStatusWhenDisabled(t *testing.T) {
	s := newAuthTestServer(t, false, "", "")
	h := s.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
	var status map[string]bool
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("auth status decode: %v", err)
	}
	if status["auth_enabled"] || !status["authenticated"] || status["setup_required"] {
		t.Fatalf("auth status = %v, want disabled, authenticated, not setup_required", status)
	}

	protected := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("auth disabled status = %d, want 200", rec.Code)
	}
}

func TestLoginRateLimitAndCrossOriginGuard(t *testing.T) {
	s := newAuthTestServer(t, true, "Jason", "secret")
	h := s.Handler()

	for i := 0; i < loginMaxFailures; i++ {
		rec := doLogin(h, "Jason", "wrong")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i+1, rec.Code)
		}
	}
	rec := doLogin(h, "Jason", "secret")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("rate limited status = %d, want 429", rec.Code)
	}

	fresh := newAuthTestServer(t, true, "Jason", "secret")
	body := strings.NewReader(`{"username":"Jason","password":"secret"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/login", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://evil.example")
	rec = httptest.NewRecorder()
	fresh.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login status = %d, want 403", rec.Code)
	}
}

func TestProxyTestUsesSubmittedProxyWithoutSaving(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.String() != "http://example.com/check" {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	s := newAuthTestServer(t, false, "", "")
	s.proxyTestURL = "http://example.com/check"
	s.mgr.settings = defaultSettings()
	s.mgr.settings.Proxy = "http://saved-proxy.example:8080"
	rec := postJSON(s.Handler(), "/api/settings/test-proxy", map[string]string{"proxy": proxy.URL})
	if rec.Code != http.StatusOK {
		t.Fatalf("test status = %d: %s", rec.Code, rec.Body)
	}
	var result map[string]int64
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if elapsed, ok := result["elapsed_ms"]; !ok || elapsed < 0 {
		t.Fatalf("invalid result: %+v", result)
	}
	if s.mgr.settings.Proxy != "http://saved-proxy.example:8080" {
		t.Fatal("testing the proxy changed settings")
	}
	if _, err := os.Stat(s.mgr.settingsPath()); !os.IsNotExist(err) {
		t.Fatalf("testing the proxy should not create settings.json: %v", err)
	}
}

func TestProxyTestRejectsInvalidAndUnauthenticatedRequests(t *testing.T) {
	const path = "/api/settings/test-proxy"
	protected := newAuthTestServer(t, true, "", "").Handler()
	if rec := postJSON(protected, path, map[string]string{"proxy": "http://localhost:8081"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", rec.Code)
	}
	h := newAuthTestServer(t, false, "", "").Handler()
	for _, proxy := range []string{"", "http://127.0.0.1:65536"} {
		if rec := postJSON(h, path, map[string]string{"proxy": proxy}); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid proxy status = %d", rec.Code)
		}
	}
	for _, tc := range []struct {
		contentType, origin, body string
		status                    int
	}{
		{"text/plain", "", `{}`, http.StatusUnsupportedMediaType},
		{"application/json", "https://other.example", `{}`, http.StatusForbidden},
		{"application/json", "", `{} {}`, http.StatusBadRequest},
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.contentType)
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("status = %d, want %d", rec.Code, tc.status)
		}
	}
}

func TestAuthStoreCannotInitializeTwice(t *testing.T) {
	s := newAuthTestServer(t, true, "Original", "first")
	if err := s.auth.setCredentials("Other", "second"); err != errCredentialsInitialized {
		t.Fatalf("second initialization error = %v", err)
	}
	if !s.auth.verify("Original", "first") || s.auth.verify("Other", "second") {
		t.Fatal("initialization overwrote the original credentials")
	}
}

func TestLoginAttemptReservationIsBoundedUnderConcurrency(t *testing.T) {
	s := newAuthTestServer(t, false, "", "")
	const total = 20
	results := make(chan bool, total)
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Go(func() { results <- s.reserveLoginAttempt("127.0.0.1") != nil })
	}
	wg.Wait()
	close(results)
	var allowed int
	for ok := range results {
		if ok {
			allowed++
		}
	}
	if allowed != loginMaxFailures {
		t.Fatalf("allowed %d concurrent attempts, want %d", allowed, loginMaxFailures)
	}
}
