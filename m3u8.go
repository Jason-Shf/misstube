package main

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

var errNotMasterPlaylist = errors.New("not an HLS master playlist")

// Quality is one selectable HLS variant. URL is internal and is never returned
// by the JSON API.
type Quality struct {
	Height    int    `json:"height"`
	Width     int    `json:"width,omitempty"`
	Bandwidth int64  `json:"bandwidth,omitempty"`
	Label     string `json:"label"`
	URL       string `json:"-"`
}

type hlsKey struct {
	Method string
	URI    string
	IV     []byte
}

type hlsSegment struct {
	Index    int
	Seq      int64
	Duration float64
	URL      string
	Key      *hlsKey
}

type mediaPlaylist struct {
	Segments []hlsSegment
	Duration float64
}

func hasHLSHeader(content string) bool {
	first, _, _ := strings.Cut(strings.TrimSpace(content), "\n")
	return strings.TrimSpace(first) == "#EXTM3U"
}

func parseMasterPlaylist(body []byte, base *url.URL) ([]Quality, error) {
	content := strings.TrimPrefix(string(body), "\ufeff")
	if !hasHLSHeader(content) {
		return nil, errors.New("response is not an HLS playlist")
	}

	var variants []Quality
	var attrs map[string]string
	haveAttrs := false

	scanner := bufio.NewScanner(strings.NewReader(content))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			if haveAttrs {
				return nil, errors.New("EXT-X-STREAM-INF is missing its variant URI")
			}
			attrs = parseAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			haveAttrs = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if !haveAttrs {
			continue
		}

		ref, err := resolveRef(base, line)
		if err != nil {
			return nil, fmt.Errorf("invalid variant URL: %w", err)
		}
		width, height := parseResolution(attrs["RESOLUTION"])
		bandwidth := parseInt64(attrs["BANDWIDTH"])
		if bandwidth == 0 {
			bandwidth = parseInt64(attrs["AVERAGE-BANDWIDTH"])
		}
		if height == 0 {
			height = inferHeightFromPath(line)
		}
		label := ""
		switch {
		case height > 0:
			label = fmt.Sprintf("%dp", height)
		case bandwidth > 0:
			label = fmt.Sprintf("%.1f Mbps", float64(bandwidth)/1e6)
		default:
			label = fmt.Sprintf("stream %d", len(variants)+1)
		}
		variants = append(variants, Quality{
			Height:    height,
			Width:     width,
			Bandwidth: bandwidth,
			Label:     label,
			URL:       ref,
		})
		attrs = nil
		haveAttrs = false
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if haveAttrs {
		return nil, errors.New("EXT-X-STREAM-INF is missing its variant URI")
	}
	if len(variants) == 0 {
		return nil, errNotMasterPlaylist
	}
	sortQualities(variants)
	return variants, nil
}

func sortQualities(qs []Quality) {
	sort.SliceStable(qs, func(i, j int) bool {
		if qs[i].Height != qs[j].Height {
			return qs[i].Height > qs[j].Height
		}
		return qs[i].Bandwidth > qs[j].Bandwidth
	})
}

func chooseQuality(qs []Quality, requested string) (Quality, error) {
	if len(qs) == 0 {
		return Quality{}, errors.New("no qualities available")
	}
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "" || requested == "best" {
		return qs[0], nil
	}
	if requested == "worst" {
		return qs[len(qs)-1], nil
	}
	targetText := strings.TrimSuffix(requested, "p")
	target, err := strconv.Atoi(targetText)
	if err != nil {
		return Quality{}, fmt.Errorf("invalid quality %q", requested)
	}
	sorted := append([]Quality(nil), qs...)
	sortQualities(sorted)
	for _, q := range sorted {
		if q.Height == target {
			return q, nil
		}
	}
	for _, q := range sorted {
		if q.Height > 0 && q.Height < target {
			return q, nil
		}
	}
	return Quality{}, fmt.Errorf("quality %dp is not available", target)
}

