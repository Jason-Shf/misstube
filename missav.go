package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	browserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36"
	missavMirrorHost = "missav.media"
	missavMediaRef   = "https://missav.live/"
	missavMediaOrig  = "https://missav.live"
)

var missavHosts = map[string]struct{}{
	"missav.ai":     {},
	"missav.ws":     {},
	"missav.live":   {},
	"missav.media":  {},
	"missav.com":    {},
	"missav.fans":   {},
	"missav123.com": {},
}

var (
	validMissavID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	metaTagRe     = regexp.MustCompile(`(?is)<meta\b[^>]*>`)
	attrRe        = regexp.MustCompile(`(?is)([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
	h1Re          = regexp.MustCompile(`(?is)<h1[^>]*>(.*?)</h1>`)
	titleTagRe    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	packedM3U8Re  = regexp.MustCompile(`(?s)['"]m3u8(.*?)video`)
	directM3U8Re  = regexp.MustCompile(`https?://[^\s"'<>]+\.m3u8(?:\?[^\s"'<>]*)?`)
	surritUUIDRe  = regexp.MustCompile(`https?:[\\/]+surrit\.com[\\/]+([a-f0-9-]+)[\\/]+`)
	tagStripRe    = regexp.MustCompile(`(?s)<[^>]+>`)
	challengeText = []string{
		"Just a moment...",
		"Performing security verification",
		"cf-chl-",
	}
)

type MediaInfo struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	PageURL   string    `json:"page_url"`
	Duration  float64   `json:"duration,omitempty"`
	Qualities []Quality `json:"qualities"`
}

type pageMetadata struct {
	Title    string
	Duration float64
}

func parseMissavInput(raw string) (id string, originalURL string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("missing URL")
	}
	if !strings.Contains(raw, "://") {
		if validMissavID.MatchString(raw) {
			return raw, canonicalMissavURL(raw), nil
		}
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", errors.New("invalid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", errors.New("only http/https URLs are supported")
	}
	host := normalizeHost(u.Hostname())
	if _, ok := missavHosts[host]; !ok {
		return "", "", fmt.Errorf("unsupported site %q", u.Hostname())
	}
	pathParts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(pathParts) == 0 {
		return "", "", errors.New("video ID missing from URL")
	}
	id = strings.TrimSpace(pathParts[len(pathParts)-1])
	if !validMissavID.MatchString(id) {
		return "", "", errors.New("video ID missing from URL")
	}
	u.Fragment = ""
	u.RawQuery = ""
	return id, u.String(), nil
}

func normalizeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimPrefix(host, "www.")
	host = strings.TrimSuffix(host, ".")
	return host
}

func canonicalMissavURL(id string) string {
	return fmt.Sprintf("https://%s/en/%s", missavMirrorHost, id)
}

func pageRequestHeaders(pageURL, cookie string) http.Header {
	h := make(http.Header)
	h.Set("sec-ch-ua", chromeSecCHUA)
	h.Set("sec-ch-ua-mobile", "?0")
	h.Set("sec-ch-ua-platform", `"Windows"`)
	h.Set("Upgrade-Insecure-Requests", "1")
	h.Set("User-Agent", browserUserAgent)
	h.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
	h.Set("Accept-Language", "en-US,en;q=0.9")
	h.Set("Sec-Fetch-Site", "none")
	h.Set("Sec-Fetch-Mode", "navigate")
	h.Set("Sec-Fetch-User", "?1")
	h.Set("Sec-Fetch-Dest", "document")
	if origin := originOf(pageURL); origin != "" {
		h.Set("Referer", origin+"/")
	}
	if cookie != "" {
		cookie = strings.ReplaceAll(cookie, "\r", "")
		cookie = strings.ReplaceAll(cookie, "\n", "")
		if cookie != "" {
			h.Set("Cookie", cookie)
		}
	}
	return h
}

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// Extract resolves a MissAV URL into metadata and selectable HLS qualities.
// It tries the un-challenged mirror first, then the original URL as fallback.
func Extract(ctx context.Context, client *http.Client, media *mediaRouter, rawURL, cookie string) (*MediaInfo, error) {
	id, originalURL, err := parseMissavInput(rawURL)
	if err != nil {
		return nil, err
	}
	if media == nil {
		return nil, errors.New("media client is not configured")
	}
	canonical := canonicalMissavURL(id)

	candidates := []string{canonical}
	if originalURL != "" && originalURL != canonical {
		candidates = append(candidates, originalURL)
	}

	var failures []string
	for _, candidate := range candidates {
		reqCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		status, body, fetchErr := fetchBytes(reqCtx, client, candidate, pageRequestHeaders(candidate, cookie), 8<<20)
		cancel()
		if fetchErr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", candidate, fetchErr))
			continue
		}
		page := string(body)
		if status != http.StatusOK {
			failures = append(failures, fmt.Sprintf("%s: HTTP %d", candidate, status))
			continue
		}
		if hasChallenge(page) {
			failures = append(failures, fmt.Sprintf("%s: Cloudflare challenge", candidate))
			continue
		}

		m3u8URL := extractM3U8URL(page)
		if m3u8URL == "" {
			failures = append(failures, fmt.Sprintf("%s: no HLS URL found", candidate))
			continue
		}

		masterCtx, masterCancel := context.WithTimeout(ctx, 30*time.Second)
		master, masterErr := fetchMediaResource(masterCtx, media, m3u8URL, 4<<20)
		masterCancel()
		if masterErr != nil {
			failures = append(failures, fmt.Sprintf("%s: HLS playlist: %v", candidate, masterErr))
			continue
		}
		if master.status != http.StatusOK {
			failures = append(failures, fmt.Sprintf("%s: HLS playlist HTTP %d", candidate, master.status))
			continue
		}
		if hasChallenge(string(master.body)) {
			failures = append(failures, fmt.Sprintf("%s: HLS playlist returned a Cloudflare challenge", candidate))
			continue
		}

		qualities, qualityErr := qualitiesFromPlaylist(master.body, master.url)
		if qualityErr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", candidate, qualityErr))
			continue
		}

		meta := parsePageMetadata(page)
		title := strings.TrimSpace(meta.Title)
		if title == "" {
			title = id
		}
		return &MediaInfo{
			ID:        id,
			Title:     title,
			PageURL:   candidate,
			Duration:  meta.Duration,
			Qualities: qualities,
		}, nil
	}

	if len(failures) == 0 {
		return nil, errors.New("unable to resolve MissAV URL")
	}
	return nil, fmt.Errorf("unable to resolve MissAV URL: %s", strings.Join(failures, "; "))
}

