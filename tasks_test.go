package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNormalizeQualityRequest(t *testing.T) {
	cases := map[string]string{
		"":      "best",
		"best":  "best",
		"BEST":  "best",
		"worst": "worst",
		"720":   "720",
		"720p":  "720",
		"1080P": "1080",
	}
	for in, want := range cases {
		got, err := normalizeQualityRequest(in)
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if got != want {
			t.Fatalf("%q -> %q, want %q", in, got, want)
		}
	}
	if _, err := normalizeQualityRequest("bad"); err == nil {
		t.Fatal("expected invalid quality error")
	}
}

func TestAddTaskDuplicateDetection(t *testing.T) {
	m := &Manager{
		tasks: make(map[string]*Task),
		wake:  make(chan struct{}, 1),
	}
	first, err := m.AddTask("https://missav.ai/en/tchb-082", "best")
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != statusQueued || first.VideoID != "tchb-082" {
		t.Fatalf("task = %+v", first)
	}
	if _, err := m.AddTask("https://missav.ai/en/tchb-082", "best"); !errors.Is(err, errTaskAlreadyQueued) {
		t.Fatalf("duplicate error = %v", err)
	}
	if _, err := m.AddTask("https://missav.ai/en/tchb-082", "720"); err != nil {
		t.Fatalf("different quality should be allowed: %v", err)
	}
	m.tasks[first.ID].Status = statusCompleted
	if _, err := m.AddTask("https://missav.ai/en/tchb-082", "best"); err != nil {
		t.Fatalf("completed duplicate should be allowed: %v", err)
	}
	if _, err := m.AddTask("https://example.com/en/tchb-082", "best"); err == nil {
		t.Fatal("expected unsupported host error")
	}
}

