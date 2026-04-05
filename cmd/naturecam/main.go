package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"naturecam/internal/camera"
	"naturecam/internal/capture"
	"naturecam/internal/config"
	"naturecam/internal/motion"
	"naturecam/internal/server"
)

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "invalid config: %v\n", err)
		os.Exit(1)
	}

	logger := setupLogger(cfg)

	if err := os.MkdirAll(cfg.OutputDir, 0755); err != nil {
		logger.Error("create output directory", "path", cfg.OutputDir, "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var wg sync.WaitGroup
	cameras := make(map[string]server.CameraController, len(cfg.Cameras))

	for _, entry := range cfg.Cameras {
		camCfg := cfg.ForCamera(entry)

		if p, ok := camera.KnownProfiles[entry.Model]; ok {
			logger.Info("camera ready",
				"name", entry.Name,
				"sensor", p.Name,
				"backend", entry.Backend,
				"max_res", fmt.Sprintf("%dx%d", p.MaxWidth, p.MaxHeight),
				"autofocus", p.Autofocus,
			)
		} else {
			logger.Info("camera ready",
				"name", entry.Name,
				"backend", entry.Backend,
			)
		}

		camLock := &camera.CameraLock{}
		detector := motion.NewDetector(
			camCfg.Sensitivity,
			time.Duration(camCfg.CooldownSecs)*time.Second,
			logger,
		)
		orch := capture.NewOrchestrator(camCfg, entry.Name, camLock, detector, logger)
		cameras[entry.Name] = orch

		wg.Add(1)
		go func(o *capture.Orchestrator) {
			defer wg.Done()
			if err := o.Run(ctx); err != nil && ctx.Err() == nil {
				logger.Error("orchestrator error", "err", err)
			}
		}(orch)
	}

	srv := server.New(cfg, logger, cameras)
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := srv.Start(ctx); err != nil && ctx.Err() == nil {
			logger.Error("http server error", "err", err)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down...")
	wg.Wait()
	logger.Info("stopped")
}

func setupLogger(cfg *config.Config) *slog.Logger {
	var level slog.Level
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	var handler slog.Handler
	if cfg.LogFormat == "json" {
		handler = slog.NewJSONHandler(os.Stdout, opts)
	} else {
		handler = slog.NewTextHandler(os.Stdout, opts)
	}
	return slog.New(handler)
}
