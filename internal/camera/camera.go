package camera

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"

	"naturecam/internal/config"
)

// CameraProfile holds per-model sensor metadata used for validation,
// autofocus flags, and default capture resolution. libcamera auto-detects
// the sensor regardless of this value.
type CameraProfile struct {
	Name      string
	MaxWidth  int
	MaxHeight int
	Autofocus bool    // supports --autofocus-mode (Camera Module 3, Arducam 16MP)
	MaxZoom   float64 // practical digital zoom limit
}

// KnownProfiles is the built-in lookup table for supported camera modules.
var KnownProfiles = map[string]CameraProfile{
	"hq":          {Name: "RPi HQ Camera (IMX477)", MaxWidth: 4056, MaxHeight: 3040, Autofocus: false, MaxZoom: 8.0},
	"module2":     {Name: "RPi Camera Module 2 (IMX219)", MaxWidth: 3280, MaxHeight: 2464, Autofocus: false, MaxZoom: 6.0},
	"module3":     {Name: "RPi Camera Module 3 (IMX708)", MaxWidth: 4608, MaxHeight: 2592, Autofocus: true, MaxZoom: 8.0},
	"module3wide": {Name: "RPi Camera Module 3 Wide (IMX708)", MaxWidth: 4608, MaxHeight: 2592, Autofocus: true, MaxZoom: 8.0},
	"arducam64mp": {Name: "Arducam 64MP (OV64A40)", MaxWidth: 9152, MaxHeight: 6944, Autofocus: false, MaxZoom: 16.0},
	"arducam16mp": {Name: "Arducam 16MP (IMX519)", MaxWidth: 4656, MaxHeight: 3496, Autofocus: true, MaxZoom: 10.0},
	"usb":         {Name: "USB Camera (V4L2)", MaxWidth: 1920, MaxHeight: 1080, Autofocus: false, MaxZoom: 4.0},
}

// CameraLock serializes all camera subprocess calls. Both libcamera and V4L2
// require exclusive access to the camera device.
type CameraLock struct {
	mu sync.Mutex
}

func (cl *CameraLock) Acquire() { cl.mu.Lock() }
func (cl *CameraLock) Release() { cl.mu.Unlock() }

// ResolveCaptureDimensions returns the effective still-capture width/height.
// Falls back to model max when config values are 0, or a safe 12MP default
// when the model is unknown.
func ResolveCaptureDimensions(cfg *config.Config) (w, h int) {
	w, h = cfg.Camera.CaptureWidth, cfg.Camera.CaptureHeight
	if w == 0 || h == 0 {
		if p, ok := KnownProfiles[cfg.Camera.Model]; ok {
			return p.MaxWidth, p.MaxHeight
		}
		return 4056, 3040 // safe default (HQ camera resolution)
	}
	return
}

// zoomToROI converts a zoom factor to libcamera --roi flag arguments.
// Returns nil when zoom is 1.0 (full sensor, no crop).
func zoomToROI(zoom float64) []string {
	if zoom <= 1.0 {
		return nil
	}
	w := 1.0 / zoom
	h := 1.0 / zoom
	x := (1.0 - w) / 2.0
	y := (1.0 - h) / 2.0
	return []string{"--roi", fmt.Sprintf("%.6f,%.6f,%.6f,%.6f", x, y, w, h)}
}

// ffmpegZoomFilter returns a -vf crop+scale filter string for ffmpeg.
// Returns "" when zoom is 1.0.
func ffmpegZoomFilter(zoom float64, outW, outH int) string {
	if zoom <= 1.0 {
		return ""
	}
	cropW := int(float64(outW) / zoom)
	cropH := int(float64(outH) / zoom)
	cropX := (outW - cropW) / 2
	cropY := (outH - cropH) / 2
	return fmt.Sprintf("crop=%d:%d:%d:%d,scale=%d:%d", cropW, cropH, cropX, cropY, outW, outH)
}

// ffmpegQuality converts a libcamera-style quality (1–100, 100=best) to an
// ffmpeg -q:v value (2–31, 2=best).
func ffmpegQuality(q int) int {
	if q <= 0 {
		return 31
	}
	if q >= 100 {
		return 2
	}
	return 2 + (100-q)*29/100
}

