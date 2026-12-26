package capture

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"naturecam/internal/camera"
	"naturecam/internal/config"
	"naturecam/internal/mjpeg"
	"naturecam/internal/motion"
	"naturecam/internal/storage"
)

type stopReason int

const (
	stopReasonMotion        stopReason = iota
	stopReasonZoom                     // live zoom change requested
	stopReasonContext                   // ctx cancelled
	stopReasonPipeEOF                  // preview pipe closed unexpectedly
	stopReasonManualCapture             // manual snapshot requested via API
	stopReasonTimed                     // timed interval elapsed
	stopReasonDisabled                  // camera toggled off at runtime
	stopReasonSchedule                  // outside operating schedule
)

// FrameBroadcaster fans out preview frames to HTTP streaming subscribers.
type FrameBroadcaster struct {
	mu   sync.Mutex
	subs map[chan []byte]struct{}
}

func newFrameBroadcaster() *FrameBroadcaster {
	return &FrameBroadcaster{subs: make(map[chan []byte]struct{})}
}

func (fb *FrameBroadcaster) publish(frame []byte) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for ch := range fb.subs {
		select {
		case ch <- frame:
		default: // slow subscriber; skip frame
		}
	}
}

// Subscribe registers a new subscriber and returns its channel.
func (fb *FrameBroadcaster) Subscribe() chan []byte {
	ch := make(chan []byte, 4)
	fb.mu.Lock()
	fb.subs[ch] = struct{}{}
	fb.mu.Unlock()
	return ch
}

// Unsubscribe removes a subscriber channel.
func (fb *FrameBroadcaster) Unsubscribe(ch chan []byte) {
	fb.mu.Lock()
	delete(fb.subs, ch)
	fb.mu.Unlock()
}

// Orchestrator manages the camera lifecycle: preview stream → motion
// detection → capture → restart preview.
type Orchestrator struct {
	cfg              *config.Config
	cameraName       string
	camLock          *camera.CameraLock
	detector         *motion.Detector
	logger           *slog.Logger
	zoomBits         atomic.Uint64                    // float64 stored as bit pattern
	timerStartAt     atomic.Int64                     // unix nano when current timed interval started; 0 if not running
	controls         atomic.Pointer[config.ImageControls]
	zone             atomic.Pointer[[]float64] // detection zone in percent; empty = whole picture
	enabled          atomic.Bool
	schedule         *config.ScheduleWindow // nil = no schedule (always active)
	restartPreviewCh chan struct{}
	snapshotCh       chan struct{}
	disableCh        chan struct{} // buffered 1; pulsed to interrupt processFrames when disabled
	broadcaster      *FrameBroadcaster
}

// NewOrchestrator creates an Orchestrator for a single named camera.
// cameraName is embedded in output filenames (e.g. "garden" → "20260330_143512_garden_photo.jpg").
func NewOrchestrator(cfg *config.Config, cameraName string, camLock *camera.CameraLock, detector *motion.Detector, logger *slog.Logger) *Orchestrator {
	o := &Orchestrator{
		cfg:              cfg,
		cameraName:       cameraName,
		camLock:          camLock,
		detector:         detector,
		logger:           logger.With("camera", cameraName),
		restartPreviewCh: make(chan struct{}, 1),
		snapshotCh:       make(chan struct{}, 1),
		disableCh:        make(chan struct{}, 1),
		broadcaster:      newFrameBroadcaster(),
	}
	o.enabled.Store(true)
	if sw, ok, err := config.ParseSchedule(cfg.Camera.Schedule); ok {
		o.schedule = &sw
	} else if err != nil {
		logger.Warn("invalid schedule; ignoring", "camera", cameraName, "err", err)
	}
	o.zoomBits.Store(math.Float64bits(cfg.Camera.Zoom))
	ic := cfg.Camera.Controls
	o.controls.Store(&ic)
	zone := cfg.Camera.DetectZone
	o.zone.Store(&zone)
	return o
}

// GetZoom returns the current zoom level.
func (o *Orchestrator) GetZoom() float64 {
	return math.Float64frombits(o.zoomBits.Load())
}

