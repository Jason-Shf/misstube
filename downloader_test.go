package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestDecryptAES128(t *testing.T) {
	key := []byte("0123456789abcdef")
	iv := []byte("abcdef0123456789")
	plain := []byte("hello encrypted HLS segment")
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	got, err := decryptAES128(ciphertext, key, iv)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("got %q, want %q", got, plain)
	}
	if _, err := decryptAES128([]byte("short"), key, iv); err == nil {
		t.Fatal("expected block size error")
	}
}

func TestConcatenateSegments(t *testing.T) {
	dir := t.TempDir()
	var paths []string
	want := []byte{}
	for i, data := range [][]byte{[]byte("one"), []byte("two"), []byte("three")} {
		path := filepath.Join(dir, string(rune('a'+i))+".ts")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
		want = append(want, data...)
	}
	out := filepath.Join(dir, "combined.ts")
	if err := concatenateSegments(paths, out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("combined = %q, want %q", got, want)
	}
}

func TestDownloadSegment(t *testing.T) {
	client := &fakeMediaDoer{status: http.StatusOK, contentType: "video/mp2t", body: "segment-data"}
	router := newTestRouter(client)
	dir := t.TempDir()
	dest := filepath.Join(dir, "000000.ts")
	seg := hlsSegment{Index: 0, URL: "https://c.surrit.com/uuid/360p/video0.jpeg"}
	size, err := downloadSegment(context.Background(), router, seg, dest, &keyCache{media: router, keys: map[string][]byte{}})
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len("segment-data")) {
		t.Fatalf("size = %d", size)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "segment-data" {
		t.Fatalf("content = %q", got)
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Fatalf("part file should not remain: %v", err)
	}
}

func TestRetryableStatus(t *testing.T) {
	for _, code := range []int{403, 408, 425, 429, 500, 503} {
		if !retryableStatus(code) {
			t.Fatalf("status %d should be retryable", code)
		}
	}
	for _, code := range []int{200, 400, 404, 410} {
		if retryableStatus(code) {
			t.Fatalf("status %d should not be retryable", code)
		}
	}
}
