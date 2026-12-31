package main

import (
	"net/url"
	"strings"
	"testing"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse URL %q: %v", raw, err)
	}
	return u
}

func TestParseAttributes(t *testing.T) {
	attrs := parseAttributes(`BANDWIDTH=1466057,RESOLUTION=640x360,CODECS="avc1.64001e,mp4a.40.2",CLOSED-CAPTIONS=NONE`)
	if attrs["BANDWIDTH"] != "1466057" {
		t.Fatalf("BANDWIDTH = %q", attrs["BANDWIDTH"])
	}
	if attrs["CODECS"] != "avc1.64001e,mp4a.40.2" {
		t.Fatalf("CODECS = %q", attrs["CODECS"])
	}
	if attrs["CLOSED-CAPTIONS"] != "NONE" {
		t.Fatalf("CLOSED-CAPTIONS = %q", attrs["CLOSED-CAPTIONS"])
	}
}

func TestParseMasterPlaylist(t *testing.T) {
	body := []byte(`#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TOKEN=token
#EXT-X-STREAM-INF:BANDWIDTH=1466057,RESOLUTION=640x360,CODECS="avc1.64001e,mp4a.40.2",CLOSED-CAPTIONS=NONE
360p/video.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=8529678,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2"
1080p/video.m3u8
`)
	base := mustURL(t, "https://c.surrit.com/uuid/playlist.m3u8")
	variants, err := parseMasterPlaylist(body, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(variants) != 2 {
		t.Fatalf("got %d variants, want 2", len(variants))
	}
	if variants[0].Height != 1080 || variants[0].Label != "1080p" {
		t.Fatalf("best variant = %+v", variants[0])
	}
	if variants[0].URL != "https://c.surrit.com/uuid/1080p/video.m3u8" {
		t.Fatalf("resolved URL = %q", variants[0].URL)
	}
	if variants[1].Height != 360 || variants[1].Bandwidth != 1466057 {
		t.Fatalf("other variant = %+v", variants[1])
	}
}

func TestParseMediaPlaylist(t *testing.T) {
	body := []byte(`#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:4
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-TOKEN=token
#EXTINF:4.004,
video0.jpeg
#EXTINF:4.004,
video1.jpeg
#EXT-X-ENDLIST
`)
	base := mustURL(t, "https://c.surrit.com/uuid/360p/video.m3u8")
	playlist, err := parseMediaPlaylist(body, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(playlist.Segments) != 2 {
		t.Fatalf("got %d segments, want 2", len(playlist.Segments))
	}
	if playlist.Segments[0].URL != "https://c.surrit.com/uuid/360p/video0.jpeg" {
		t.Fatalf("segment URL = %q", playlist.Segments[0].URL)
	}
	if playlist.Segments[1].Index != 1 || playlist.Segments[1].Seq != 1 {
		t.Fatalf("segment indices = %+v", playlist.Segments[1])
	}
	if playlist.Duration < 8 {
		t.Fatalf("duration = %v", playlist.Duration)
	}
}

func TestParseMediaPlaylistEncryption(t *testing.T) {
	body := []byte(`#EXTM3U
#EXT-X-KEY:METHOD=AES-128,URI="key.bin",IV=0x00000000000000000000000000000001
#EXTINF:4,
video0.jpeg
#EXT-X-KEY:METHOD=AES-128,URI="key2.bin"
#EXTINF:4,
video1.jpeg
#EXT-X-KEY:METHOD=NONE
#EXTINF:4,
video2.jpeg
`)
	base := mustURL(t, "https://c.surrit.com/uuid/360p/video.m3u8")
	playlist, err := parseMediaPlaylist(body, base)
	if err != nil {
		t.Fatal(err)
	}
	if playlist.Segments[0].Key == nil || playlist.Segments[0].Key.Method != "AES-128" {
		t.Fatalf("first segment key = %+v", playlist.Segments[0].Key)
	}
	if got := playlist.Segments[0].Key.IV[len(playlist.Segments[0].Key.IV)-1]; got != 1 {
		t.Fatalf("first segment IV last byte = %d", got)
	}
	if playlist.Segments[1].Key == nil || playlist.Segments[1].Key.IV != nil {
		t.Fatalf("second segment key = %+v", playlist.Segments[1].Key)
	}
	if playlist.Segments[2].Key != nil {
		t.Fatalf("NONE should clear the key, got %+v", playlist.Segments[2].Key)
	}
}

func TestParseMediaPlaylistRejectsUnsupported(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"not playlist", "<html><body>Just a moment...</body></html>"},
		{"byterange", "#EXTM3U\n#EXT-X-BYTERANGE:100@0\n#EXTINF:4,\nvideo0.jpeg\n"},
		{"fmp4 map", "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\nvideo0.m4s\n"},
		{"sample aes", "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"key\"\n#EXTINF:4,\nvideo0.ts\n"},
		{"missing extinf", "#EXTM3U\nvideo0.ts\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseMediaPlaylist([]byte(tc.body), mustURL(t, "https://c.surrit.com/uuid/video.m3u8")); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestChooseQuality(t *testing.T) {
	qualities := []Quality{
		{Height: 1080, Label: "1080p"},
		{Height: 720, Label: "720p"},
		{Height: 360, Label: "360p"},
	}
	cases := []struct {
		requested string
		want      int
		wantErr   bool
	}{
		{"", 1080, false},
		{"best", 1080, false},
		{"worst", 360, false},
		{"720", 720, false},
		{"720p", 720, false},
		{"720P", 720, false},
		{"2160", 1080, false},
		{"100", 0, true},
		{"nonsense", 0, true},
	}
	for _, tc := range cases {
		t.Run(strings.TrimSpace(tc.requested), func(t *testing.T) {
			got, err := chooseQuality(qualities, tc.requested)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Height != tc.want {
				t.Fatalf("got height %d, want %d", got.Height, tc.want)
			}
		})
	}
}

func TestParseIV(t *testing.T) {
	iv, err := parseIV("0x1")
	if err != nil {
		t.Fatal(err)
	}
	if len(iv) != 16 || iv[15] != 1 {
		t.Fatalf("iv = %x", iv)
	}
	if _, err := parseIV("not-hex"); err == nil {
		t.Fatal("expected invalid IV error")
	}
}

func TestMalformedMediaPlaylistIsRejected(t *testing.T) {
	base, err := url.Parse("https://example.com/playlist.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"wrong header":   "#EXTM3Ubad\n#EXTINF:1,\na.ts\n",
		"NaN":            "#EXTM3U\n#EXTINF:NaN,\na.ts\n",
		"infinity":       "#EXTM3U\n#EXTINF:+Inf,\na.ts\n",
		"total overflow": "#EXTM3U\n#EXTINF:1e308,\na.ts\n#EXTINF:1e308,\nb.ts\n",
		"repeated label": "#EXTM3U\n#EXTINF:1,\n#EXTINF:2,\na.ts\n",
		"dangling label": "#EXTM3U\n#EXTINF:1,\na.ts\n#EXTINF:2,\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseMediaPlaylist([]byte(body), base); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestMalformedMasterPlaylistIsRejected(t *testing.T) {
	base, err := url.Parse("https://example.com/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		"#EXTM3Ubad\n#EXT-X-STREAM-INF:BANDWIDTH=1\na.m3u8\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n#EXT-X-STREAM-INF:BANDWIDTH=2\na.m3u8\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\na.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\n",
	} {
		if _, err := parseMasterPlaylist([]byte(body), base); err == nil || err == errNotMasterPlaylist {
			t.Fatalf("got %v, want a malformed master playlist error", err)
		}
	}
}