// libcameraControlArgs appends image quality flags for rpicam-vid / rpicam-still.
func libcameraControlArgs(ic config.ImageControls) []string {
	var args []string
	if ic.Brightness != nil {
		args = append(args, "--brightness", fmt.Sprintf("%.2f", *ic.Brightness))
	}
	if ic.Contrast != nil {
		args = append(args, "--contrast", fmt.Sprintf("%.2f", *ic.Contrast))
	}
	if ic.Saturation != nil {
		args = append(args, "--saturation", fmt.Sprintf("%.2f", *ic.Saturation))
	}
	if ic.Sharpness != nil {
		args = append(args, "--sharpness", fmt.Sprintf("%.2f", *ic.Sharpness))
	}
	if ic.ShutterUS != nil && *ic.ShutterUS > 0 {
		args = append(args, "--shutter", fmt.Sprintf("%d", *ic.ShutterUS))
	}
	if ic.Gain != nil && *ic.Gain > 0 {
		args = append(args, "--gain", fmt.Sprintf("%.2f", *ic.Gain))
	}
	if ic.EV != nil {
		args = append(args, "--ev", fmt.Sprintf("%.1f", *ic.EV))
	}
	if ic.AWB != "" && ic.AWB != "auto" {
		args = append(args, "--awb", ic.AWB)
	}
	return args
}

// ffmpegControlsFilter builds a -vf filter fragment for brightness/contrast/
// saturation/sharpness when any of those controls are set.
// Returns "" when no controls are active.
func ffmpegControlsFilter(ic config.ImageControls) string {
	var filters []string

	var eqParts []string
	if ic.Brightness != nil {
		eqParts = append(eqParts, fmt.Sprintf("brightness=%.2f", *ic.Brightness))
	}
	if ic.Contrast != nil {
		eqParts = append(eqParts, fmt.Sprintf("contrast=%.2f", *ic.Contrast))
	}
	if ic.Saturation != nil {
		eqParts = append(eqParts, fmt.Sprintf("saturation=%.2f", *ic.Saturation))
	}
	if len(eqParts) > 0 {
		filters = append(filters, "eq="+strings.Join(eqParts, ":"))
	}

	if ic.Sharpness != nil {
		// Map 0–2 to unsharp luma_amount −1.5–1.5 (1.0 neutral = 0.0 amount).
		amount := (*ic.Sharpness - 1.0) * 1.5
		filters = append(filters, fmt.Sprintf("unsharp=luma_amount=%.2f", amount))
	}

	return strings.Join(filters, ",")
}

// combineVFFilters joins non-empty ffmpeg -vf filter fragments with commas.
func combineVFFilters(filters ...string) string {
	var parts []string
	for _, f := range filters {
		if f != "" {
			parts = append(parts, f)
		}
	}
	return strings.Join(parts, ",")
}

// StillOptions configures a single still image capture.
type StillOptions struct {
	Width, Height int
	OutputPath    string
	Zoom          float64
	Controls      config.ImageControls
}

// VideoOptions configures a video capture.
type VideoOptions struct {
	Width, Height int
	DurationSecs  int
	OutputPath    string // desired final path (.mp4 or .h264)
	Zoom          float64
	Controls      config.ImageControls
}

// CaptureStill captures a single JPEG image using the configured backend.
func CaptureStill(cfg *config.Config, opts StillOptions) error {
	switch cfg.Camera.Backend {
	case config.BackendV4L2:
		return captureStillV4L2(cfg, opts)
	case config.BackendMJPEG:
		return captureStillMJPEG(cfg, opts)
	default:
		return captureStillLibcamera(cfg, opts)
	}
}

// stillWarmupMS is how long rpicam-still settles exposure before the photo.
// Its default is 5000, long enough for the subject to leave.
const stillWarmupMS = 1000

func captureStillLibcamera(cfg *config.Config, opts StillOptions) error {
	return runCmd("rpicam-still", stillLibcameraArgs(cfg, opts)...)
}

func stillLibcameraArgs(cfg *config.Config, opts StillOptions) []string {
	args := []string{
		"--camera", fmt.Sprintf("%d", cfg.Camera.Index),
		"--width", fmt.Sprintf("%d", opts.Width),
		"--height", fmt.Sprintf("%d", opts.Height),
		"--nopreview",
		"-o", opts.OutputPath,
	}
	if p, ok := KnownProfiles[cfg.Camera.Model]; ok && p.Autofocus {
		// Keep the default warm-up: the lens needs time to focus.
		args = append(args, "--autofocus-mode", "auto")
	} else {
		args = append(args, "-t", fmt.Sprintf("%d", stillWarmupMS))
	}
	args = append(args, zoomToROI(opts.Zoom)...)
	return append(args, libcameraControlArgs(opts.Controls)...)
}

