package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNormalizeProxy(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"192.0.2.10:20172", "http://192.0.2.10:20172", false},
		{"http://192.0.2.10:20172", "http://192.0.2.10:20172", false},
		{"socks5h://u:p@192.0.2.10:20170", "socks5h://u:p@192.0.2.10:20170", false},
		{"ftp://192.0.2.10:21", "", true},
		{"http://192.0.2.10", "", true},
		{"http://:8080", "", true},
		{"http://localhost:0", "", true},
		{"http://localhost:65536", "", true},
		{"http://localhost:8080/path", "", true},
		{"socks5://localhost:1080?foo=bar", "", true},
		{"HTTPS://[::1]:8443", "https://[::1]:8443", false},
	}
	for _, tc := range cases {
		got, err := normalizeProxy(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("normalizeProxy(%q) expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("normalizeProxy(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("normalizeProxy(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestValidateSettings(t *testing.T) {
	settings := defaultSettings()
	if err := validateSettings(&settings); err != nil {
		t.Fatal(err)
	}
	if settings.MediaProxyMode != "auto" {
		t.Fatalf("mode = %q", settings.MediaProxyMode)
	}

	badMode := defaultSettings()
	badMode.MediaProxyMode = "sometimes"
	if err := validateSettings(&badMode); err == nil {
		t.Fatal("expected invalid mode error")
	}

	badConcurrency := defaultSettings()
	badConcurrency.SegmentConcurrency = 0
	if err := validateSettings(&badConcurrency); err == nil {
		t.Fatal("expected concurrency error")
	}

	badDownloads := defaultSettings()
	badDownloads.MaxConcurrentDownloads = 100
	if err := validateSettings(&badDownloads); err == nil {
		t.Fatal("expected max downloads error")
	}
}

func TestLoadSettingsDefaults(t *testing.T) {
	dir := t.TempDir()
	cfg := appConfig{
		DataDir:      dir,
		SeedSettings: defaultSettings(),
	}
	settings, changed, err := loadSettings(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("missing settings file should be reported as changed")
	}
	if settings.MediaProxyMode != "auto" {
		t.Fatalf("mode = %q", settings.MediaProxyMode)
	}

	partial := map[string]any{
		"proxy":                    "",
		"segment_concurrency":      0,
		"max_concurrent_downloads": 0,
	}
	data, _ := json.Marshal(partial)
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	settings, changed, err = loadSettings(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("missing numeric fields should be reported as changed")
	}
	if settings.SegmentConcurrency != defaultSegmentConcurrency || settings.MaxConcurrentDownloads != defaultMaxDownloads {
		t.Fatalf("defaults not applied: %+v", settings)
	}
	if settings.MediaProxyMode != "auto" {
		t.Fatalf("mode = %q", settings.MediaProxyMode)
	}
}

func TestLoadTasksNormalizesActiveStates(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	file := tasksFile{
		Version: tasksFileVersion,
		Tasks: []*Task{
			{ID: "active", URL: "https://missav.ai/en/a", Status: statusDownloading, Percent: 50, SegmentsDone: 5, SegmentsTotal: 10, Bytes: 123, Speed: 9, ETA: 4, StartedAt: &now},
			{ID: "done", URL: "https://missav.ai/en/b", Status: statusCompleted, Percent: 100, FileName: "b.mp4"},
			{ID: "bad", URL: "", Status: statusQueued},
		},
	}
	data, _ := json.Marshal(file)
	if err := os.WriteFile(filepath.Join(dir, "tasks.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	tasks, changed, err := loadTasks(appConfig{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected normalization change")
	}
	if len(tasks) != 2 {
		t.Fatalf("tasks = %d, want 2", len(tasks))
	}
	active := tasks["active"]
	if active.Status != statusQueued {
		t.Fatalf("status = %q", active.Status)
	}
	if active.Percent != 0 || active.SegmentsDone != 0 || active.SegmentsTotal != 0 || active.Bytes != 0 {
		t.Fatalf("progress not reset: %+v", active)
	}
	if active.StartedAt != nil || active.FinishedAt != nil || active.Speed != 0 || active.ETA != 0 {
		t.Fatalf("timing not reset: %+v", active)
	}
	if tasks["done"].Status != statusCompleted {
		t.Fatalf("completed task changed: %+v", tasks["done"])
	}
}
func TestLoadAppConfigAuthSwitchAndIgnoredRuntimeEnv(t *testing.T) {
	t.Setenv("MISSTUBE_AUTH_ENABLED", "true")
	t.Setenv("MISSTUBE_PROXY", "http://127.0.0.1:20171")
	t.Setenv("MISSTUBE_MEDIA_PROXY_MODE", "proxy")
	t.Setenv("MISSTUBE_SEGMENT_CONCURRENCY", "4")
	t.Setenv("MISSTUBE_MAX_DOWNLOADS", "3")

	cfg, err := loadAppConfig()
	if err != nil {
		t.Fatalf("loadAppConfig: %v", err)
	}
	if !cfg.AuthEnabled {
		t.Fatal("MISSTUBE_AUTH_ENABLED=true should enable auth")
	}
	seed := cfg.SeedSettings
	if seed.Proxy != "" {
		t.Fatalf("MISSTUBE_PROXY must not seed settings, got %q", seed.Proxy)
	}
	if seed.MediaProxyMode != "auto" || seed.SegmentConcurrency != defaultSegmentConcurrency || seed.MaxConcurrentDownloads != defaultMaxDownloads {
		t.Fatalf("runtime settings must use defaults, got %+v", seed)
	}

	t.Setenv("MISSTUBE_AUTH_ENABLED", "not-a-bool")
	if _, err := loadAppConfig(); err == nil {
		t.Fatal("invalid MISSTUBE_AUTH_ENABLED should fail")
	}
}