func TestCancelRetryDelete(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{
		cfg:   appConfig{DownloadDir: dir},
		tasks: make(map[string]*Task),
		wake:  make(chan struct{}, 1),
	}
	now := time.Now()
	m.tasks["task"] = &Task{
		ID:        "task",
		URL:       "https://missav.ai/en/tchb-082",
		Quality:   "best",
		Status:    statusQueued,
		CreatedAt: now,
	}
	if err := m.CancelTask("task"); err != nil {
		t.Fatal(err)
	}
	if m.tasks["task"].Status != statusCanceled {
		t.Fatalf("status = %q", m.tasks["task"].Status)
	}
	if err := m.RetryTask("task"); err != nil {
		t.Fatal(err)
	}
	if m.tasks["task"].Status != statusQueued {
		t.Fatalf("status = %q", m.tasks["task"].Status)
	}
	if err := m.RetryTask("task"); !errors.Is(err, errTaskNotRetryable) {
		t.Fatalf("queued retry error = %v", err)
	}
	if err := m.CancelTask("missing"); !errors.Is(err, errTaskNotFound) {
		t.Fatalf("missing cancel error = %v", err)
	}
	if err := m.DeleteTask("task", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.tasks["task"]; ok {
		t.Fatal("task still exists")
	}
}

func TestUpdateSettingsRetiresOldMediaClient(t *testing.T) {
	oldClient := &fakeMediaDoer{}
	m := &Manager{
		settings: defaultSettings(),
		media:    newTestRouter(oldClient),
		wake:     make(chan struct{}, 1),
	}
	if err := m.UpdateSettings(defaultSettings()); err != nil {
		t.Fatal(err)
	}
	if oldClient.closed != 0 {
		t.Fatal("old media client was closed while it could still be in use")
	}
	if len(m.retiredMedia) != 1 {
		t.Fatalf("retired media routers = %d, want 1", len(m.retiredMedia))
	}
	m.closeMediaClients()
	if oldClient.closed != 1 {
		t.Fatalf("old media client close count = %d, want 1", oldClient.closed)
	}
}

func TestRetryTaskRejectsActiveDuplicate(t *testing.T) {
	m := &Manager{tasks: make(map[string]*Task), wake: make(chan struct{}, 1)}
	first, err := m.AddTask("https://missav.ai/en/tchb-082", "720p")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.CancelTask(first.ID); err != nil {
		t.Fatal(err)
	}
	active, err := m.AddTask("https://missav.ai/en/tchb-082", "720")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RetryTask(first.ID); !errors.Is(err, errTaskAlreadyQueued) {
		t.Fatalf("retry duplicate = %v, want %v", err, errTaskAlreadyQueued)
	}
	if got := m.tasks[first.ID].Status; got != statusCanceled {
		t.Fatalf("rejected retry changed status to %q", got)
	}
	if err := m.CancelTask(active.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.RetryTask(first.ID); err != nil {
		t.Fatalf("retry after canceling duplicate: %v", err)
	}
}

func TestNextQueuedWaitsForPreviousWorkerCleanup(t *testing.T) {
	oldest := &Task{ID: "first", Status: statusQueued, CreatedAt: time.Unix(1, 0)}
	newest := &Task{ID: "second", Status: statusQueued, CreatedAt: time.Unix(2, 0)}
	m := &Manager{
		tasks:   map[string]*Task{oldest.ID: oldest, newest.ID: newest},
		running: map[string]*runningTask{oldest.ID: {}},
	}
	if got := m.nextQueuedLocked(); got != newest {
		t.Fatalf("scheduled task = %+v, want the task without an existing worker", got)
	}
	delete(m.running, oldest.ID)
	if got := m.nextQueuedLocked(); got != oldest {
		t.Fatalf("scheduled task after cleanup = %+v, want the retried task", got)
	}
}

func TestRunTaskReleasesContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &Manager{running: map[string]*runningTask{"task": {cancel: cancel}}, wake: make(chan struct{}, 1)}
	m.taskWG.Add(1)
	m.runTask(ctx, "task", cancel)
	if ctx.Err() != context.Canceled {
		t.Fatal("worker context was not released")
	}
	if _, exists := m.running["task"]; exists {
		t.Fatal("worker was not removed from the running map")
	}
}

func TestShutdownRequeueResetsTaskProgress(t *testing.T) {
	now := time.Now()
	task := &Task{ID: "task", Status: statusMerging, Percent: 20, SegmentsDone: 3, SegmentsTotal: 3, Bytes: 1234, Speed: 50, ETA: 2, StartedAt: &now}
	m := &Manager{tasks: map[string]*Task{task.ID: task}}
	m.closing.Store(true)
	m.failTask(task.ID, context.Canceled)
	if task.Status != statusQueued || task.Percent != 0 || task.SegmentsDone != 0 || task.SegmentsTotal != 0 ||
		task.Bytes != 0 || task.Speed != 0 || task.ETA != 0 || task.StartedAt != nil || task.FinishedAt != nil {
		t.Fatalf("queued task retained stale worker progress: %+v", task)
	}
}

func TestCompleteTaskKeepsConcurrentOutputsSeparate(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{cfg: appConfig{DownloadDir: dir}, tasks: make(map[string]*Task)}
	inputs := map[string]string{"first": "first output", "second": "second output"}
	mergedPaths := make(map[string]string)
	for id, contents := range inputs {
		m.tasks[id] = &Task{ID: id, Title: "same title", Height: 720, Status: statusMerging}
		tempDir := filepath.Join(dir, ".misstube-tmp", id)
		if err := os.MkdirAll(tempDir, 0o700); err != nil {
			t.Fatal(err)
		}
		mergedPaths[id] = filepath.Join(tempDir, "merged.mp4")
		if err := os.WriteFile(mergedPaths[id], []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	results := make(chan error, len(inputs))
	for id, path := range mergedPaths {
		go func() {
			<-start
			results <- m.completeTask(id, path, false)
		}()
	}
	close(start)
	for range inputs {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}
	names := make(map[string]bool)
	for id, want := range inputs {
		path, name, err := m.TaskFile(id)
		if err != nil {
			t.Fatal(err)
		}
		if names[name] {
			t.Errorf("output name %q reused", name)
		}
		names[name] = true
		contents, err := os.ReadFile(path)
		if err != nil || string(contents) != want {
			t.Errorf("output for %s = %q, err = %v, want %q", id, contents, err, want)
		}
	}
}