// SetZoom updates the zoom level and triggers a preview restart.
func (o *Orchestrator) SetZoom(z float64) error {
	if z < 1.0 {
		return fmt.Errorf("zoom must be >= 1.0")
	}
	o.zoomBits.Store(math.Float64bits(z))
	select {
	case o.restartPreviewCh <- struct{}{}:
	default: // restart already pending; will pick up the latest zoom
	}
	return nil
}

// GetControls returns the current image controls.
func (o *Orchestrator) GetControls() config.ImageControls {
	if p := o.controls.Load(); p != nil {
		return *p
	}
	return config.ImageControls{}
}

// SetControls stores new image controls and triggers a preview restart so the
// live stream reflects the change immediately.
func (o *Orchestrator) SetControls(ic config.ImageControls) {
	o.controls.Store(&ic)
	select {
	case o.restartPreviewCh <- struct{}{}:
	default:
	}
}

// GetZone returns the detection zone; empty means the whole picture.
func (o *Orchestrator) GetZone() []float64 { return *o.zone.Load() }

// SetZone changes the detection zone and restarts the preview to apply it.
// zone must have passed config.ValidateZone.
func (o *Orchestrator) SetZone(zone []float64) {
	o.zone.Store(&zone)
	select {
	case o.restartPreviewCh <- struct{}{}:
	default:
	}
}

// MotionStatus returns recent motion scores.
func (o *Orchestrator) MotionStatus() motion.Status { return o.detector.Status() }

// Subscribe registers an HTTP streaming subscriber to receive preview frames.
func (o *Orchestrator) Subscribe() chan []byte { return o.broadcaster.Subscribe() }

// Unsubscribe removes an HTTP streaming subscriber.
func (o *Orchestrator) Unsubscribe(ch chan []byte) { o.broadcaster.Unsubscribe(ch) }

// TriggerFocus restarts the preview stream to re-trigger autofocus.
// Returns an error if the camera model does not support autofocus.
func (o *Orchestrator) TriggerFocus() error {
	p, ok := camera.KnownProfiles[o.cfg.Camera.Model]
	if !ok || !p.Autofocus {
		return fmt.Errorf("camera %s (%s) does not support autofocus", o.cameraName, o.cfg.Camera.Model)
	}
	select {
	case o.restartPreviewCh <- struct{}{}:
	default:
	}
	return nil
}

// TimeUntilCapture returns the time remaining until the next timed capture and
// true. Returns (0, false) if the camera is not in timed mode or the timer is
// not yet running.
func (o *Orchestrator) TimeUntilCapture() (time.Duration, bool) {
	if o.cfg.TriggerMode != config.TriggerModeTimed {
		return 0, false
	}
	startNano := o.timerStartAt.Load()
	if startNano == 0 {
		return 0, false
	}
	elapsed := time.Since(time.Unix(0, startNano))
	interval := time.Duration(o.cfg.CaptureIntervalSecs) * time.Second
	remaining := interval - elapsed
	if remaining < 0 {
		remaining = 0
	}
	return remaining, true
}

// TriggerCapture requests an immediate capture without waiting for motion.
func (o *Orchestrator) TriggerCapture() error {
	select {
	case o.snapshotCh <- struct{}{}:
	default: // capture already pending
	}
	return nil
}

// IsEnabled reports whether the camera is currently active.
func (o *Orchestrator) IsEnabled() bool { return o.enabled.Load() }

// inSchedule reports whether the current time is within the camera's operating schedule.
// Returns true when no schedule is configured.
func (o *Orchestrator) inSchedule() bool {
	if o.schedule == nil {
		return true
	}
	return o.schedule.Active(time.Now())
}

// Schedule returns the raw schedule string (empty if none).
func (o *Orchestrator) Schedule() string { return o.cfg.Camera.Schedule }

// SetEnabled enables or disables the camera at runtime.
// Disabling stops the preview stream immediately; enabling restarts it.
func (o *Orchestrator) SetEnabled(v bool) {
	o.enabled.Store(v)
	if !v {
		select {
		case o.disableCh <- struct{}{}:
		default:
		}
	} else {
		select {
		case o.restartPreviewCh <- struct{}{}:
		default:
		}
	}
}

