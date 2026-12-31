package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	fhttp "github.com/bogdanfinn/fhttp"
)

type fakeMediaDoer struct {
	status      int
	contentType string
	body        string
	err         error
	calls       int
	last        *fhttp.Request
	finalURL    string
	closed      int
}

func (f *fakeMediaDoer) Do(req *fhttp.Request) (*fhttp.Response, error) {
	f.calls++
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	status := f.status
	if status == 0 {
		status = http.StatusOK
	}
	header := make(fhttp.Header)
	if f.contentType != "" {
		header.Set("Content-Type", f.contentType)
	}
	if f.finalURL != "" {
		var err error
		req, err = fhttp.NewRequest(http.MethodGet, f.finalURL, nil)
		if err != nil {
			return nil, err
		}
	}
	return &fhttp.Response{
		Status:        http.StatusText(status),
		StatusCode:    status,
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(f.body)),
		ContentLength: int64(len(f.body)),
		Request:       req,
	}, nil
}

func (f *fakeMediaDoer) Close() {
	f.closed++
}

func newTestRouter(clients ...mediaDoer) *mediaRouter {
	labels := make([]string, len(clients))
	for i := range labels {
		labels[i] = "client"
	}
	return &mediaRouter{clients: clients, labels: labels}
}

func TestMediaRouterFallsBackAndRemembers(t *testing.T) {
	blocked := &fakeMediaDoer{status: http.StatusForbidden, contentType: "text/html", body: "<title>Just a moment...</title>"}
	direct := &fakeMediaDoer{status: http.StatusOK, contentType: "application/vnd.apple.mpegurl", body: "#EXTM3U\n"}
	router := newTestRouter(blocked, direct)

	resp, err := router.Get(context.Background(), "https://c.surrit.com/uuid/playlist.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if blocked.calls != 1 || direct.calls != 1 {
		t.Fatalf("calls after fallback: blocked=%d direct=%d", blocked.calls, direct.calls)
	}
	if router.preferred.Load() != 1 {
		t.Fatalf("preferred = %d, want 1", router.preferred.Load())
	}

	resp, err = router.Get(context.Background(), "https://c.surrit.com/uuid/video.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if blocked.calls != 1 || direct.calls != 2 {
		t.Fatalf("calls after sticky route: blocked=%d direct=%d", blocked.calls, direct.calls)
	}
}

func TestMediaRouterHandlesTransportError(t *testing.T) {
	broken := &fakeMediaDoer{err: errors.New("proxy dial failed")}
	direct := &fakeMediaDoer{status: http.StatusOK, contentType: "video/mp2t", body: "ts"}
	router := newTestRouter(broken, direct)
	resp, err := router.Get(context.Background(), "https://c.surrit.com/uuid/0.jpeg")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if direct.calls != 1 {
		t.Fatalf("direct calls = %d", direct.calls)
	}
}

func TestMediaRouterRejectsBlockedHTML200(t *testing.T) {
	challenge := &fakeMediaDoer{status: http.StatusOK, contentType: "text/html; charset=UTF-8", body: "<title>Just a moment...</title>"}
	direct := &fakeMediaDoer{status: http.StatusOK, contentType: "application/vnd.apple.mpegurl", body: "#EXTM3U\n"}
	router := newTestRouter(challenge, direct)
	resp, err := router.Get(context.Background(), "https://c.surrit.com/uuid/playlist.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if challenge.calls != 1 || direct.calls != 1 {
		t.Fatalf("calls: challenge=%d direct=%d", challenge.calls, direct.calls)
	}
}

func TestMediaRouterErrorsWhenAllClientsBlocked(t *testing.T) {
	one := &fakeMediaDoer{status: http.StatusForbidden, contentType: "text/html", body: "blocked"}
	two := &fakeMediaDoer{status: http.StatusServiceUnavailable, contentType: "text/html", body: "blocked"}
	router := newTestRouter(one, two)
	if _, err := router.Get(context.Background(), "https://c.surrit.com/uuid/playlist.m3u8"); err == nil {
		t.Fatal("expected an error")
	}
	if one.calls != 1 || two.calls != 1 {
		t.Fatalf("calls: one=%d two=%d", one.calls, two.calls)
	}
}

