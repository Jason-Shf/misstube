package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	segmentAttempts         = 5
	segmentRequestTimeout   = 5 * time.Minute
	encryptedSegmentMaxSize = 256 << 20
)

type progressFunc func(done, total int, bytes int64)
type stageFunc func(stage string)

// downloadHLS downloads every missing segment of a media playlist, concatenates
// the MPEG-TS segments, and remuxes the result to MP4 with ffmpeg.
//
// The returned mergedPath is inside tempDir. The caller owns moving it into the
// final download directory and cleaning up tempDir.
func downloadHLS(
	ctx context.Context,
	media *mediaRouter,
	quality Quality,
	tempDir string,
	concurrency, maxSegments int,
	ffmpegPath string,
	onProgress progressFunc,
	onStage stageFunc,
	onMergeProgress func(float64),
) (mergedPath string, partial bool, err error) {
	if onProgress == nil {
		onProgress = func(int, int, int64) {}
	}
	if onStage == nil {
		onStage = func(string) {}
	}
	if onMergeProgress == nil {
		onMergeProgress = func(float64) {}
	}

	playlistCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	resource, fetchErr := fetchMediaResource(playlistCtx, media, quality.URL, 8<<20)
	cancel()
	if fetchErr != nil {
		return "", false, fmt.Errorf("fetch media playlist: %w", fetchErr)
	}
	if resource.status != http.StatusOK {
		return "", false, fmt.Errorf("fetch media playlist: HTTP %d", resource.status)
	}
	base, err := url.Parse(resource.url)
	if err != nil {
		return "", false, err
	}
	playlist, err := parseMediaPlaylist(resource.body, base)
	if err != nil {
		return "", false, err
	}

	if maxSegments > 0 && len(playlist.Segments) > maxSegments {
		playlist.Segments = playlist.Segments[:maxSegments]
		playlist.Duration = 0
		for _, segment := range playlist.Segments {
			playlist.Duration += segment.Duration
		}
		partial = true
	}

	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return "", false, fmt.Errorf("create temp directory: %w", err)
	}

	segPaths := make([]string, len(playlist.Segments))
	for i, seg := range playlist.Segments {
		segPaths[i] = filepath.Join(tempDir, fmt.Sprintf("%06d.ts", seg.Index))
	}

	var initialDone, initialBytes int64
	missing := make([]hlsSegment, 0, len(playlist.Segments))
	for i, seg := range playlist.Segments {
		info, statErr := os.Stat(segPaths[i])
		if statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
			initialDone++
			initialBytes += info.Size()
			continue
		}
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return "", false, fmt.Errorf("stat segment: %w", statErr)
		}
		missing = append(missing, seg)
	}
	total := len(playlist.Segments)
	onProgress(int(initialDone), total, initialBytes)
	onStage("downloading")

	done, bytesDone := int(initialDone), initialBytes
	var progressMu sync.Mutex

	if len(missing) > 0 {
		workers := concurrency
		if workers > len(missing) {
			workers = len(missing)
		}
		if workers < 1 {
			workers = 1
		}

		workCtx, workCancel := context.WithCancel(ctx)
		defer workCancel()
		jobs := make(chan hlsSegment)
		var wg sync.WaitGroup
		var errOnce sync.Once
		var firstErr error

		keys := &keyCache{media: media, keys: make(map[string][]byte)}
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for seg := range jobs {
					size, err := downloadSegment(workCtx, media, seg, segPaths[seg.Index], keys)
					if err != nil {
						errOnce.Do(func() {
							firstErr = err
							workCancel()
						})
						continue
					}
					// Publish both counters as one ordered progress update.
					progressMu.Lock()
					done++
					bytesDone += size
					onProgress(done, total, bytesDone)
					progressMu.Unlock()
				}
			}()
		}

		go func() {
			defer close(jobs)
			for _, seg := range missing {
				select {
				case jobs <- seg:
				case <-workCtx.Done():
					return
				}
			}
		}()
		wg.Wait()
		workCancel()
		if firstErr != nil {
			if ctx.Err() != nil {
				return "", partial, ctx.Err()
			}
			return "", partial, firstErr
		}
	}

	if err := ctx.Err(); err != nil {
		return "", partial, err
	}

	onProgress(total, total, bytesDone)
	onStage("merging")

	mergeStart := time.Now()
	listPath := filepath.Join(tempDir, "segments.ffconcat")
	if err := writeConcatList(segPaths, listPath); err != nil {
		return "", partial, err
	}
	mergedPath = filepath.Join(tempDir, "merged.mp4")
	usedFallback := false
	if err := remuxMP4(ctx, ffmpegPath, []string{"-f", "concat", "-safe", "0", "-i", listPath}, mergedPath, playlist.Duration, onMergeProgress); err != nil {
		if ctx.Err() != nil {
			return "", partial, ctx.Err()
		}
		slog.Warn("concat demuxer remux failed, falling back to byte concatenation", "error", err)
		usedFallback = true
		combinedPath := filepath.Join(tempDir, "combined.ts")
		if err := concatenateSegments(segPaths, combinedPath); err != nil {
			return "", partial, err
		}
		if err := remuxMP4(ctx, ffmpegPath, []string{"-i", combinedPath}, mergedPath, playlist.Duration, onMergeProgress); err != nil {
			return "", partial, err
		}
		_ = os.Remove(combinedPath)
	}
	_ = os.Remove(listPath)
	slog.Info("merge completed",
		"segments", len(segPaths),
		"bytes", bytesDone,
		"fallback", usedFallback,
		"duration", time.Since(mergeStart).Round(time.Millisecond),
	)
	return mergedPath, partial, nil
}

