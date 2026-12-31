package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizeFilename(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"A/B:C*D?", 180, "A_B_C_D_"},
		{"  .hello..  ", 180, "hello"},
		{"line\nbreak", 180, "line break"},
		{"", 180, "video"},
		{"...", 180, "video"},
		{strings.Repeat("a", 20), 10, "aaaaaaaaaa"},
	}
	for _, tc := range cases {
		if got := sanitizeFilename(tc.in, tc.max); got != tc.want {
			t.Fatalf("sanitizeFilename(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
		}
	}
}

func TestMakeDownloadFilename(t *testing.T) {
	got := makeDownloadFilename("TCHB-082: A Title", "tchb-082", 1080, false)
	if got != "TCHB-082_ A Title [1080p].mp4" {
		t.Fatalf("got %q", got)
	}
	got = makeDownloadFilename("", "tchb-082", 0, true)
	if got != "tchb-082 [partial].mp4" {
		t.Fatalf("got %q", got)
	}
}

func TestUniquePath(t *testing.T) {
	dir := t.TempDir()
	path, err := uniquePath(dir, "video.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, "video.mp4") {
		t.Fatalf("path = %q", path)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err = uniquePath(dir, "video.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, "video (1).mp4") {
		t.Fatalf("path = %q", path)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err = uniquePath(dir, "video.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, "video (2).mp4") {
		t.Fatalf("path = %q", path)
	}
	if _, err := uniquePath(dir, "../video.mp4"); err == nil {
		t.Fatal("expected invalid name error")
	}
}

func TestUniquePathPreservesDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "not-present"), filepath.Join(dir, "video.mp4")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	want := filepath.Join(dir, "video (1).mp4")
	if got, err := uniquePath(dir, "video.mp4"); err != nil || got != want {
		t.Fatalf("path = %q, err = %v, want %q", got, err, want)
	}
}

func TestValidPathComponentRejectsNonNames(t *testing.T) {
	for _, name := range []string{"", ".", "..", "folder/video.mp4", `folder\video.mp4`, "bad\x00name"} {
		if validPathComponent(name) {
			t.Errorf("invalid path component accepted: %q", name)
		}
	}
	if !validPathComponent("A Title [720p].mp4") {
		t.Fatal("normal download filename rejected")
	}
}
