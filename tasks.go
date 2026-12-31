package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	statusQueued      = "queued"
	statusResolving   = "resolving"
	statusDownloading = "downloading"
	statusMerging     = "merging"
	statusCompleted   = "completed"
	statusFailed      = "failed"
	statusCanceled    = "canceled"

	tasksFileVersion = 1
)

var (
	errTaskNotFound      = errors.New("task not found")
	errTaskBusy          = errors.New("task is still active; cancel it first")
	errTaskNotActive     = errors.New("task is not active")
	errTaskNotRetryable  = errors.New("task cannot be retried in its current state")
	errTaskAlreadyQueued = errors.New("the same video and quality are already in the queue")
)

type Task struct {
	ID            string     `json:"id"`
	URL           string     `json:"url"`
	VideoID       string     `json:"video_id,omitempty"`
	Quality       string     `json:"quality"`
	Title         string     `json:"title,omitempty"`
	PageURL       string     `json:"page_url,omitempty"`
	Duration      float64    `json:"duration,omitempty"`
	Height        int        `json:"height,omitempty"`
	Status        string     `json:"status"`
	Error         string     `json:"error,omitempty"`
	Percent       float64    `json:"percent"`
	SegmentsDone  int        `json:"segments_done"`
	SegmentsTotal int        `json:"segments_total"`
	Bytes         int64      `json:"bytes"`
	Speed         float64    `json:"speed"`
	ETA           int        `json:"eta"`
	FileName      string     `json:"file_name,omitempty"`
	FileSize      int64      `json:"file_size,omitempty"`
	Partial       bool       `json:"partial,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`

	cancelRequested bool
}

type tasksFile struct {
	Version int     `json:"version"`
	Tasks   []*Task `json:"tasks"`
}

type runningTask struct {
	cancel context.CancelFunc
}

type Manager struct {
	cfg     appConfig
	version string

	mu            sync.Mutex
	tasks         map[string]*Task
	settings      Settings
	pageClient    *http.Client
	pageTransport *http.Transport
	media         *mediaRouter
	retiredMedia  []*mediaRouter
	running       map[string]*runningTask
	dirtyTasks    bool
	dirtySet      bool

	saveMu sync.Mutex
	wake   chan struct{}

	ctx       context.Context
	cancel    context.CancelFunc
	closing   atomic.Bool
	taskWG    sync.WaitGroup
	runDone   chan struct{}
	saveDone  chan struct{}
	closeOnce sync.Once
}

