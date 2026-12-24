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

	// Top-level context: cancelled only by SIGINT/SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	for ctx.Err() == nil {
		reloaded, err := run(ctx, *cfgPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
			os.Exit(1)
		}
		if !reloaded {
			break
		}
	}
}

// run loads config, starts all cameras and the HTTP server, and blocks until
// either ctx is cancelled (returns false) or a config reload is requested
// (returns true). The caller loops on true to restart with fresh config.
func run(ctx context.Context, cfgPath string) (reloaded bool, err error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return false, fmt.Errorf("load config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return false, fmt.Errorf("invalid config: %w", err)
	}

	logger := setupLogger(cfg)

	if err := os.MkdirAll(cfg.OutputDir, 0755); err != nil {
		return false, fmt.Errorf("create output directory %s: %w", cfg.OutputDir, err)
	}

	// Inner context: cancelled either by the parent (SIGTERM) or by a reload.
	innerCtx, innerCancel := context.WithCancel(ctx)
	defer innerCancel()

	reloadCh := make(chan struct{}, 1)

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
		if z := entry.DetectZone; len(z) == 4 {
			detector.SetZone(motion.Zone{Left: z[0], Top: z[1], Width: z[2], Height: z[3]})
			logger.Info("detection zone set", "name", entry.Name, "zone", z)
		}
		orch := capture.NewOrchestrator(camCfg, entry.Name, camLock, detector, logger)
		if !entry.IsEnabled() {
			orch.SetEnabled(false)
		}
		cameras[entry.Name] = orch

		wg.Add(1)
		go func(o *capture.Orchestrator) {
			defer wg.Done()
			if err := o.Run(innerCtx); err != nil && innerCtx.Err() == nil {
				logger.Error("orchestrator error", "err", err)
			}
		}(orch)
	}

	srv := server.New(cfg, cfgPath, logger, cameras, reloadCh)
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := srv.Start(innerCtx); err != nil && innerCtx.Err() == nil {
			logger.Error("http server error", "err", err)
		}
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down...")
		wg.Wait()
		logger.Info("stopped")
		return false, nil

	case <-reloadCh:
		logger.Info("config reload requested; restarting...")
		// Brief pause so the HTTP response flushes before we shut the server down.
		time.Sleep(300 * time.Millisecond)
		innerCancel()
		wg.Wait()
		logger.Info("reload complete")
		return true, nil
	}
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
