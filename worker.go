package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (m *Manager) runTask(ctx context.Context, id string, cancel context.CancelFunc) {
	defer func() {
		m.mu.Lock()
		delete(m.running, id)
		m.markDirtyLocked()
		m.mu.Unlock()
		m.taskWG.Done()
		m.signal()
	}()
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("task panicked", "id", id, "panic", r)
			m.failTask(id, fmt.Errorf("internal error: %v", r))
		}
	}()
	m.execute(ctx, id)
}

func (m *Manager) execute(ctx context.Context, id string) {
	m.mu.Lock()
	t := m.tasks[id]
	if t == nil {
		m.mu.Unlock()
		return
	}
	taskURL := t.URL
	requestedQuality := t.Quality
	pageClient := m.pageClient
	media := m.media
	concurrency := m.settings.SegmentConcurrency
	m.mu.Unlock()
	if pageClient == nil || media == nil {
		m.failTask(id, fmt.Errorf("HTTP clients are not configured"))
		return
	}

	slog.Info("resolving task", "id", id)
	extractCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	info, err := Extract(extractCtx, pageClient, media, taskURL, m.cfg.Cookie)
	cancel()
	if err != nil {
		m.failTask(id, err)
		return
	}
	selected, err := chooseQuality(info.Qualities, requestedQuality)
	if err != nil {
		m.failTask(id, err)
		return
	}

	m.mu.Lock()
	t = m.tasks[id]
	if t == nil {
		m.mu.Unlock()
		return
	}
	t.Title = info.Title
	t.VideoID = info.ID
	t.PageURL = info.PageURL
	t.Duration = info.Duration
	t.Height = selected.Height
	t.Status = statusDownloading
	t.Error = ""
	m.markDirtyLocked()
	m.mu.Unlock()

	tempDir := filepath.Join(m.cfg.DownloadDir, ".misstube-tmp", id)
	mergedPath, partial, err := downloadHLS(
		ctx,
		media,
		selected,
		tempDir,
		concurrency,
		m.cfg.MaxSegments,
		m.cfg.Ffmpeg,
		func(done, total int, bytes int64) {
			m.updateProgress(id, done, total, bytes)
		},
		func(stage string) {
			m.setStage(id, stage)
		},
		func(percent float64) {
			m.updateMergeProgress(id, percent)
		},
	)
	if err != nil {
		m.failTask(id, err)
		return
	}
	if err := ctx.Err(); err != nil {
		m.failTask(id, err)
		return
	}
	if err := m.completeTask(id, mergedPath, partial); err != nil {
		m.failTask(id, err)
	}
}

func (m *Manager) failTask(id string, err error) {
	m.mu.Lock()
	t := m.tasks[id]
	if t == nil {
		m.mu.Unlock()
		return
	}
	now := time.Now()
	switch {
	case t.cancelRequested:
		t.Status = statusCanceled
		t.Error = ""
		t.Speed = 0
		t.ETA = 0
		t.FinishedAt = &now
		m.markDirtyLocked()
		m.mu.Unlock()
		slog.Info("task canceled", "id", id)
	case m.closing.Load():
		t.Status = statusQueued
		t.Error = ""
		t.resetProgress()
		t.StartedAt = nil
		t.FinishedAt = nil
		m.markDirtyLocked()
		m.mu.Unlock()
		slog.Info("task queued for resume after shutdown", "id", id)
	default:
		t.Status = statusFailed
		t.Error = shortError(err)
		t.Speed = 0
		t.ETA = 0
		t.FinishedAt = &now
		m.markDirtyLocked()
		m.mu.Unlock()
		slog.Error("task failed", "id", id, "error", err)
	}
}

func (m *Manager) updateProgress(id string, done, total int, bytes int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.tasks[id]
	if t == nil {
		return
	}
	t.SegmentsDone = done
	t.SegmentsTotal = total
	t.Bytes = bytes
	t.Percent = 0
	if total > 0 {
		t.Percent = float64(done) / float64(total) * 100
		if t.Percent > 100 {
			t.Percent = 100
		}
	}
	t.Speed = 0
	t.ETA = 0
	if t.StartedAt != nil {
		elapsed := time.Since(*t.StartedAt).Seconds()
		if elapsed > 0 {
			t.Speed = float64(bytes) / elapsed
			if done > 0 && total > done {
				t.ETA = int(elapsed * float64(total-done) / float64(done))
				if t.ETA < 0 {
					t.ETA = 0
				}
			}
		}
	}
	m.markDirtyLocked()
}

func (m *Manager) setStage(id, stage string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.tasks[id]
	if t == nil {
		return
	}
	switch stage {
	case "downloading":
		if t.Status == statusResolving {
			t.Status = statusDownloading
		}
	case "merging":
		t.Status = statusMerging
		t.Percent = 0
		t.Speed = 0
		t.ETA = 0
	}
	m.markDirtyLocked()
}

func (m *Manager) updateMergeProgress(id string, percent float64) {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.tasks[id]
	if t == nil || t.Status != statusMerging {
		return
	}
	t.Percent = percent
	t.Speed = 0
	t.ETA = 0
	m.markDirtyLocked()
}

func (m *Manager) completeTask(id, mergedPath string, partial bool) error {
	m.mu.Lock()
	t := m.tasks[id]
	if t == nil {
		m.mu.Unlock()
		return errTaskNotFound
	}
	if t.cancelRequested {
		now := time.Now()
		t.Status = statusCanceled
		t.Error = ""
		t.Speed = 0
		t.ETA = 0
		t.FinishedAt = &now
		m.markDirtyLocked()
		m.mu.Unlock()
		return nil
	}

	name := makeDownloadFilename(t.Title, t.VideoID, t.Height, partial)
	finalPath, err := uniquePath(m.cfg.DownloadDir, name)
	if err != nil {
		m.mu.Unlock()
		return fmt.Errorf("choose output file name: %w", err)
	}
	if err := os.Rename(mergedPath, finalPath); err != nil {
		m.mu.Unlock()
		return fmt.Errorf("move completed file: %w", err)
	}
	info, err := os.Stat(finalPath)
	if err != nil {
		m.mu.Unlock()
		return fmt.Errorf("stat completed file: %w", err)
	}
	now := time.Now()
	t.FileName = filepath.Base(finalPath)
	t.FileSize = info.Size()
	t.Status = statusCompleted
	t.Error = ""
	t.Percent = 100
	t.Speed = 0
	t.ETA = 0
	t.Partial = partial
	t.FinishedAt = &now
	m.markDirtyLocked()
	tempDir := filepath.Join(m.cfg.DownloadDir, ".misstube-tmp", id)
	m.mu.Unlock()

	if err := os.RemoveAll(tempDir); err != nil {
		slog.Warn("remove task temp directory", "id", id, "error", err)
	}
	slog.Info("task completed", "id", id, "file", filepath.Base(finalPath), "bytes", info.Size())
	return nil
}

func shortError(err error) string {
	if err == nil {
		return ""
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	return truncateUTF8(s, 1000)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		n := len(string(r))
		if count+n > maxBytes {
			break
		}
		b.WriteRune(r)
		count += n
	}
	return strings.TrimSpace(b.String())
}