func NewManager(cfg appConfig, version string) (*Manager, error) {
	if err := os.MkdirAll(cfg.DownloadDir, 0o755); err != nil {
		return nil, fmt.Errorf("create download directory: %w", err)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	settings, settingsDirty, err := loadSettings(cfg)
	if err != nil {
		return nil, err
	}
	tasks, tasksDirty, err := loadTasks(cfg)
	if err != nil {
		return nil, err
	}
	pageClient, pageTransport, err := newHTTPClient(settings.Proxy)
	if err != nil {
		return nil, fmt.Errorf("configure proxy: %w", err)
	}
	media, err := newMediaRouter(settings.Proxy, settings.MediaProxyMode)
	if err != nil {
		pageTransport.CloseIdleConnections()
		return nil, fmt.Errorf("configure media proxy: %w", err)
	}

	m := &Manager{
		cfg:           cfg,
		version:       version,
		tasks:         tasks,
		settings:      settings,
		pageClient:    pageClient,
		pageTransport: pageTransport,
		media:         media,
		running:       make(map[string]*runningTask),
		dirtyTasks:    tasksDirty,
		dirtySet:      settingsDirty,
		wake:          make(chan struct{}, 1),
		runDone:       make(chan struct{}),
		saveDone:      make(chan struct{}),
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())

	go func() {
		defer close(m.saveDone)
		m.saveLoop()
	}()
	go func() {
		defer close(m.runDone)
		m.runLoop()
	}()
	return m, nil
}

func (m *Manager) Shutdown() {
	m.closeOnce.Do(func() {
		m.closing.Store(true)
		m.cancel()
		<-m.runDone
		m.taskWG.Wait()
		<-m.saveDone
		m.flushDirty()
		m.closeMediaClients()
		if m.pageTransport != nil {
			m.pageTransport.CloseIdleConnections()
		}
	})
}

func (m *Manager) settingsPath() string {
	return filepath.Join(m.cfg.DataDir, "settings.json")
}

func (m *Manager) tasksPath() string {
	return filepath.Join(m.cfg.DataDir, "tasks.json")
}

func loadSettings(cfg appConfig) (Settings, bool, error) {
	path := filepath.Join(cfg.DataDir, "settings.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s := cfg.SeedSettings
		if err := validateSettings(&s); err != nil {
			return Settings{}, false, err
		}
		return s, true, nil
	}
	if err != nil {
		return Settings{}, false, fmt.Errorf("read settings.json: %w", err)
	}
	var s Settings
	if err := json.Unmarshal(data, &s); err != nil {
		return Settings{}, false, fmt.Errorf("parse settings.json: %w", err)
	}
	changed := false
	if s.SegmentConcurrency == 0 {
		s.SegmentConcurrency = defaultSegmentConcurrency
		changed = true
	}
	if s.MaxConcurrentDownloads == 0 {
		s.MaxConcurrentDownloads = defaultMaxDownloads
		changed = true
	}
	beforeProxy := s.Proxy
	beforeMode := s.MediaProxyMode
	if err := validateSettings(&s); err != nil {
		return Settings{}, false, err
	}
	if s.Proxy != beforeProxy || s.MediaProxyMode != beforeMode {
		changed = true
	}
	return s, changed, nil
}

func loadTasks(cfg appConfig) (map[string]*Task, bool, error) {
	path := filepath.Join(cfg.DataDir, "tasks.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]*Task), false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read tasks.json: %w", err)
	}
	var file tasksFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, false, fmt.Errorf("parse tasks.json: %w", err)
	}
	tasks := make(map[string]*Task, len(file.Tasks))
	changed := false
	for _, t := range file.Tasks {
		if t == nil || strings.TrimSpace(t.ID) == "" || !validPathComponent(t.ID) || strings.TrimSpace(t.URL) == "" {
			changed = true
			continue
		}
		if _, exists := tasks[t.ID]; exists {
			changed = true
			continue
		}
		t.cancelRequested = false
		if t.Speed != 0 || t.ETA != 0 {
			t.Speed = 0
			t.ETA = 0
			changed = true
		}
		switch t.Status {
		case statusResolving, statusDownloading, statusMerging:
			t.Status = statusQueued
			t.Error = ""
			t.StartedAt = nil
			t.FinishedAt = nil
			t.resetProgress()
			changed = true
		case statusQueued:
			t.Error = ""
			t.FinishedAt = nil
			t.cancelRequested = false
		case statusCompleted, statusFailed, statusCanceled:
		default:
			t.Status = statusFailed
			t.Error = "unknown task state from persisted data"
			now := time.Now()
			t.FinishedAt = &now
			changed = true
		}
		if t.CreatedAt.IsZero() {
			t.CreatedAt = time.Now()
			changed = true
		}
		tasks[t.ID] = t
	}
	return tasks, changed, nil
}

func (m *Manager) saveLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.flushDirty()
		}
	}
}

func (m *Manager) flushDirty() {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()

	m.mu.Lock()
	settingsDirty := m.dirtySet
	tasksDirty := m.dirtyTasks
	settings := m.settings
	var file tasksFile
	if tasksDirty {
		file = m.tasksFileLocked()
	}
	m.dirtySet = false
	m.dirtyTasks = false
	m.mu.Unlock()

	var settingsErr, tasksErr error
	if settingsDirty {
		settingsErr = writeJSONAtomic(m.settingsPath(), settings)
	}
	if tasksDirty {
		tasksErr = writeJSONAtomic(m.tasksPath(), file)
	}
	if settingsErr != nil || tasksErr != nil {
		m.mu.Lock()
		if settingsErr != nil {
			m.dirtySet = true
		}
		if tasksErr != nil {
			m.dirtyTasks = true
		}
		m.mu.Unlock()
		slog.Error("persist state", "settings_error", settingsErr, "tasks_error", tasksErr)
	}
}

func (m *Manager) tasksFileLocked() tasksFile {
	list := make([]*Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		list = append(list, cloneTask(t))
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].ID < list[j].ID
		}
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
	return tasksFile{Version: tasksFileVersion, Tasks: list}
}

func writeJSONAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func (m *Manager) markDirtyLocked() {
	m.dirtyTasks = true
}

func (m *Manager) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) runLoop() {
	for {
		if m.ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		m.startEligibleLocked()
		m.mu.Unlock()
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
		}
	}
}

func (m *Manager) startEligibleLocked() {
	if m.closing.Load() || m.ctx.Err() != nil {
		return
	}
	maxActive := m.settings.MaxConcurrentDownloads
	for len(m.running) < maxActive {
		t := m.nextQueuedLocked()
		if t == nil {
			return
		}
		taskCtx, cancel := context.WithCancel(m.ctx)
		now := time.Now()
		t.StartedAt = &now
		t.FinishedAt = nil
		t.Status = statusResolving
		t.Error = ""
		t.Speed = 0
		t.ETA = 0
		t.cancelRequested = false
		rt := &runningTask{cancel: cancel}
		m.running[t.ID] = rt
		m.taskWG.Add(1)
		m.markDirtyLocked()
		go m.runTask(taskCtx, t.ID, cancel)
	}
}

func (m *Manager) nextQueuedLocked() *Task {
	var best *Task
	for _, t := range m.tasks {
		if t.Status != statusQueued {
			continue
		}
		// Retry can requeue a terminal task before its previous worker exits.
		if _, running := m.running[t.ID]; running {
			continue
		}
		if best == nil || t.CreatedAt.Before(best.CreatedAt) ||
			(t.CreatedAt.Equal(best.CreatedAt) && t.ID < best.ID) {
			best = t
		}
	}
	return best
}

func (m *Manager) Snapshot() (Settings, []*Task) {
	m.mu.Lock()
	defer m.mu.Unlock()
	settings := m.settings
	list := make([]*Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		list = append(list, cloneTask(t))
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].ID < list[j].ID
		}
		return list[i].CreatedAt.After(list[j].CreatedAt)
	})
	return settings, list
}

func cloneTask(t *Task) *Task {
	c := *t
	if t.StartedAt != nil {
		v := *t.StartedAt
		c.StartedAt = &v
	}
	if t.FinishedAt != nil {
		v := *t.FinishedAt
		c.FinishedAt = &v
	}
	return &c
}

func (m *Manager) Probe(ctx context.Context, rawURL string) (*MediaInfo, error) {
	if _, _, err := parseMissavInput(rawURL); err != nil {
		return nil, err
	}
	m.mu.Lock()
	pageClient := m.pageClient
	media := m.media
	m.mu.Unlock()
	if pageClient == nil || media == nil {
		return nil, errors.New("HTTP clients are not configured")
	}
	probeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	return Extract(probeCtx, pageClient, media, rawURL, m.cfg.Cookie)
}

func normalizeQualityRequest(quality string) (string, error) {
	quality = strings.ToLower(strings.TrimSpace(quality))
	if quality == "" {
		return "best", nil
	}
	if quality == "best" || quality == "worst" {
		return quality, nil
	}
	value := strings.TrimSuffix(quality, "p")
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > 10000 {
		return "", fmt.Errorf("invalid quality %q", quality)
	}
	return strconv.Itoa(n), nil
}

func (m *Manager) AddTask(rawURL, quality string) (*Task, error) {
	id, originalURL, err := parseMissavInput(rawURL)
	if err != nil {
		return nil, err
	}
	quality, err = normalizeQualityRequest(quality)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hasActiveDuplicateLocked(id, quality) {
		return nil, errTaskAlreadyQueued
	}
	taskID, err := m.newTaskIDLocked()
	if err != nil {
		return nil, err
	}
	task := &Task{
		ID:        taskID,
		URL:       originalURL,
		VideoID:   id,
		Quality:   quality,
		Status:    statusQueued,
		CreatedAt: time.Now(),
	}
	m.tasks[taskID] = task
	m.markDirtyLocked()
	m.signal()
	return cloneTask(task), nil
}

func (m *Manager) hasActiveDuplicateLocked(videoID, quality string) bool {
	if videoID == "" {
		return false
	}
	for _, existing := range m.tasks {
		if existing.VideoID == videoID && existing.Quality == quality && isActiveStatus(existing.Status) {
			return true
		}
	}
	return false
}