func concatenateSegments(paths []string, destination string) error {
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("create combined stream: %w", err)
	}
	defer out.Close()

	buf := make([]byte, 1024*1024)
	for i, path := range paths {
		in, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open segment %d: %w", i, err)
		}
		if _, err := io.CopyBuffer(out, in, buf); err != nil {
			_ = in.Close()
			return fmt.Errorf("append segment %d: %w", i, err)
		}
		if err := in.Close(); err != nil {
			return fmt.Errorf("close segment %d: %w", i, err)
		}
	}
	return nil
}

func writeConcatList(paths []string, listPath string) error {
	var b strings.Builder
	b.WriteString("ffconcat version 1.0\n")
	for _, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("resolve segment path: %w", err)
		}
		escaped := strings.ReplaceAll(abs, "'", "'\\''")
		b.WriteString("file '")
		b.WriteString(escaped)
		b.WriteString("'\n")
	}
	if err := os.WriteFile(listPath, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("write concat list: %w", err)
	}
	return nil
}

func progressPercent(outTimeUS int64, duration float64) (float64, bool) {
	if duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) || outTimeUS <= 0 {
		return 0, false
	}
	pct := (float64(outTimeUS) / 1e6) / duration * 100
	if pct < 0 {
		pct = 0
	}
	if pct > 99.9 {
		pct = 99.9
	}
	return pct, true
}

func remuxMP4(ctx context.Context, ffmpegPath string, inputArgs []string, output string, duration float64, onMergeProgress func(float64)) error {
	_ = os.Remove(output)
	if onMergeProgress == nil {
		onMergeProgress = func(float64) {}
	}
	baseArgs := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-progress", "pipe:1", "-nostats",
	}
	baseArgs = append(baseArgs, inputArgs...)
	baseArgs = append(baseArgs, "-c", "copy")
	endArgs := []string{"-f", "mp4", output}

	try := func(extra ...string) error {
		args := append([]string(nil), baseArgs...)
		args = append(args, extra...)
		args = append(args, endArgs...)
		return runFfmpeg(ctx, ffmpegPath, args, duration, onMergeProgress)
	}

	if err := try(); err != nil {
		_ = os.Remove(output)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Some MPEG-TS sources expose ADTS AAC which the MP4 muxer wants
		// converted first. Retry once with the explicit bitstream filter.
		if retryErr := try("-bsf:a", "aac_adtstoasc"); retryErr != nil {
			_ = os.Remove(output)
			return retryErr
		}
	}

	info, err := os.Stat(output)
	if err != nil {
		return fmt.Errorf("ffmpeg output missing: %w", err)
	}
	if info.Size() == 0 {
		return errors.New("ffmpeg output is empty")
	}
	return nil
}

func runFfmpeg(ctx context.Context, ffmpegPath string, args []string, duration float64, onProgress func(float64)) error {
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("ffmpeg stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("ffmpeg start: %w", err)
	}
	lastPercent := -1.0
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "out_time_us", "out_time_ms":
			us, parseErr := strconv.ParseInt(value, 10, 64)
			if parseErr != nil {
				continue
			}
			pct, ok := progressPercent(us, duration)
			if ok && (lastPercent < 0 || pct-lastPercent >= 1) {
				lastPercent = pct
				onProgress(pct)
			}
		case "progress":
			if value == "end" {
				lastPercent = 100
				onProgress(100)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		// The child may still be blocked writing to the unread stdout pipe.
		_ = stdout.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("read ffmpeg progress: %w", err)
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 1200 {
			msg = msg[len(msg)-1200:]
		}
		if msg != "" {
			return fmt.Errorf("ffmpeg failed: %w: %s", waitErr, msg)
		}
		return fmt.Errorf("ffmpeg failed: %w", waitErr)
	}
	return nil
}

type keyCache struct {
	media *mediaRouter
	mu    sync.Mutex
	keys  map[string][]byte
}

