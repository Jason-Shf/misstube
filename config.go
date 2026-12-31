package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const (
	defaultSegmentConcurrency = 8
	defaultMaxDownloads       = 1
	// maxSegmentConcurrency is deliberately conservative: a single task can
	// already open this many connections to the CDN.
	maxSegmentConcurrency = 32
	maxConcurrentTasks    = 8
)

type Settings struct {
	Proxy                  string `json:"proxy"`
	SegmentConcurrency     int    `json:"segment_concurrency"`
	MaxConcurrentDownloads int    `json:"max_concurrent_downloads"`
	MediaProxyMode         string `json:"media_proxy_mode"`
}

func defaultSettings() Settings {
	return Settings{
		SegmentConcurrency:     defaultSegmentConcurrency,
		MaxConcurrentDownloads: defaultMaxDownloads,
		MediaProxyMode:         "auto",
	}
}

type appConfig struct {
	ListenAddr   string
	DownloadDir  string
	DataDir      string
	AuthEnabled  bool
	Ffmpeg       string
	Cookie       string
	MaxSegments  int
	SeedSettings Settings
}

func (c appConfig) authEnabled() bool {
	return c.AuthEnabled
}

func loadAppConfig() (appConfig, error) {
	host := envOrDefault("MISSTUBE_HOST", "0.0.0.0")
	portRaw := envOrDefault("MISSTUBE_PORT", "8080")
	port, err := strconv.Atoi(portRaw)
	if err != nil || port < 1 || port > 65535 {
		return appConfig{}, fmt.Errorf("MISSTUBE_PORT must be an integer from 1 to 65535")
	}

	authEnabled := false
	if raw, ok := envNonEmpty("MISSTUBE_AUTH_ENABLED"); ok {
		v, err := strconv.ParseBool(strings.ToLower(raw))
		if err != nil {
			return appConfig{}, fmt.Errorf("MISSTUBE_AUTH_ENABLED must be true or false")
		}
		authEnabled = v
	}

	seed := defaultSettings()
	if err := validateSettings(&seed); err != nil {
		return appConfig{}, err
	}

	maxSegments := 0
	if raw, ok := envNonEmpty("MISSTUBE_MAX_SEGMENTS"); ok {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return appConfig{}, fmt.Errorf("MISSTUBE_MAX_SEGMENTS must be a non-negative integer")
		}
		maxSegments = n
	}

	return appConfig{
		ListenAddr:   net.JoinHostPort(host, strconv.Itoa(port)),
		DownloadDir:  envOrDefault("MISSTUBE_DOWNLOAD_DIR", "downloads"),
		DataDir:      envOrDefault("MISSTUBE_DATA_DIR", "data"),
		AuthEnabled:  authEnabled,
		Ffmpeg:       envOrDefault("MISSTUBE_FFMPEG", "ffmpeg"),
		Cookie:       os.Getenv("MISSTUBE_COOKIE"),
		MaxSegments:  maxSegments,
		SeedSettings: seed,
	}, nil
}

func validateSettings(s *Settings) error {
	proxy, err := normalizeProxy(s.Proxy)
	if err != nil {
		return err
	}
	s.Proxy = proxy
	if s.SegmentConcurrency < 1 || s.SegmentConcurrency > maxSegmentConcurrency {
		return fmt.Errorf("segment concurrency must be between 1 and %d", maxSegmentConcurrency)
	}
	if s.MaxConcurrentDownloads < 1 || s.MaxConcurrentDownloads > maxConcurrentTasks {
		return fmt.Errorf("max concurrent downloads must be between 1 and %d", maxConcurrentTasks)
	}
	mode := strings.ToLower(strings.TrimSpace(s.MediaProxyMode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "proxy", "direct":
	default:
		return fmt.Errorf("media proxy mode must be auto, proxy, or direct")
	}
	s.MediaProxyMode = mode
	return nil
}

func normalizeProxy(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid proxy URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", fmt.Errorf("unsupported proxy scheme (use http, https, socks5 or socks5h)")
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("proxy URL is missing a host")
	}
	_, portText, err := net.SplitHostPort(u.Host)
	if err != nil {
		return "", fmt.Errorf("proxy host must include a port")
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return "", fmt.Errorf("proxy URL must include a port from 1 to 65535")
	}
	if (u.EscapedPath() != "" && u.EscapedPath() != "/") || u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") {
		return "", fmt.Errorf("proxy URL must not contain a path, query or fragment")
	}
	if (u.Scheme == "socks5" || u.Scheme == "socks5h") && u.User != nil {
		password, _ := u.User.Password()
		if len(u.User.Username()) > 255 || len(password) > 255 {
			return "", fmt.Errorf("socks5 credentials are too long")
		}
	}
	return u.String(), nil
}

func redactProxy(raw string) string {
	if raw == "" {
		return "direct"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "invalid proxy"
	}
	if u.User != nil {
		u.User = url.User("***")
	}
	return u.String()
}

func envOrDefault(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func envNonEmpty(name string) (string, bool) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false
	}
	return v, true
}
