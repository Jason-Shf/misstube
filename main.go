package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	healthcheck := flag.Bool("healthcheck", false, "check the local health endpoint and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if *healthcheck {
		if err := runHealthcheck(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func runHealthcheck() error {
	target := os.Getenv("MISSTUBE_HEALTHCHECK_URL")
	if target == "" {
		target = "http://127.0.0.1:" + envOrDefault("MISSTUBE_PORT", "8080") + "/api/health"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func run() error {
	cfg, err := loadAppConfig()
	if err != nil {
		return err
	}
	ffmpegPath, err := exec.LookPath(cfg.Ffmpeg)
	if err != nil {
		return fmt.Errorf("ffmpeg not found (%q); install it or set MISSTUBE_FFMPEG", cfg.Ffmpeg)
	}

	mgr, err := NewManager(cfg, version)
	if err != nil {
		return err
	}
	server, err := NewServer(mgr)
	if err != nil {
		mgr.Shutdown()
		return fmt.Errorf("build web server: %w", err)
	}

	settings, _ := mgr.Snapshot()
	slog.Info("misstube starting",
		"version", version,
		"listen", cfg.ListenAddr,
		"download_dir", cfg.DownloadDir,
		"data_dir", cfg.DataDir,
		"proxy", redactProxy(settings.Proxy),
		"auth", cfg.authEnabled(),
		"ffmpeg", ffmpegPath,
	)
	if cfg.MaxSegments > 0 {
		slog.Warn("debug segment limit enabled", "max_segments", cfg.MaxSegments)
	}

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpServer.ListenAndServe()
	}()

	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var serveErr error
	select {
	case <-signalCtx.Done():
		slog.Info("shutdown signal received")
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
			slog.Error("http server stopped", "error", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	mgr.Shutdown()
	return serveErr
}