func parseMediaPlaylist(body []byte, base *url.URL) (*mediaPlaylist, error) {
	content := strings.TrimPrefix(string(body), "\ufeff")
	if !hasHLSHeader(content) {
		return nil, errors.New("response is not an HLS playlist")
	}

	result := &mediaPlaylist{}
	var (
		mediaSeq       int64
		currentKey     *hlsKey
		pendingDur     float64
		havePendingDur bool
	)

	scanner := bufio.NewScanner(strings.NewReader(content))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			switch {
			case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
				n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")), 10, 64)
				if err != nil || n < 0 {
					return nil, errors.New("invalid EXT-X-MEDIA-SEQUENCE")
				}
				mediaSeq = n
			case strings.HasPrefix(line, "#EXT-X-KEY:"):
				attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-KEY:"))
				method := strings.ToUpper(strings.TrimSpace(attrs["METHOD"]))
				if format := strings.TrimSpace(attrs["KEYFORMAT"]); format != "" && !strings.EqualFold(format, "identity") {
					return nil, fmt.Errorf("unsupported encrypted key format %q", format)
				}
				switch method {
				case "", "NONE":
					currentKey = nil
				case "AES-128":
					keyURI, err := resolveRef(base, attrs["URI"])
					if err != nil || keyURI == "" {
						return nil, errors.New("AES-128 key is missing a valid URI")
					}
					var iv []byte
					if rawIV := strings.TrimSpace(attrs["IV"]); rawIV != "" {
						iv, err = parseIV(rawIV)
						if err != nil {
							return nil, err
						}
					}
					currentKey = &hlsKey{Method: "AES-128", URI: keyURI, IV: iv}
				default:
					return nil, fmt.Errorf("unsupported HLS encryption method %q", method)
				}
			case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
				return nil, errors.New("byte-range HLS segments are not supported")
			case strings.HasPrefix(line, "#EXT-X-MAP:"):
				return nil, errors.New("fMP4 HLS playlists (EXT-X-MAP) are not supported")
			case strings.HasPrefix(line, "#EXTINF:"):
				if havePendingDur {
					return nil, errors.New("EXTINF is missing its segment URI")
				}
				value := strings.TrimPrefix(line, "#EXTINF:")
				if comma := strings.IndexByte(value, ','); comma >= 0 {
					value = value[:comma]
				}
				dur, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || dur < 0 || math.IsNaN(dur) || math.IsInf(dur, 0) {
					return nil, errors.New("invalid EXTINF duration")
				}
				pendingDur = dur
				havePendingDur = true
			}
			continue
		}

		if !havePendingDur {
			return nil, errors.New("segment is missing EXTINF")
		}
		ref, err := resolveRef(base, line)
		if err != nil {
			return nil, fmt.Errorf("invalid segment URL: %w", err)
		}
		result.Segments = append(result.Segments, hlsSegment{
			Index:    len(result.Segments),
			Seq:      mediaSeq + int64(len(result.Segments)),
			Duration: pendingDur,
			URL:      ref,
			Key:      currentKey,
		})
		result.Duration += pendingDur
		if math.IsInf(result.Duration, 0) {
			return nil, errors.New("HLS playlist duration is too large")
		}
		pendingDur = 0
		havePendingDur = false
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if havePendingDur {
		return nil, errors.New("EXTINF is missing its segment URI")
	}
	if len(result.Segments) == 0 {
		return nil, errors.New("HLS playlist contains no segments")
	}
	return result, nil
}

func parseAttributes(s string) map[string]string {
	out := make(map[string]string)
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == ',') {
			i++
		}
		if i >= len(s) {
			break
		}
		keyStart := i
		for i < len(s) && s[i] != '=' && s[i] != ',' {
			i++
		}
		if i >= len(s) || s[i] != '=' {
			break
		}
		key := strings.TrimSpace(s[keyStart:i])
		i++
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		var value string
		if i < len(s) && s[i] == '"' {
			i++
			var b strings.Builder
			for i < len(s) {
				c := s[i]
				if c == '\\' && i+1 < len(s) {
					b.WriteByte(s[i+1])
					i += 2
					continue
				}
				if c == '"' {
					i++
					break
				}
				b.WriteByte(c)
				i++
			}
			value = b.String()
		} else {
			valueStart := i
			for i < len(s) && s[i] != ',' {
				i++
			}
			value = strings.TrimSpace(s[valueStart:i])
		}
		if key != "" {
			out[key] = value
		}
		for i < len(s) && s[i] != ',' {
			i++
		}
		if i < len(s) {
			i++
		}
	}
	return out
}

func resolveRef(base *url.URL, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("empty URI")
	}
	rel, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	var resolved *url.URL
	if base != nil {
		resolved = base.ResolveReference(rel)
	} else {
		resolved = rel
	}
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return "", fmt.Errorf("unsupported URI scheme %q", resolved.Scheme)
	}
	if resolved.Host == "" {
		return "", errors.New("URI is missing a host")
	}
	return resolved.String(), nil
}

func parseResolution(value string) (width, height int) {
	parts := strings.SplitN(strings.ToLower(strings.TrimSpace(value)), "x", 2)
	if len(parts) != 2 {
		return 0, 0
	}
	width, _ = strconv.Atoi(strings.TrimSpace(parts[0]))
	height, _ = strconv.Atoi(strings.TrimSpace(parts[1]))
	if width < 0 || height < 0 {
		return 0, 0
	}
	return width, height
}

func inferHeightFromPath(ref string) int {
	for _, part := range strings.Split(ref, "/") {
		lower := strings.ToLower(strings.TrimSpace(part))
		if strings.HasSuffix(lower, "p") {
			if n, err := strconv.Atoi(strings.TrimSuffix(lower, "p")); err == nil && n >= 144 && n <= 4320 {
				return n
			}
		}
	}
	return 0
}

func parseInt64(value string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	return n
}

func parseIV(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "0x"), "0X")
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "0X"), "0x")
	if len(raw) == 0 || len(raw) > 32 {
		return nil, errors.New("invalid HLS IV")
	}
	if len(raw)%2 != 0 {
		raw = "0" + raw
	}
	iv, err := hex.DecodeString(raw)
	if err != nil {
		return nil, errors.New("invalid HLS IV")
	}
	if len(iv) > 16 {
		return nil, errors.New("invalid HLS IV")
	}
	padded := make([]byte, 16)
	copy(padded[16-len(iv):], iv)
	return padded, nil
}
