package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookieName = "misstube_session"
	sessionTTL        = 7 * 24 * time.Hour
	loginMaxFailures  = 5
	loginWindow       = time.Minute
	maxLoginClients   = 4096
)

type Server struct {
	mgr          *Manager
	indexHTML    []byte
	static       http.Handler
	authEnabled  bool
	auth         *authStore
	sessionKey   []byte
	loginMu      sync.Mutex
	loginSweep   time.Time
	loginFails   map[string]*loginFailure
	proxyTests   chan struct{}
	proxyTestURL string
}

type loginFailure struct {
	start time.Time
	count int
}

func NewServer(mgr *Manager) (*Server, error) {
	index, err := fs.ReadFile(webFS, "web/index.html")
	if err != nil {
		return nil, err
	}
	staticRoot, err := fs.Sub(webFS, "web/static")
	if err != nil {
		return nil, err
	}
	s := &Server{
		mgr:          mgr,
		indexHTML:    index,
		static:       http.StripPrefix("/static/", http.FileServer(http.FS(staticRoot))),
		loginFails:   make(map[string]*loginFailure),
		proxyTests:   make(chan struct{}, 2),
		proxyTestURL: "https://example.com/",
	}
	if mgr.cfg.authEnabled() {
		s.authEnabled = true
		store, err := newAuthStore(mgr.cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("load auth credentials: %w", err)
		}
		s.auth = store
		key, err := loadSessionKey(filepath.Join(mgr.cfg.DataDir, "session.key"))
		if err != nil {
			return nil, fmt.Errorf("load session key: %w", err)
		}
		s.sessionKey = key
	}
	return s, nil
}

func loadSessionKey(path string) ([]byte, error) {
	if data, err := os.ReadFile(path); err == nil {
		if len(data) == 32 {
			return data, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

func (s *Server) Handler() http.Handler {
	protected := http.NewServeMux()
	protected.HandleFunc("GET /api/state", s.handleState)
	protected.HandleFunc("POST /api/probe", s.handleProbe)
	protected.HandleFunc("POST /api/tasks", s.handleAddTask)
	protected.HandleFunc("POST /api/tasks/{id}/cancel", s.handleCancel)
	protected.HandleFunc("POST /api/tasks/{id}/retry", s.handleRetry)
	protected.HandleFunc("DELETE /api/tasks/{id}", s.handleDelete)
	protected.HandleFunc("GET /api/tasks/{id}/file", s.handleFile)
	protected.HandleFunc("POST /api/settings", s.handleSettings)
	protected.HandleFunc("POST /api/settings/test-proxy", s.handleTestProxy)
	protected.HandleFunc("POST /api/auth/credentials", s.handleCredentials)

	root := http.NewServeMux()
	root.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	root.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	root.HandleFunc("POST /api/auth/setup", s.handleSetup)
	root.HandleFunc("POST /api/login", s.handleLogin)
	root.HandleFunc("POST /api/logout", s.handleLogout)
	root.HandleFunc("GET /{$}", s.handleIndex)
	root.HandleFunc("GET /login", s.handleIndex)
	root.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		s.static.ServeHTTP(w, r)
	}))
	root.Handle("/api/", s.requireAuth(protected))
	return securityHeaders(sameOriginGuard(root))
}

func sameOriginGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			origin := r.Header.Get("Origin")
			if origin == "" {
				origin = r.Header.Get("Referer")
			}
			if origin != "" {
				u, err := url.Parse(origin)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					writeAPIError(w, http.StatusForbidden, "请求来源不合法")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; font-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	if !s.authEnabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.authenticated(r) {
			next.ServeHTTP(w, r)
			return
		}
		writeAPIError(w, http.StatusUnauthorized, "请先登录")
	})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	setupRequired := s.authEnabled && !s.auth.hasCredentials()
	writeJSON(w, http.StatusOK, map[string]bool{
		"auth_enabled":   s.authEnabled,
		"authenticated":  !s.authEnabled || s.authenticated(r),
		"setup_required": setupRequired,
	})
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.authEnabled {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if !s.auth.hasCredentials() {
		writeAPIError(w, http.StatusConflict, "尚未设置账号密码，请先初始化")
		return
	}
	var req loginRequest
	if err := readJSON(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	ip := remoteIP(r)
	attempt := s.reserveLoginAttempt(ip)
	if attempt == nil {
		writeAPIError(w, http.StatusTooManyRequests, "尝试次数过多，请稍后再试")
		return
	}
	if !s.auth.verify(req.Username, req.Password) {
		writeAPIError(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	s.clearLoginFailures(ip, attempt)
	s.setSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !s.authEnabled {
		writeAPIError(w, http.StatusBadRequest, "未启用认证")
		return
	}
	if s.auth.hasCredentials() {
		writeAPIError(w, http.StatusConflict, "账号已初始化，请直接登录")
		return
	}
	var req loginRequest
	if err := readJSON(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.auth.setCredentials(req.Username, req.Password); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errCredentialsInitialized) {
			status = http.StatusConflict
		}
		writeAPIError(w, status, err.Error())
		return
	}
	s.setSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleCredentials(w http.ResponseWriter, r *http.Request) {
	if !s.authEnabled {
		writeAPIError(w, http.StatusBadRequest, "未启用认证")
		return
	}
	var req loginRequest
	if err := readJSON(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.auth.updateCredentials(req.Username, req.Password); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"username": s.auth.username()})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request) {
	expires := time.Now().Add(sessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    s.signSession(expires),
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(sessionTTL / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) signSession(expires time.Time) string {
	payload := strconv.FormatInt(expires.Unix(), 10)
	mac := hmac.New(sha256.New, s.sessionKey)
	_, _ = mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) authenticated(r *http.Request) bool {
	if !s.authEnabled {
		return true
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return false
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 2 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.sessionKey)
	_, _ = mac.Write(payload)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return false
	}
	expires, err := strconv.ParseInt(string(payload), 10, 64)
	if err != nil {
		return false
	}
	return time.Now().Unix() < expires
}

// Count each attempt before verifying so simultaneous requests share the limit.
func (s *Server) reserveLoginAttempt(ip string) *loginFailure {
	now := time.Now()
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if now.Sub(s.loginSweep) >= loginWindow {
		for client, attempt := range s.loginFails {
			if now.Sub(attempt.start) >= loginWindow {
				delete(s.loginFails, client)
			}
		}
		s.loginSweep = now
	}
	f := s.loginFails[ip]
	if f == nil || now.Sub(f.start) >= loginWindow {
		if f == nil && len(s.loginFails) >= maxLoginClients {
			return nil
		}
		f = &loginFailure{start: now}
		s.loginFails[ip] = f
	}
	if f.count >= loginMaxFailures {
		return nil
	}
	f.count++
	return f
}

func (s *Server) clearLoginFailures(ip string, attempt *loginFailure) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if s.loginFails[ip] == attempt {
		delete(s.loginFails, ip)
	}
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(s.indexHTML)
}

type stateResponse struct {
	Version      string   `json:"version"`
	Settings     Settings `json:"settings"`
	Tasks        []*Task  `json:"tasks"`
	DownloadDir  string   `json:"download_dir"`
	AuthEnabled  bool     `json:"auth_enabled"`
	AuthUsername string   `json:"auth_username,omitempty"`
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	settings, tasks := s.mgr.Snapshot()
	if tasks == nil {
		tasks = []*Task{}
	}
	var authUsername string
	if s.authEnabled && s.auth != nil {
		authUsername = s.auth.username()
	}
	writeJSON(w, http.StatusOK, stateResponse{
		Version:      s.mgr.version,
		Settings:     settings,
		Tasks:        tasks,
		DownloadDir:  s.mgr.cfg.DownloadDir,
		AuthEnabled:  s.authEnabled,
		AuthUsername: authUsername,
	})
}

type probeRequest struct {
	URL string `json:"url"`
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	var req probeRequest
	if err := readJSON(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, _, err := parseMissavInput(req.URL); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := s.mgr.Probe(r.Context(), req.URL)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

type addTaskRequest struct {
	URL     string `json:"url"`
	Quality string `json:"quality"`
}

func (s *Server) handleAddTask(w http.ResponseWriter, r *http.Request) {
	var req addTaskRequest
	if err := readJSON(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	task, err := s.mgr.AddTask(req.URL, req.Quality)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errTaskAlreadyQueued) {
			status = http.StatusConflict
		}
		writeAPIError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	err := s.mgr.CancelTask(r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleRetry(w http.ResponseWriter, r *http.Request) {
	err := s.mgr.RetryTask(r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	deleteFile := false
	if raw := r.URL.Query().Get("delete_file"); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			deleteFile = v
		}
	}
	if err := s.mgr.DeleteTask(r.PathValue("id"), deleteFile); err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	path, name, err := s.mgr.TaskFile(r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "file not found")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeAPIError(w, http.StatusNotFound, "file not found")
		return
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if disposition == "" {
		disposition = `attachment; filename="download.mp4"`
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, info.ModTime(), file)
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	var next Settings
	if err := readJSON(w, r, &next); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.mgr.UpdateSettings(next); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	settings, _ := s.mgr.Snapshot()
	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) handleTestProxy(w http.ResponseWriter, r *http.Request) {
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentType != "application/json" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "请求必须使用 application/json")
		return
	}
	var body struct {
		Proxy string `json:"proxy"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := readJSON(w, r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	proxy, err := normalizeProxy(body.Proxy)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "代理地址不合法："+err.Error())
		return
	}
	if proxy == "" {
		writeAPIError(w, http.StatusBadRequest, "请输入代理地址")
		return
	}
	select {
	case s.proxyTests <- struct{}{}:
		defer func() { <-s.proxyTests }()
	default:
		writeAPIError(w, http.StatusTooManyRequests, "代理测试繁忙，请稍后重试")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	start := time.Now()
	if err := probeProxy(ctx, proxy, s.proxyTestURL); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		writeAPIError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"elapsed_ms": time.Since(start).Milliseconds()})
}

func writeTaskError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, errTaskNotFound):
		status = http.StatusNotFound
	case errors.Is(err, errTaskBusy), errors.Is(err, errTaskNotActive), errors.Is(err, errTaskNotRetryable), errors.Is(err, errTaskAlreadyQueued):
		status = http.StatusConflict
	}
	writeAPIError(w, status, err.Error())
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		return errors.New("invalid JSON request body")
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("invalid JSON request body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

func writeAPIError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
