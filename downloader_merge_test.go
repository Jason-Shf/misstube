package main

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestWriteConcatList(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "000000.ts")
	p2 := filepath.Join(dir, "it's 001.ts")
	list := filepath.Join(dir, "segments.ffconcat")
	if err := writeConcatList([]string{p1, p2}, list); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(list)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if !strings.HasPrefix(content, "ffconcat version 1.0\n") {
		t.Fatalf("missing ffconcat header: %q", content)
	}
	if !strings.Contains(content, "file '"+p1+"'\n") {
		t.Fatalf("missing first entry: %q", content)
	}
	if !strings.Contains(content, `it'\''s 001.ts`) {
		t.Fatalf("single quote not escaped: %q", content)
	}
}

func TestProgressPercent(t *testing.T) {
	for _, duration := range []float64{0, math.NaN(), math.Inf(1)} {
		if _, ok := progressPercent(1_000_000, duration); ok {
			t.Fatalf("invalid duration %v should not report progress", duration)
		}
	}
	pct, ok := progressPercent(2_500_000, 10)
	if !ok || pct < 24.9 || pct > 25.1 {
		t.Fatalf("progress = %v, ok=%v, want 25", pct, ok)
	}
	pct, ok = progressPercent(20_000_000, 10)
	if !ok || pct >= 100 {
		t.Fatalf("progress should be capped below 100 until end, got %v", pct)
	}
}

func TestRemuxSegmentsWithConcatDemuxer(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	pattern := filepath.Join(dir, "seg%03d.ts")
	gen := exec.Command(ffmpeg,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-g", "10", "-keyint_min", "10", "-sc_threshold", "0", "-bf", "0",
		"-c:a", "aac",
		"-f", "segment", "-segment_time", "1", "-segment_format", "mpegts", pattern,
	)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("cannot generate test TS segments: %v: %s", err, out)
	}
	matches, err := filepath.Glob(filepath.Join(dir, "seg*.ts"))
	if err != nil || len(matches) < 2 {
		t.Fatalf("expected at least 2 generated segments, got %v (err=%v)", matches, err)
	}
	list := filepath.Join(dir, "segments.ffconcat")
	if err := writeConcatList(matches, list); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "merged.mp4")
	var maxPct float64
	err = remuxMP4(context.Background(), ffmpeg,
		[]string{"-f", "concat", "-safe", "0", "-i", list},
		output, 3.0,
		func(pct float64) {
			if pct > maxPct {
				maxPct = pct
			}
		},
	)
	if err != nil {
		t.Fatalf("remux failed: %v", err)
	}
	info, err := os.Stat(output)
	if err != nil || info.Size() == 0 {
		t.Fatalf("output missing or empty: %v", err)
	}
	if maxPct < 1 {
		t.Fatalf("expected merge progress updates, max percent = %v", maxPct)
	}
}

type mergeFixtureMedia func(*fhttp.Request) (*fhttp.Response, error)

func (f mergeFixtureMedia) Do(req *fhttp.Request) (*fhttp.Response, error) { return f(req) }
func (mergeFixtureMedia) Close()                                           {}

func TestDownloadHLSReportsOrderedProgressAndPartialDuration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell script")
	}
	dir := t.TempDir()
	ffmpeg := filepath.Join(dir, "ffmpeg-fixture")
	script := "#!/bin/sh\nfor output do :; done\nprintf 'merged' > \"$output\" || exit 1\nprintf 'out_time_us=2000000\\nprogress=end\\n'\n"
	if err := os.WriteFile(ffmpeg, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	firstProgress := make(chan struct{})
	secondProgress := make(chan struct{})
	fixture := mergeFixtureMedia(func(req *fhttp.Request) (*fhttp.Response, error) {
		var body string
		switch req.URL.Path {
		case "/playlist.m3u8":
			body = "#EXTM3U\n#EXTINF:2,\nfirst.ts\n#EXTINF:2,\nsecond.ts\n#EXTINF:100,\nskipped.ts\n#EXT-X-ENDLIST\n"
		case "/first.ts":
			body = "a"
		case "/second.ts":
			select {
			case <-firstProgress:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			body = "bb"
		default:
			return nil, fmt.Errorf("unexpected request for %q", req.URL.Path)
		}
		return &fhttp.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
	})
	type update struct {
		done  int
		bytes int64
	}
	var mu sync.Mutex
	var updates []update
	var mergeUpdates []float64
	var signalSecond sync.Once
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, partial, err := downloadHLS(ctx, newTestRouter(fixture), Quality{URL: "https://c.surrit.com/playlist.m3u8"}, filepath.Join(dir, "work"), 2, 2, ffmpeg,
		func(done, total int, bytes int64) {
			if done == 1 {
				close(firstProgress)
				// A serialized callback cannot report the second segment until this callback returns.
				select {
				case <-secondProgress:
					t.Error("second progress callback overlapped first")
				case <-time.After(250 * time.Millisecond):
				}
			}
			mu.Lock()
			updates = append(updates, update{done, bytes})
			mu.Unlock()
			if done == 2 {
				signalSecond.Do(func() { close(secondProgress) })
			}
		}, nil, func(pct float64) { mergeUpdates = append(mergeUpdates, pct) })
	if err != nil || !partial {
		t.Fatalf("download: partial = %v, err = %v", partial, err)
	}
	for i := 1; i < len(updates); i++ {
		if updates[i].done < updates[i-1].done || updates[i].bytes < updates[i-1].bytes {
			t.Errorf("progress regressed: %v", updates)
			break
		}
	}
	if final := updates[len(updates)-1]; final != (update{2, 3}) {
		t.Errorf("final download progress = %v", final)
	}
	if len(mergeUpdates) != 2 || mergeUpdates[0] != 50 || mergeUpdates[1] != 100 {
		t.Errorf("partial merge progress = %v, want [50 100]", mergeUpdates)
	}
}

func TestRunFfmpegStopsOnOversizedProgress(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("POSIX shell unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = runFfmpeg(ctx, shell, []string{"-c", "printf '%02097152d\\n' 0"}, 1, func(float64) {})
	if err == nil || !strings.Contains(err.Error(), "read ffmpeg progress") || ctx.Err() != nil {
		t.Fatalf("expected a prompt progress read error, got %v (context: %v)", err, ctx.Err())
	}
}
