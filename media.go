package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

const chromeSecCHUA = `"Chromium";v="154", "Not?A_Brand";v="24", "Google Chrome";v="154"`

// mediaRouter sends media requests through one of several browser-impersonating
// TLS clients. With mode "auto" the configured proxy is tried first and direct
// egress is used only when the proxy path is blocked by Cloudflare. This is
// needed because shared proxy exits are frequently challenged while the CDN is
// still reachable from a clean residential/direct IP.
type mediaDoer interface {
	Do(*fhttp.Request) (*fhttp.Response, error)
	Close()
}

type mediaRouter struct {
	clients   []mediaDoer
	labels    []string
	preferred atomic.Int32
}

func newMediaRouter(proxyRaw, mode string) (*mediaRouter, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "proxy", "direct":
	default:
		return nil, fmt.Errorf("invalid media proxy mode %q", mode)
	}

	type spec struct {
		label string
		proxy string
	}
	var specs []spec
	proxyRaw = strings.TrimSpace(proxyRaw)
	switch {
	case proxyRaw == "" && mode == "proxy":
		// Fail closed, but let the app start so the user can correct settings.
		return &mediaRouter{}, nil
	case proxyRaw == "":
		specs = []spec{{label: "direct"}}
	case mode == "direct":
		specs = []spec{{label: "direct"}}
	case mode == "proxy":
		specs = []spec{{label: "proxy", proxy: proxyRaw}}
	default:
		specs = []spec{
			{label: "proxy", proxy: proxyRaw},
			{label: "direct"},
		}
	}

	router := &mediaRouter{}
	for _, sp := range specs {
		client, err := newTLSClient(sp.proxy)
		if err != nil {
			router.Close()
			return nil, err
		}
		router.clients = append(router.clients, client)
		router.labels = append(router.labels, sp.label)
	}
	return router, nil
}

func newTLSClient(proxyRaw string) (mediaDoer, error) {
	opts := []tlsclient.HttpClientOption{
		tlsclient.WithTimeoutSeconds(600),
		tlsclient.WithClientProfile(profiles.Chrome_154),
		tlsclient.WithCookieJar(tlsclient.NewCookieJar()),
		tlsclient.WithDisableHttp3(),
		tlsclient.WithCustomRedirectFunc(func(req *fhttp.Request, via []*fhttp.Request) error {
			return checkRedirectTarget(req.URL, len(via), allowedMediaHost)
		}),
	}
	if proxyRaw != "" {
		opts = append(opts, tlsclient.WithProxyUrl(proxyRaw))
	}
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), opts...)
	if err != nil {
		return nil, fmt.Errorf("create TLS client: %w", err)
	}
	return client, nil
}

func (mr *mediaRouter) ResetPreference() {
	mr.preferred.Store(0)
}

func (mr *mediaRouter) Close() {
	for _, client := range mr.clients {
		client.Close()
	}
}

func (mr *mediaRouter) Get(ctx context.Context, rawURL string) (*fhttp.Response, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("invalid media URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("unsupported media URL scheme %q", parsed.Scheme)
	}
	if !allowedMediaHost(parsed.Hostname()) {
		return nil, fmt.Errorf("unexpected media host %q", parsed.Hostname())
	}

	if len(mr.clients) == 0 {
		return nil, fmt.Errorf("media proxy mode is proxy-only but no proxy is configured")
	}
	start := int(mr.preferred.Load())
	if start < 0 || start >= len(mr.clients) {
		start = 0
	}
	var attempts []string
	for i := 0; i < len(mr.clients); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		idx := (start + i) % len(mr.clients)
		req, err := newMediaRequest(ctx, rawURL)
		if err != nil {
			return nil, err
		}
		resp, err := mr.clients[idx].Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			attempts = append(attempts, fmt.Sprintf("%s: %v", mr.labels[idx], err))
			continue
		}
		if isBlockedMediaResponse(resp) {
			attempts = append(attempts, fmt.Sprintf("%s: HTTP %d", mr.labels[idx], resp.StatusCode))
			_ = resp.Body.Close()
			continue
		}
		mr.preferred.Store(int32(idx))
		if idx != start {
			slog.Info("media egress switched", "from", mr.labels[start], "to", mr.labels[idx])
		}
		return resp, nil
	}
	if len(attempts) == 0 {
		return nil, fmt.Errorf("media request failed")
	}
	return nil, fmt.Errorf("media CDN request blocked or failed (%s)", strings.Join(attempts, "; "))
}

func newMediaRequest(ctx context.Context, rawURL string) (*fhttp.Request, error) {
	req, err := fhttp.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	headers := [][2]string{
		{"sec-ch-ua", chromeSecCHUA},
		{"sec-ch-ua-mobile", "?0"},
		{"sec-ch-ua-platform", `"Windows"`},
		{"upgrade-insecure-requests", "1"},
		{"User-Agent", browserUserAgent},
		{"Accept", "*/*"},
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Mode", "cors"},
		{"Sec-Fetch-User", "?1"},
		{"Sec-Fetch-Dest", "empty"},
		{"Referer", missavMediaRef},
		{"Accept-Encoding", "gzip, deflate, br, zstd"},
		{"Accept-Language", "en-US,en;q=0.9"},
		{"Priority", "u=0, i"},
		{"Cache-Control", "max-age=0"},
		{"Origin", missavMediaOrig},
	}
	for _, h := range headers {
		req.Header.Set(h[0], h[1])
	}
	return req, nil
}

func isBlockedMediaResponse(resp *fhttp.Response) bool {
	switch resp.StatusCode {
	case http.StatusForbidden, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	if resp.StatusCode == http.StatusOK {
		if strings.Contains(strings.ToLower(resp.Header.Get("cf-mitigated")), "challenge") {
			return true
		}
		contentType := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.Contains(contentType, "text/html") {
			return true
		}
	}
	return false
}

func allowedMediaHost(host string) bool {
	host = normalizeHost(host)
	if host == "surrit.com" || strings.HasSuffix(host, ".surrit.com") {
		return true
	}
	if host == "mrstcdn.store" || strings.HasSuffix(host, ".mrstcdn.store") {
		return true
	}
	return false
}

type mediaResource struct {
	status int
	body   []byte
	url    string
}

func fetchMediaResource(ctx context.Context, media *mediaRouter, rawURL string, limit int64) (mediaResource, error) {
	resp, err := media.Get(ctx, rawURL)
	if err != nil {
		return mediaResource{}, err
	}
	defer resp.Body.Close()
	result := mediaResource{status: resp.StatusCode, url: rawURL}
	if resp.Request != nil && resp.Request.URL != nil {
		result.url = resp.Request.URL.String()
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return result, err
	}
	if int64(len(body)) > limit {
		return result, fmt.Errorf("media response exceeds %d bytes", limit)
	}
	result.body = body
	return result, nil
}

func fetchMediaBytes(ctx context.Context, media *mediaRouter, rawURL string, limit int64) (int, []byte, error) {
	result, err := fetchMediaResource(ctx, media, rawURL, limit)
	return result.status, result.body, err
}
