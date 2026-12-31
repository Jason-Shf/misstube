package main

import (
	"strings"
	"testing"
)

func TestParseMissavInput(t *testing.T) {
	t.Run("standard URL", func(t *testing.T) {
		id, original, err := parseMissavInput("https://missav.ai/en/tchb-082")
		if err != nil {
			t.Fatal(err)
		}
		if id != "tchb-082" {
			t.Fatalf("id = %q", id)
		}
		if original != "https://missav.ai/en/tchb-082" {
			t.Fatalf("original = %q", original)
		}
	})

	t.Run("bare ID", func(t *testing.T) {
		id, original, err := parseMissavInput("tchb-082")
		if err != nil {
			t.Fatal(err)
		}
		if id != "tchb-082" || original != "https://missav.media/en/tchb-082" {
			t.Fatalf("id=%q original=%q", id, original)
		}
	})

	t.Run("query and fragment are dropped", func(t *testing.T) {
		id, original, err := parseMissavInput("https://missav.media/en/tchb-082?x=1#top")
		if err != nil {
			t.Fatal(err)
		}
		if id != "tchb-082" || original != "https://missav.media/en/tchb-082" {
			t.Fatalf("id=%q original=%q", id, original)
		}
	})

	for _, raw := range []string{"", "https://example.com/en/tchb-082", "https://missav.ai/"} {
		if _, _, err := parseMissavInput(raw); err == nil {
			t.Fatalf("expected error for %q", raw)
		}
	}
}

func TestExtractM3U8URL(t *testing.T) {
	const snippet = `var dummy = 'm3u8|0469e7e38d84|9343|488f|4161|88c7e9f6|mrstcdn.store|surrit|https|video|1080p|source1280';`
	got := extractM3U8URL(snippet)
	want := "https://c.surrit.com/88c7e9f6-4161-488f-9343-0469e7e38d84/playlist.m3u8"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	directPage := `<script>const src = "https:\/\/surrit.mrstcdn.store\/abcdef01-2345-6789-abcd-ef0123456789\/playlist.m3u8";</script>`
	got = extractM3U8URL(directPage)
	want = "https://c.surrit.com/abcdef01-2345-6789-abcd-ef0123456789/playlist.m3u8"
	if got != want {
		t.Fatalf("direct got %q, want %q", got, want)
	}

	escaped := `<script>var url = "https:\/\/surrit.com\/abcdef01-2345-6789-abcd-ef0123456789\/x.jpg";</script>`
	got = extractM3U8URL(escaped)
	if got != "https://c.surrit.com/abcdef01-2345-6789-abcd-ef0123456789/playlist.m3u8" {
		t.Fatalf("escaped got %q", got)
	}

	if got := extractM3U8URL("<html>nothing here</html>"); got != "" {
		t.Fatalf("expected no URL, got %q", got)
	}
}

func TestParsePageMetadata(t *testing.T) {
	page := `<html><head>
<meta content="TCHB-082 A Certain Man&#039;s Secret Records" property="og:title">
<meta content="12914" property="og:video:duration">
<meta name="twitter:title" content="Twitter title">
</head><body><h1>ignored</h1></body></html>`
	meta := parsePageMetadata(page)
	if meta.Title != "TCHB-082 A Certain Man's Secret Records" {
		t.Fatalf("title = %q", meta.Title)
	}
	if meta.Duration != 12914 {
		t.Fatalf("duration = %v", meta.Duration)
	}

	fallback := `<html><body><h1>  <span>Fallback</span> title  </h1></body></html>`
	meta = parsePageMetadata(fallback)
	if meta.Title != "Fallback title" {
		t.Fatalf("fallback title = %q", meta.Title)
	}
}

func TestDedupeQualities(t *testing.T) {
	qs := dedupeQualities([]Quality{
		{Height: 720, Label: "720p", Bandwidth: 1000},
		{Height: 1080, Label: "1080p", Bandwidth: 2000},
		{Height: 720, Label: "720p", Bandwidth: 3000},
	})
	if len(qs) != 2 {
		t.Fatalf("got %d qualities, want 2: %+v", len(qs), qs)
	}
	if qs[0].Height != 1080 {
		t.Fatalf("sorted first = %+v", qs[0])
	}
	if qs[1].Height != 720 || qs[1].Bandwidth != 3000 {
		t.Fatalf("deduped second = %+v", qs[1])
	}
}

func TestHasChallenge(t *testing.T) {
	if !hasChallenge("<title>Just a moment...</title>") {
		t.Fatal("expected challenge detection")
	}
	if hasChallenge("<title>normal video</title>") {
		t.Fatal("unexpected challenge detection")
	}
	if got := normalizeHost("WWW.MissAV.AI."); got != "missav.ai" {
		t.Fatalf("normalizeHost = %q", got)
	}
	if !strings.HasPrefix(canonicalMissavURL("abc-123"), "https://missav.media/en/") {
		t.Fatalf("canonical URL = %q", canonicalMissavURL("abc-123"))
	}
}

func TestParsePageMetadataRejectsInvalidDuration(t *testing.T) {
	for _, value := range []string{"NaN", "+Inf", "1e999", "-1", "bad"} {
		meta := parsePageMetadata(`<meta property="og:video:duration" content="` + value + `">`)
		if meta.Duration != 0 {
			t.Fatalf("duration from %q = %v, want 0", value, meta.Duration)
		}
	}
}

func TestQualitiesFromPlaylistReportsMediaError(t *testing.T) {
	_, err := qualitiesFromPlaylist([]byte("#EXTM3U\nsegment.ts\n"), "https://example.com/playlist.m3u8")
	if err == nil || err.Error() != "segment is missing EXTINF" {
		t.Fatalf("unexpected error: %v", err)
	}
}