func captureStillV4L2(cfg *config.Config, opts StillOptions) error {
	args := []string{
		"-loglevel", "error",
		"-f", "v4l2",
		"-input_format", "mjpeg",
		"-video_size", fmt.Sprintf("%dx%d", opts.Width, opts.Height),
		"-i", cfg.Camera.Device,
		"-frames:v", "1",
	}
	if vf := combineVFFilters(ffmpegZoomFilter(opts.Zoom, opts.Width, opts.Height), ffmpegControlsFilter(opts.Controls)); vf != "" {
		args = append(args, "-vf", vf)
	}
	args = append(args, "-y", opts.OutputPath)
	return runCmd("ffmpeg", args...)
}

// CaptureVideo records a video clip using the configured backend.
// Returns the path to the final output file (may differ when H264→MP4 conversion occurs).
func CaptureVideo(cfg *config.Config, opts VideoOptions) (string, error) {
	switch cfg.Camera.Backend {
	case config.BackendV4L2:
		return captureVideoV4L2(cfg, opts)
	case config.BackendMJPEG:
		return captureVideoMJPEG(cfg, opts)
	default:
		return captureVideoLibcamera(cfg, opts)
	}
}

func captureVideoLibcamera(cfg *config.Config, opts VideoOptions) (string, error) {
	h264Path := opts.OutputPath + ".h264"
	args := []string{
		"--camera", fmt.Sprintf("%d", cfg.Camera.Index),
		"--width", fmt.Sprintf("%d", opts.Width),
		"--height", fmt.Sprintf("%d", opts.Height),
		"--framerate", "30",
		"-t", fmt.Sprintf("%d", opts.DurationSecs*1000),
		"--codec", "h264",
		"-o", h264Path,
		"--nopreview",
	}
	if p, ok := KnownProfiles[cfg.Camera.Model]; ok && p.Autofocus {
		args = append(args, "--autofocus-mode", "continuous")
	}
	args = append(args, zoomToROI(opts.Zoom)...)
	args = append(args, libcameraControlArgs(opts.Controls)...)
	if err := runCmd("rpicam-vid", args...); err != nil {
		return "", err
	}
	// Wrap in MP4 container for browser playback.
	if err := runCmd("ffmpeg", "-loglevel", "error", "-i", h264Path, "-c", "copy", "-y", opts.OutputPath); err != nil {
		// ffmpeg not available — return raw H264 path.
		return h264Path, nil
	}
	os.Remove(h264Path)
	return opts.OutputPath, nil
}

func captureVideoV4L2(cfg *config.Config, opts VideoOptions) (string, error) {
	args := []string{
		"-loglevel", "error",
		"-f", "v4l2",
		"-input_format", "mjpeg",
		"-framerate", "30",
		"-video_size", fmt.Sprintf("%dx%d", opts.Width, opts.Height),
		"-i", cfg.Camera.Device,
		"-t", fmt.Sprintf("%d", opts.DurationSecs),
	}
	if vf := combineVFFilters(ffmpegZoomFilter(opts.Zoom, opts.Width, opts.Height), ffmpegControlsFilter(opts.Controls)); vf != "" {
		args = append(args, "-vf", vf)
	}
	// Webcams often send 4:2:2 MJPEG; browsers only play 4:2:0 H.264.
	args = append(args, "-pix_fmt", "yuv420p", "-y", opts.OutputPath)
	return opts.OutputPath, runCmd("ffmpeg", args...)
}

func captureStillMJPEG(cfg *config.Config, opts StillOptions) error {
	args := []string{
		"-loglevel", "error",
		"-i", cfg.Camera.URL,
		"-frames:v", "1",
	}
	if vf := combineVFFilters(ffmpegZoomFilter(opts.Zoom, opts.Width, opts.Height), ffmpegControlsFilter(opts.Controls)); vf != "" {
		args = append(args, "-vf", vf)
	}
	args = append(args, "-y", opts.OutputPath)
	return runCmd("ffmpeg", args...)
}

func captureVideoMJPEG(cfg *config.Config, opts VideoOptions) (string, error) {
	args := []string{
		"-loglevel", "error",
		"-i", cfg.Camera.URL,
		"-t", fmt.Sprintf("%d", opts.DurationSecs),
		"-c:v", "libx264",
		"-preset", "fast",
	}
	if vf := combineVFFilters(ffmpegZoomFilter(opts.Zoom, opts.Width, opts.Height), ffmpegControlsFilter(opts.Controls)); vf != "" {
		args = append(args, "-vf", vf)
	}
	// Webcams often send 4:2:2 MJPEG; browsers only play 4:2:0 H.264.
	args = append(args, "-pix_fmt", "yuv420p", "-y", opts.OutputPath)
	return opts.OutputPath, runCmd("ffmpeg", args...)
}

