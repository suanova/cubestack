// Command cubestack-api serves CubeStack internal APIs. It holds no state
// beyond a per-replica directory cache and owns no Kubernetes writes: every
// request is resolved from the PVC and PV it names (design §7.4).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/suanova/cubestack/fileservice/internal/config"
	"github.com/suanova/cubestack/fileservice/internal/httpapi"
	"github.com/suanova/cubestack/fileservice/internal/kube"
	"github.com/suanova/cubestack/fileservice/internal/resolve"
)

func main() {
	if err := run(); err != nil {
		slog.Error("cubestack-api exited", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := newLogger(cfg.LogLevel)
	slog.SetDefault(log)

	client, err := kube.NewInCluster()
	if err != nil {
		return err
	}

	resolver := resolve.New(client, resolve.ConfigFrom(cfg), resolve.NewCache(cfg.CacheTTL, cfg.CacheSize))
	handler := httpapi.New(resolver, httpapi.Config{
		MountRoot:       cfg.MountRoot,
		PreviewMaxBytes: cfg.PreviewMaxBytes,
		MaxDirEntries:   cfg.MaxDirEntries,
		MaxDirDepth:     cfg.MaxDirDepth,
		MaxZipEntries:   cfg.MaxZipEntries,
		MaxDirScan:      cfg.MaxDirScan,
		MaxConcurrent:   cfg.MaxConcurrent,
		OpTimeout:       cfg.OpTimeout,
		UploadMaxBytes:  cfg.UploadMaxBytes,
		UploadTimeout:   cfg.UploadTimeout,
		TempRetention:   cfg.TempRetention,
		SweepInterval:   cfg.SweepInterval,
	}, log).Handler()

	server := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: handler,
		// A download may legitimately run for minutes, so there is deliberately
		// no WriteTimeout; ReadHeaderTimeout still bounds a stalled client.
		ReadHeaderTimeout: 10 * time.Second,
		// Idle time between requests, not transfer time: an open download is
		// never idle, but an accepted keep-alive connection would otherwise live
		// forever and hold an fd and goroutine.
		IdleTimeout: 60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening",
			"addr", cfg.ListenAddr,
			"mountRoot", cfg.MountRoot,
			"rootPath", cfg.RootPathPrefix,
			"replicasPerPod", 1,
		)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Info("shutting down")
	}

	// In-flight transfers are cut when this deadline passes; a deleted space is
	// not waited for (design §7.4).
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// A transfer still running when the deadline passes is a bounded drain, not a
	// fault: exiting 1 here would make every pod that drains mid-download look
	// crashed.
	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
