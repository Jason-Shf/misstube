package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

func sanitizeFilename(input string, maxBytes int) string {
	var b strings.Builder
	for _, r := range input {
		switch {
		case unicode.IsControl(r):
			b.WriteByte(' ')
		case strings.ContainsRune(`<>:"/\|?*`, r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	s := strings.Join(strings.Fields(b.String()), " ")
	s = strings.Trim(s, " .")
	if s == "" || s == "." || s == ".." {
		s = "video"
	}
	if maxBytes <= 0 {
		maxBytes = 180
	}
	if len(s) > maxBytes {
		var out strings.Builder
		count := 0
		for _, r := range s {
			n := len(string(r))
			if count+n > maxBytes {
				break
			}
			out.WriteRune(r)
			count += n
		}
		s = strings.Trim(out.String(), " .")
		if s == "" {
			s = "video"
		}
	}
	return s
}

func makeDownloadFilename(title, videoID string, height int, partial bool) string {
	base := strings.TrimSpace(title)
	if base == "" {
		base = videoID
	}
	if base == "" {
		base = "video"
	}
	name := sanitizeFilename(base, 180)
	if height > 0 {
		name += fmt.Sprintf(" [%dp]", height)
	}
	if partial {
		name += " [partial]"
	}
	return name + ".mp4"
}

func validPathComponent(name string) bool {
	return name != "." && filepath.IsLocal(name) && !strings.ContainsAny(name, "/\\\x00")
}

func uniquePath(dir, name string) (string, error) {
	if !validPathComponent(name) {
		return "", fmt.Errorf("invalid file name")
	}
	candidate := filepath.Join(dir, name)
	if _, err := os.Lstat(candidate); os.IsNotExist(err) {
		return candidate, nil
	} else if err != nil {
		return "", err
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i < 10000; i++ {
		candidate = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("unable to find a free file name for %q", name)
}