func qualitiesFromPlaylist(body []byte, playlistURL string) ([]Quality, error) {
	base, err := url.Parse(playlistURL)
	if err != nil {
		return nil, errors.New("invalid HLS playlist URL")
	}
	variants, err := parseMasterPlaylist(body, base)
	if err == nil {
		return dedupeQualities(variants), nil
	}
	if !errors.Is(err, errNotMasterPlaylist) {
		return nil, err
	}
	// Some videos expose a single media playlist directly. Keep this fallback
	// so such links still work; the user gets a single default quality.
	_, mediaErr := parseMediaPlaylist(body, base)
	if mediaErr != nil {
		return nil, mediaErr
	}
	return []Quality{{Label: "default", URL: playlistURL}}, nil
}

func dedupeQualities(qs []Quality) []Quality {
	sortQualities(qs)
	seen := make(map[string]bool, len(qs))
	out := make([]Quality, 0, len(qs))
	for _, q := range qs {
		key := "h:" + strconv.Itoa(q.Height)
		if q.Height == 0 {
			key = "l:" + q.Label
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, q)
	}
	return out
}

func hasChallenge(page string) bool {
	for _, marker := range challengeText {
		if strings.Contains(page, marker) {
			return true
		}
	}
	return false
}

func parsePageMetadata(page string) pageMetadata {
	metas := parseMetaTags(page)
	title := strings.TrimSpace(metas["og:title"])
	if title == "" {
		title = strings.TrimSpace(metas["twitter:title"])
	}
	if title == "" {
		if m := h1Re.FindStringSubmatch(page); len(m) == 2 {
			title = cleanText(m[1])
		}
	}
	if title == "" {
		if m := titleTagRe.FindStringSubmatch(page); len(m) == 2 {
			title = cleanText(m[1])
		}
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(metas["og:video:duration"]), 64)
	if err != nil || duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		duration = 0
	}
	return pageMetadata{Title: title, Duration: duration}
}

func parseMetaTags(page string) map[string]string {
	out := make(map[string]string)
	for _, tag := range metaTagRe.FindAllString(page, -1) {
		attrs := make(map[string]string)
		for _, m := range attrRe.FindAllStringSubmatch(tag, -1) {
			if len(m) != 5 {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(m[1]))
			value := m[2]
			if value == "" {
				value = m[3]
			}
			if value == "" {
				value = m[4]
			}
			attrs[key] = html.UnescapeString(value)
		}
		key := attrs["property"]
		if key == "" {
			key = attrs["name"]
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value := strings.TrimSpace(attrs["content"])
		if key == "" || value == "" {
			continue
		}
		if _, exists := out[key]; !exists {
			out[key] = value
		}
	}
	return out
}

func cleanText(s string) string {
	s = tagStripRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

func extractM3U8URL(page string) string {
	if m := packedM3U8Re.FindStringSubmatch(page); len(m) == 2 {
		parts := strings.Split(m[1], "|")
		for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
			parts[i], parts[j] = parts[j], parts[i]
		}
		if len(parts) >= 9 {
			candidate := fmt.Sprintf("%s://%s.%s/%s-%s-%s-%s-%s/playlist.m3u8",
				parts[1], parts[2], parts[3],
				parts[4], parts[5], parts[6], parts[7], parts[8])
			if canonical := canonicalizeStreamURL(candidate); canonical != "" {
				return canonical
			}
		}
	}

	direct := directM3U8Re.FindString(html.UnescapeString(strings.ReplaceAll(page, `\/`, "/")))
	if direct != "" {
		if canonical := canonicalizeStreamURL(direct); canonical != "" {
			return canonical
		}
	}

	if m := surritUUIDRe.FindStringSubmatch(page); len(m) == 2 {
		return "https://c.surrit.com/" + m[1] + "/playlist.m3u8"
	}
	return ""
}

func canonicalizeStreamURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	host := normalizeHost(u.Hostname())
	if strings.Contains(host, "surrit") && host != "c.surrit.com" {
		u.Host = "c.surrit.com"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	return u.String()
}

func fetchBytes(ctx context.Context, client *http.Client, rawURL string, headers http.Header, limit int64) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, values := range headers {
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if int64(len(body)) > limit {
		return resp.StatusCode, nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return resp.StatusCode, body, nil
}
