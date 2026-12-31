package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProxyRetainsAuthenticationErrorsWithoutLeakingCredentials(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "example.com:443" {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
		}
		if r.Header.Get("Proxy-Authorization") == "" {
			t.Error("proxy authorization not sent")
		}
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	proxyURL := strings.Replace(proxy.URL, "://", "://user:sensitive@", 1)
	if err := probeProxy(ctx, proxyURL, "https://example.com/"); !errors.Is(err, errProxyAuthRequired) || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("unexpected proxy authentication result: %v", err)
	}
}

func TestProxyProbeDoesNotFollowRedirect(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/test" {
			t.Error("unexpected redirected request")
		}
		w.Header().Set("Location", "http://example.com/redirect")
		w.WriteHeader(http.StatusFound)
	}))
	defer proxy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := probeProxy(ctx, proxy.URL, "http://example.com/test"); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("probe result = %v, want an HTTP 302 error", err)
	}
}

func TestProxyProbeDeadline(t *testing.T) {
	release := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer proxy.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := probeProxy(ctx, proxy.URL, "https://example.com/"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probe result = %v, want deadline exceeded", err)
	}
}

func TestSOCKSProxyProbe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		exchange := func(expect, response string) bool {
			b := make([]byte, len(expect))
			if _, err := io.ReadFull(conn, b); err != nil || string(b) != expect {
				t.Errorf("unexpected SOCKS message %q: %v", b, err)
				return false
			}
			if _, err := io.WriteString(conn, response); err != nil {
				t.Error(err)
				return false
			}
			return true
		}
		if !exchange("\x05\x01\x00", "\x05\x00") ||
			!exchange("\x05\x01\x00\x03\x0bexample.com\x00\x50", "\x05\x00\x00\x01\x7f\x00\x00\x01\x00\x50") {
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil || req.Method != http.MethodHead || req.Host != "example.com" {
			t.Errorf("unexpected tunneled request: %v (%v)", req, err)
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = probeProxy(ctx, "socks5h://"+ln.Addr().String(), "http://example.com/")
	_ = ln.Close()
	<-done
	if err != nil {
		t.Fatal(err)
	}
}