func (m *Manager) newTaskIDLocked() (string, error) {
	for i := 0; i < 10; i++ {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("generate task ID: %w", err)
		}
		id := hex.EncodeToString(b[:])
		if _, exists := m.tasks[id]; !exists {
			return id, nil
		}
	}
	return "", errors.New("unable to generate a unique task ID")
}

func (m *Manager) CancelTask(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return errTaskNotFound
	}
	switch t.Status {
	case statusQueued:
		t.Status = statusCanceled
		t.Error = ""
		now := time.Now()
		t.FinishedAt = &now
		t.Speed = 0
		t.ETA = 0
		m.markDirtyLocked()
		return nil
	case statusResolving, statusDownloading, statusMerging:
		t.cancelRequested = true
		if rt := m.running[id]; rt != nil {
			rt.cancel()
		}
		m.markDirtyLocked()
		return nil
	default:
		return errTaskNotActive
	}
}

func (m *Manager) RetryTask(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return errTaskNotFound
	}
	if t.Status != statusFailed && t.Status != statusCanceled {
		return errTaskNotRetryable
	}
	if m.hasActiveDuplicateLocked(t.VideoID, t.Quality) {
		return errTaskAlreadyQueued
	}
	t.Status = statusQueued
	t.Error = ""
	t.resetProgress()
	t.StartedAt = nil
	t.FinishedAt = nil
	t.Partial = false
	t.cancelRequested = false
	m.markDirtyLocked()
	m.signal()
	return nil
}

func (t *Task) resetProgress() {
	t.Percent = 0
	t.SegmentsDone = 0
	t.SegmentsTotal = 0
	t.Bytes = 0
	t.Speed = 0
	t.ETA = 0
}

func (m *Manager) DeleteTask(id string, deleteFile bool) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return errTaskNotFound
	}
	if _, running := m.running[id]; running || isRunningStatus(t.Status) {
		m.mu.Unlock()
		return errTaskBusy
	}
	var filePath string
	if deleteFile && t.Status == statusCompleted && validPathComponent(t.FileName) {
		filePath = filepath.Join(m.cfg.DownloadDir, t.FileName)
	}
	delete(m.tasks, id)
	m.markDirtyLocked()
	m.mu.Unlock()

	if validPathComponent(id) {
		_ = os.RemoveAll(filepath.Join(m.cfg.DownloadDir, ".misstube-tmp", id))
	}
	if filePath != "" {
		_ = os.Remove(filePath)
	}
	return nil
}

func (m *Manager) TaskFile(id string) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return "", "", errTaskNotFound
	}
	if t.Status != statusCompleted || t.FileName == "" {
		return "", "", errors.New("download is not complete")
	}
	if !validPathComponent(t.FileName) {
		return "", "", errors.New("invalid file name")
	}
	return filepath.Join(m.cfg.DownloadDir, t.FileName), t.FileName, nil
}

func (m *Manager) UpdateSettings(next Settings) error {
	if err := validateSettings(&next); err != nil {
		return err
	}
	pageClient, pageTransport, err := newHTTPClient(next.Proxy)
	if err != nil {
		return err
	}
	media, err := newMediaRouter(next.Proxy, next.MediaProxyMode)
	if err != nil {
		pageTransport.CloseIdleConnections()
		return err
	}
	m.mu.Lock()
	oldTransport := m.pageTransport
	oldMedia := m.media
	m.settings = next
	m.pageClient = pageClient
	m.pageTransport = pageTransport
	m.media = media
	if oldMedia != nil {
		// A running task or an in-flight probe may still be using the old
		// client. Keep it alive until shutdown instead of aborting requests.
		m.retiredMedia = append(m.retiredMedia, oldMedia)
	}
	m.dirtySet = true
	m.mu.Unlock()
	if oldTransport != nil {
		oldTransport.CloseIdleConnections()
	}
	m.signal()
	return nil
}

func (m *Manager) closeMediaClients() {
	m.mu.Lock()
	clients := append(m.retiredMedia, m.media)
	m.retiredMedia = nil
	m.mu.Unlock()
	for _, client := range clients {
		if client != nil {
			client.Close()
		}
	}
}

func isRunningStatus(status string) bool {
	return status == statusResolving || status == statusDownloading || status == statusMerging
}

func isActiveStatus(status string) bool {
	return status == statusQueued || isRunningStatus(status)
}