// Run starts the main event loop. Blocks until ctx is cancelled.
func (o *Orchestrator) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		if !o.enabled.Load() {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		if !o.inSchedule() {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Minute):
			}
			continue
		}
		if err := o.runPreviewCycle(ctx); err != nil {
			o.logger.Error("preview cycle error", "err", err)
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
				return nil
			}
		}
	}
	return nil
}

// runPreviewCycle starts the preview, processes frames until an event fires,
// handles it, then returns so Run can restart the cycle.
func (o *Orchestrator) runPreviewCycle(ctx context.Context) error {
	zoom := o.GetZoom()
	controls := o.GetControls()
	var zone motion.Zone
	if z := o.GetZone(); len(z) == 4 {
		zone = motion.Zone{Left: z[0], Top: z[1], Width: z[2], Height: z[3]}
	}
	o.detector.SetZone(zone)
	o.logger.Info("starting preview stream", "zoom", zoom, "zone", o.GetZone(), "backend", o.cfg.Camera.Backend)

	stream, err := camera.StartPreviewStream(o.cfg, zoom, controls)
	if err != nil {
		return fmt.Errorf("start preview: %w", err)
	}

	pumpCtx, pumpCancel := context.WithCancel(ctx)
	frameCh := make(chan []byte, 2)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		o.pumpFrames(pumpCtx, stream.Pipe(), frameCh)
	}()

	reason := o.processFrames(ctx, frameCh)

	// Stop the preview stream.
	pumpCancel()
	stream.Stop()
	wg.Wait()

	// Drain any queued events and reset detector state to avoid false positives
	// on the first frame after restart.
	for len(o.detector.Events) > 0 {
		<-o.detector.Events
	}
	o.detector.Reset()

	// V4L2 kernel drivers can take a moment to fully release the device after
	// the preview process exits. Without this delay, VIDIOC_STREAMON fails with
	// "Protocol error" when the capture command opens the same device immediately.
	if o.cfg.Camera.Backend == config.BackendV4L2 {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-ctx.Done():
			return nil
		}
	}

	switch reason {
	case stopReasonContext:
		return nil
	case stopReasonMotion:
		o.handleCapture(ctx)
	case stopReasonManualCapture:
		o.logger.Info("manual snapshot requested")
		o.handleCapture(ctx)
	case stopReasonTimed:
		o.logger.Info("timed capture interval elapsed")
		o.handleCapture(ctx)
	case stopReasonZoom:
		// Preview will restart with the new zoom on the next cycle.
	case stopReasonDisabled:
		o.logger.Info("camera disabled; pausing")
	case stopReasonSchedule:
		o.logger.Info("outside operating schedule; pausing")
	case stopReasonPipeEOF:
		o.logger.Warn("preview stream closed unexpectedly; restarting", "output", stream.ErrorOutput())
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
		}
	}
	return nil
}

// pumpFrames reads MJPEG frames from pipe and sends them to frameCh.
// Exits when the pipe closes or ctx is cancelled.
func (o *Orchestrator) pumpFrames(ctx context.Context, pipe io.ReadCloser, frameCh chan<- []byte) {
	defer close(frameCh)
	reader := mjpeg.NewReader(pipe)
	for {
		frame, err := reader.Next()
		if err != nil {
			return
		}
		o.broadcaster.publish(frame.Data)
		select {
		case frameCh <- frame.Data:
		case <-ctx.Done():
			return
		}
	}
}