func TestMediaRouterRejectsUnexpectedHost(t *testing.T) {
	client := &fakeMediaDoer{status: http.StatusOK, body: "ok"}
	router := newTestRouter(client)
	if _, err := router.Get(context.Background(), "https://example.com/video.m3u8"); err == nil {
		t.Fatal("expected an error")
	}
	if client.calls != 0 {
		t.Fatalf("client calls = %d", client.calls)
	}
}

func TestAllowedMediaHost(t *testing.T) {
	allowed := []string{"c.surrit.com", "surrit.com", "foo.surrit.com", "surrit.mrstcdn.store", "x.mrstcdn.store"}
	for _, host := range allowed {
		if !allowedMediaHost(host) {
			t.Fatalf("host %q should be allowed", host)
		}
	}
	for _, host := range []string{"example.com", "surrit.com.evil.example", "127.0.0.1"} {
		if allowedMediaHost(host) {
			t.Fatalf("host %q should not be allowed", host)
		}
	}
}

func TestNewMediaRequestHeaders(t *testing.T) {
	req, err := newMediaRequest(context.Background(), "https://c.surrit.com/uuid/playlist.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"Referer":         "https://missav.live/",
		"Origin":          "https://missav.live",
		"Accept":          "*/*",
		"Sec-Fetch-Dest":  "empty",
		"Sec-Fetch-Mode":  "cors",
		"Sec-Fetch-Site":  "cross-site",
		"Sec-Fetch-User":  "?1",
		"Accept-Encoding": "gzip, deflate, br, zstd",
		"sec-ch-ua":       chromeSecCHUA,
	} {
		if got := req.Header.Get(name); got != want {
			t.Fatalf("header %s = %q, want %q", name, got, want)
		}
	}
	if !strings.Contains(req.Header.Get("User-Agent"), "Chrome/154") {
		t.Fatalf("User-Agent = %q", req.Header.Get("User-Agent"))
	}
}

func TestNewMediaRouterRejectsInvalidMode(t *testing.T) {
	if _, err := newMediaRouter("", "sometimes"); err == nil {
		t.Fatal("expected an error")
	}
}

func TestMediaRouterClose(t *testing.T) {
	one := &fakeMediaDoer{}
	two := &fakeMediaDoer{}
	router := newTestRouter(one, two)
	router.Close()
	if one.closed != 1 || two.closed != 1 {
		t.Fatalf("close counts: one=%d two=%d", one.closed, two.closed)
	}
}

func TestMediaProxyOnlyWithoutProxyDoesNotUseDirect(t *testing.T) {
	router, err := newMediaRouter("", "proxy")
	if err != nil {
		t.Fatal(err)
	}
	if len(router.clients) != 0 {
		t.Fatal("proxy-only mode constructed a direct client without a proxy")
	}
	if _, err := router.Get(context.Background(), "https://c.surrit.com/video.m3u8"); err == nil || !strings.Contains(err.Error(), "no proxy is configured") {
		t.Fatalf("Get error = %v", err)
	}
}

func TestFetchMediaResourceTracksFinalPlaylistURL(t *testing.T) {
	client := &fakeMediaDoer{
		finalURL: "https://c.surrit.com/new/master.m3u8",
		body:     "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=120000\nvariant.m3u8\n",
	}
	result, err := fetchMediaResource(context.Background(), newTestRouter(client), "https://c.surrit.com/old/master.m3u8", 4096)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := qualitiesFromPlaylist(result.body, result.url)
	if err != nil || len(variants) != 1 || variants[0].URL != "https://c.surrit.com/new/variant.m3u8" {
		t.Fatalf("variants = %+v, error = %v", variants, err)
	}
}