func (kc *keyCache) key(ctx context.Context, uri string) ([]byte, error) {
	kc.mu.Lock()
	if key, ok := kc.keys[uri]; ok {
		kc.mu.Unlock()
		return key, nil
	}
	kc.mu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	status, body, err := fetchMediaBytes(reqCtx, kc.media, uri, 1024)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("fetch HLS key: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("fetch HLS key: HTTP %d", status)
	}
	if len(body) != aes.BlockSize {
		return nil, fmt.Errorf("HLS key has unexpected length %d", len(body))
	}

	kc.mu.Lock()
	if existing, ok := kc.keys[uri]; ok {
		kc.mu.Unlock()
		return existing, nil
	}
	kc.keys[uri] = body
	kc.mu.Unlock()
	return body, nil
}

func downloadSegment(ctx context.Context, media *mediaRouter, seg hlsSegment, destPath string, keys *keyCache) (int64, error) {
	var lastErr error
	for attempt := 0; attempt < segmentAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		retryable, size, err := downloadSegmentOnce(ctx, media, seg, destPath, keys)
		if err == nil {
			return size, nil
		}
		lastErr = err
		if !retryable || attempt == segmentAttempts-1 {
			break
		}
		delay := time.Duration(500*(1<<attempt)) * time.Millisecond
		if delay > 8*time.Second {
			delay = 8 * time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
	return 0, lastErr
}

func downloadSegmentOnce(ctx context.Context, media *mediaRouter, seg hlsSegment, destPath string, keys *keyCache) (retryable bool, size int64, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, segmentRequestTimeout)
	defer cancel()

	var key []byte
	if seg.Key != nil && seg.Key.Method == "AES-128" {
		key, err = keys.key(ctx, seg.Key.URI)
		if err != nil {
			return true, 0, err
		}
	}

	resp, err := media.Get(reqCtx, seg.URL)
	if err != nil {
		if ctx.Err() != nil {
			return false, 0, ctx.Err()
		}
		return true, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		err := fmt.Errorf("segment %d: HTTP %d", seg.Index, resp.StatusCode)
		return retryableStatus(resp.StatusCode), 0, err
	}

	partPath := destPath + ".part"
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return false, 0, err
	}

	if key == nil {
		size, err = writeSegmentStream(resp.Body, resp.ContentLength, resp.Uncompressed, partPath, destPath)
		if err != nil {
			return true, 0, err
		}
		return false, size, nil
	}

	encrypted, err := io.ReadAll(io.LimitReader(resp.Body, encryptedSegmentMaxSize+1))
	if err != nil {
		if ctx.Err() != nil {
			return false, 0, ctx.Err()
		}
		return true, 0, err
	}
	if len(encrypted) > encryptedSegmentMaxSize {
		return false, 0, fmt.Errorf("encrypted segment %d is too large", seg.Index)
	}
	iv := seg.Key.IV
	if iv == nil {
		iv = make([]byte, aes.BlockSize)
		binary.BigEndian.PutUint64(iv[8:], uint64(seg.Seq))
	}
	plain, err := decryptAES128(encrypted, key, iv)
	if err != nil {
		return false, 0, fmt.Errorf("segment %d: %w", seg.Index, err)
	}
	if err := os.WriteFile(partPath, plain, 0o644); err != nil {
		_ = os.Remove(partPath)
		return false, 0, err
	}
	if err := os.Rename(partPath, destPath); err != nil {
		_ = os.Remove(partPath)
		return false, 0, err
	}
	return false, int64(len(plain)), nil
}

func writeSegmentStream(body io.Reader, contentLength int64, uncompressed bool, partPath, destPath string) (int64, error) {
	out, err := os.OpenFile(partPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	count, copyErr := io.CopyBuffer(out, body, make([]byte, 256*1024))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(partPath)
		return 0, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		return 0, closeErr
	}
	if contentLength >= 0 && !uncompressed && count != contentLength {
		_ = os.Remove(partPath)
		return 0, fmt.Errorf("segment length mismatch: got %d, want %d", count, contentLength)
	}
	if count == 0 {
		_ = os.Remove(partPath)
		return 0, errors.New("empty segment")
	}
	if err := os.Rename(partPath, destPath); err != nil {
		_ = os.Remove(partPath)
		return 0, err
	}
	return count, nil
}

func retryableStatus(code int) bool {
	return code == http.StatusForbidden ||
		code == http.StatusRequestTimeout ||
		code == http.StatusTooEarly ||
		code == http.StatusTooManyRequests ||
		code >= 500
}

func decryptAES128(ciphertext, key, iv []byte) ([]byte, error) {
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("encrypted segment length is not a multiple of AES block size")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)
	pad := int(plain[len(plain)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(plain) {
		return nil, errors.New("invalid PKCS#7 padding")
	}
	for _, b := range plain[len(plain)-pad:] {
		if int(b) != pad {
			return nil, errors.New("invalid PKCS#7 padding")
		}
	}
	return plain[:len(plain)-pad], nil
}