// processFrames reads frames and runs motion detection until a stop condition.
// In timed mode, motion detection is skipped and a ticker fires captures instead.
func (o *Orchestrator) processFrames(ctx context.Context, frameCh <-chan []byte) stopReason {
	timed := o.cfg.TriggerMode == config.TriggerModeTimed
	var tickC <-chan time.Time
	if timed {
		o.timerStartAt.Store(time.Now().UnixNano())
		defer o.timerStartAt.Store(0)
		ticker := time.NewTicker(time.Duration(o.cfg.CaptureIntervalSecs) * time.Second)
		defer ticker.Stop()
		tickC = ticker.C
	}
	// Check schedule every minute so the preview stops promptly when the window closes.
	var schedC <-chan time.Time
	if o.schedule != nil {
		sched := time.NewTicker(time.Minute)
		defer sched.Stop()
		schedC = sched.C
	}
	for {
		select {
		case <-ctx.Done():
			return stopReasonContext
		case <-o.disableCh:
			return stopReasonDisabled
		case <-schedC:
			if !o.inSchedule() {
				return stopReasonSchedule
			}
		case <-o.restartPreviewCh:
			return stopReasonZoom
		case <-o.snapshotCh:
			return stopReasonManualCapture
		case <-tickC:
			return stopReasonTimed
		case frame, ok := <-frameCh:
			if !ok {
				return stopReasonPipeEOF
			}
			if !timed {
				if err := o.detector.ProcessFrame(frame); err != nil {
					o.logger.Warn("process frame", "err", err)
				}
			}
		case evt := <-o.detector.Events:
			o.logger.Info("motion detected", "mean_diff", fmt.Sprintf("%.2f", evt.MeanDiff))
			return stopReasonMotion
		}
	}
}

// handleCapture acquires the camera lock and performs the configured capture(s).
func (o *Orchestrator) handleCapture(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	o.camLock.Acquire()
	defer o.camLock.Release()
	defer o.detector.CaptureDone()
	defer o.prune()

	timestamp := time.Now().Format("20060102_150405") + "_" + o.cameraName
	zoom := o.GetZoom()
	captureW, captureH := camera.ResolveCaptureDimensions(o.cfg)

	switch o.cfg.CaptureMode {
	case config.CaptureModePhoto:
		o.capturePhoto(ctx, timestamp, captureW, captureH, zoom)
	case config.CaptureModeVideo:
		o.captureVideo(ctx, timestamp, zoom)
	case config.CaptureModeBoth:
		o.capturePhoto(ctx, timestamp, captureW, captureH, zoom)
		o.captureVideo(ctx, timestamp, zoom)
	}
}

// prune enforces max_storage_mb by deleting the oldest captures.
func (o *Orchestrator) prune() {
	deleted, err := storage.Prune(o.cfg.OutputDir, int64(o.cfg.MaxStorageMB)<<20)
	if err != nil {
		o.logger.Error("storage limit cleanup failed", "err", err)
	}
	if len(deleted) > 0 {
		o.logger.Info("storage limit reached; deleted oldest captures", "count", len(deleted))
	}
}

func (o *Orchestrator) capturePhoto(ctx context.Context, timestamp string, w, h int, zoom float64) {
	if ctx.Err() != nil {
		return
	}
	path := filepath.Join(o.cfg.OutputDir, timestamp+"_photo.jpg")
	o.logger.Info("capturing photo", "path", path, "width", w, "height", h)
	if err := camera.CaptureStill(o.cfg, camera.StillOptions{
		Width: w, Height: h, OutputPath: path, Zoom: zoom, Controls: o.GetControls(),
	}); err != nil {
		o.logger.Error("photo capture failed", "err", err)
		return
	}
	o.logger.Info("photo saved", "path", path)
}

func (o *Orchestrator) captureVideo(ctx context.Context, timestamp string, zoom float64) {
	if ctx.Err() != nil {
		return
	}
	path := filepath.Join(o.cfg.OutputDir, timestamp+"_video.mp4")
	o.logger.Info("capturing video", "path", path, "duration_secs", o.cfg.VideoDurationSecs)
	outPath, err := camera.CaptureVideo(o.cfg, camera.VideoOptions{
		Width:        o.cfg.Camera.VideoWidth,
		Height:       o.cfg.Camera.VideoHeight,
		DurationSecs: o.cfg.VideoDurationSecs,
		OutputPath:   path,
		Zoom:         zoom,
		Controls:     o.GetControls(),
	})
	if err != nil {
		o.logger.Error("video capture failed", "err", err)
		return
	}
	o.logger.Info("video saved", "path", outPath)
}