// PreviewStream wraps an active preview stream regardless of backend.
// Call Stop() to shut it down; Pipe() returns the MJPEG byte stream.
type PreviewStream struct {
	pipe    io.ReadCloser
	cleanup func()      // backend-specific teardown (SIGTERM+Wait or HTTP cancel)
	stderr  *tailBuffer // nil for backends without a subprocess
}

// ErrorOutput returns the end of the camera tool's error output. Call after
// Stop, which waits for all output to arrive.
func (ps *PreviewStream) ErrorOutput() string {
	if ps.stderr == nil {
		return ""
	}
	return ps.stderr.String()
}

// Pipe returns the MJPEG byte stream for reading.
func (ps *PreviewStream) Pipe() io.ReadCloser { return ps.pipe }

// Stop shuts down the preview stream.
func (ps *PreviewStream) Stop() {
	if ps.cleanup != nil {
		ps.cleanup()
	}
	ps.pipe.Close()
}

// StartPreviewStream starts a low-framerate MJPEG stream for motion detection.
func StartPreviewStream(cfg *config.Config, zoom float64, controls config.ImageControls) (*PreviewStream, error) {
	switch cfg.Camera.Backend {
	case config.BackendV4L2:
		return startPreviewV4L2(cfg, zoom, controls)
	case config.BackendMJPEG:
		return startPreviewMJPEG(cfg)
	default:
		return startPreviewLibcamera(cfg, zoom, controls)
	}
}

func startPreviewLibcamera(cfg *config.Config, zoom float64, controls config.ImageControls) (*PreviewStream, error) {
	args := []string{
		"--verbose", "0", // errors only; the default logs every frame
		"--camera", fmt.Sprintf("%d", cfg.Camera.Index),
		"--codec", "mjpeg",
		"--width", fmt.Sprintf("%d", cfg.Camera.PreviewWidth),
		"--height", fmt.Sprintf("%d", cfg.Camera.PreviewHeight),
		"--framerate", fmt.Sprintf("%d", cfg.Camera.Framerate),
		"--quality", fmt.Sprintf("%d", cfg.Camera.PreviewQuality),
		"-t", "0",
		"-o", "-",
		"--nopreview",
	}
	args = append(args, zoomToROI(zoom)...)
	args = append(args, libcameraControlArgs(controls)...)
	return startStreamCmd("rpicam-vid", args...)
}

func startPreviewV4L2(cfg *config.Config, zoom float64, controls config.ImageControls) (*PreviewStream, error) {
	args := []string{
		"-loglevel", "error",
		"-f", "v4l2",
		"-framerate", fmt.Sprintf("%d", cfg.Camera.Framerate),
		"-video_size", fmt.Sprintf("%dx%d", cfg.Camera.PreviewWidth, cfg.Camera.PreviewHeight),
		"-i", cfg.Camera.Device,
	}
	if vf := combineVFFilters(
		ffmpegZoomFilter(zoom, cfg.Camera.PreviewWidth, cfg.Camera.PreviewHeight),
		ffmpegControlsFilter(controls),
	); vf != "" {
		args = append(args, "-vf", vf)
	}
	args = append(args,
		"-f", "mjpeg",
		"-q:v", fmt.Sprintf("%d", ffmpegQuality(cfg.Camera.PreviewQuality)),
		"pipe:1",
	)
	return startStreamCmd("ffmpeg", args...)
}

func startPreviewMJPEG(cfg *config.Config) (*PreviewStream, error) {
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Camera.URL, nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("mjpeg preview request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("mjpeg preview connect: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("mjpeg preview: server returned %s", resp.Status)
	}
	return &PreviewStream{
		pipe:    resp.Body,
		cleanup: cancel,
	}, nil
}

func startStreamCmd(name string, args ...string) (*PreviewStream, error) {
	cmd := exec.Command(name, args...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr := &tailBuffer{max: 2048}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	return &PreviewStream{
		pipe:   pipe,
		stderr: stderr,
		cleanup: func() {
			if cmd.Process != nil {
				cmd.Process.Signal(syscall.SIGTERM)
			}
			cmd.Wait()
		},
	}, nil
}

func runCmd(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s failed: %w\n%s", name, err, out)
	}
	return nil
}
