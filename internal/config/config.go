package config

import (
	"fmt"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
)

type CaptureMode string

const (
	CaptureModePhoto CaptureMode = "photo"
	CaptureModeVideo CaptureMode = "video"
	CaptureModeBoth  CaptureMode = "both"
)

type TriggerMode string

const (
	TriggerModeMotion TriggerMode = "motion" // capture on motion detection (default)
	TriggerModeTimed  TriggerMode = "timed"  // capture on a fixed interval
)

// ImageControls holds per-camera image quality settings.
// Nil pointer fields are not passed to the camera tool — the camera uses its
// own default. Non-nil fields are always applied to both preview and capture.
type ImageControls struct {
	// Shared (libcamera + V4L2/ffmpeg eq filter)
	Brightness *float64 `yaml:"brightness"` // -1.0 to 1.0  (default 0.0)
	Contrast   *float64 `yaml:"contrast"`   //  0.0 to 2.0  (default 1.0)
	Saturation *float64 `yaml:"saturation"` //  0.0 to 2.0  (default 1.0)
	Sharpness  *float64 `yaml:"sharpness"`  //  0.0 to 2.0  (default 1.0)

	// libcamera only (ignored for v4l2)
	ShutterUS *int     `yaml:"shutter_us"` // exposure time in µs; nil = auto
	Gain      *float64 `yaml:"gain"`       // analog gain; nil = auto
	EV        *float64 `yaml:"ev"`         // exposure compensation -10 to 10 (default 0.0)
	AWB       string   `yaml:"awb"`        // auto|incandescent|tungsten|fluorescent|indoor|daylight|cloudy
}

type Backend string

const (
	BackendLibcamera Backend = "libcamera"
	BackendV4L2      Backend = "v4l2"
)

var validName = regexp.MustCompile(`^[a-z0-9_-]+$`)

type CameraConfig struct {
	// Model is an optional hint used for validation, autofocus flags, and
	// default capture resolution. libcamera auto-detects the sensor regardless.
	// Values: hq, module2, module3, module3wide, arducam64mp, arducam16mp, usb
	Model string `yaml:"model"`

	// Backend selects the capture pipeline: "libcamera" (CSI cameras) or
	// "v4l2" (USB webcams via ffmpeg).
	Backend Backend `yaml:"backend"`

	// Device is the V4L2 device path used by the v4l2 backend.
	Device string `yaml:"device"`

	// Index is the libcamera camera index passed via --camera <n>.
	// Use 1 for a second CSI camera on a dual-camera setup.
	Index int `yaml:"index"`

	// Preview stream settings (used for motion detection — keep small).
	PreviewWidth   int `yaml:"preview_width"`
	PreviewHeight  int `yaml:"preview_height"`
	Framerate      int `yaml:"framerate"`
	PreviewQuality int `yaml:"preview_quality"` // 1–100 (100=best)

	// Capture resolution for still photos. 0 = use model max.
	CaptureWidth  int `yaml:"capture_width"`
	CaptureHeight int `yaml:"capture_height"`

	// Video capture resolution.
	VideoWidth  int `yaml:"video_width"`
	VideoHeight int `yaml:"video_height"`

	// Zoom is the digital zoom factor (1.0 = full sensor, 2.0 = 2x, etc.).
	Zoom float64 `yaml:"zoom"`

	// Controls holds image quality settings applied to both preview and capture.
	Controls ImageControls `yaml:"controls"`
}

// CameraEntry is a named camera with optional per-camera overrides for the
// global sensitivity/cooldown/capture settings.
type CameraEntry struct {
	Name         string `yaml:"name"` // used in filenames and the web UI
	CameraConfig `yaml:",inline"`

	// Per-camera overrides. Zero value means "use global default".
	Sensitivity          float64     `yaml:"sensitivity"`
	CooldownSecs         int         `yaml:"cooldown_secs"`
	VideoDurationSecs    int         `yaml:"video_duration_secs"`
	CaptureMode          CaptureMode `yaml:"capture_mode"`
	TriggerMode          TriggerMode `yaml:"trigger_mode"`
	CaptureIntervalSecs  int         `yaml:"capture_interval_secs"`
}

// DisplayName returns a human-readable label for the web UI.
func (e CameraEntry) DisplayName() string {
	if e.Model != "" {
		return e.Name + " (" + e.Model + "/" + string(e.Backend) + ")"
	}
	return e.Name + " (" + string(e.Backend) + ")"
}

type Config struct {
	OutputDir         string      `yaml:"output_dir"`
	CaptureMode       CaptureMode `yaml:"capture_mode"`
	Sensitivity       float64     `yaml:"sensitivity"`        // mean pixel diff threshold (0–255)
	CooldownSecs         int         `yaml:"cooldown_secs"`           // min seconds between captures (motion mode)
	VideoDurationSecs    int         `yaml:"video_duration_secs"`
	TriggerMode          TriggerMode `yaml:"trigger_mode"`            // motion (default) or timed
	CaptureIntervalSecs  int         `yaml:"capture_interval_secs"`   // interval for timed mode

	// Multi-camera list. Preferred format.
	Cameras []CameraEntry `yaml:"cameras"`

	// Single-camera backward-compat field. If Cameras is empty and Camera has
	// a backend set, it is migrated into Cameras as a single entry named "cam0".
	Camera CameraConfig `yaml:"camera"`

	HTTPAddr  string `yaml:"http_addr"`
	LogLevel  string `yaml:"log_level"`  // debug, info, warn, error
	LogFormat string `yaml:"log_format"` // text, json
}

// ForCamera returns a copy of cfg with per-camera overrides from entry applied.
// Use this to build the config passed to each Orchestrator.
func (c *Config) ForCamera(entry CameraEntry) *Config {
	out := *c
	out.Camera = entry.CameraConfig
	if entry.Sensitivity != 0 {
		out.Sensitivity = entry.Sensitivity
	}
	if entry.CooldownSecs != 0 {
		out.CooldownSecs = entry.CooldownSecs
	}
	if entry.VideoDurationSecs != 0 {
		out.VideoDurationSecs = entry.VideoDurationSecs
	}
	if entry.CaptureMode != "" {
		out.CaptureMode = entry.CaptureMode
	}
	if entry.TriggerMode != "" {
		out.TriggerMode = entry.TriggerMode
	}
	if entry.CaptureIntervalSecs != 0 {
		out.CaptureIntervalSecs = entry.CaptureIntervalSecs
	}
	return &out
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.applyDefaults()
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.OutputDir == "" {
		c.OutputDir = "./captures"
	}
	if c.CaptureMode == "" {
		c.CaptureMode = CaptureModeBoth
	}
	if c.Sensitivity == 0 {
		c.Sensitivity = 8.0
	}
	if c.CooldownSecs == 0 {
		c.CooldownSecs = 10
	}
	if c.VideoDurationSecs == 0 {
		c.VideoDurationSecs = 10
	}
	if c.TriggerMode == "" {
		c.TriggerMode = TriggerModeMotion
	}
	if c.CaptureIntervalSecs == 0 {
		c.CaptureIntervalSecs = 60
	}
	if c.HTTPAddr == "" {
		c.HTTPAddr = ":8080"
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.LogFormat == "" {
		c.LogFormat = "text"
	}

	// Migrate single-camera config for backward compatibility.
	if len(c.Cameras) == 0 {
		if c.Camera.Backend == "" {
			c.Camera.Backend = BackendLibcamera
		}
		c.Cameras = []CameraEntry{{Name: "cam0", CameraConfig: c.Camera}}
	}

	// Apply per-entry defaults.
	for i := range c.Cameras {
		e := &c.Cameras[i]
		if e.Name == "" {
			e.Name = fmt.Sprintf("cam%d", i)
		}
		if e.Backend == "" {
			e.Backend = BackendLibcamera
		}
		if e.Device == "" {
			e.Device = "/dev/video0"
		}
		if e.PreviewWidth == 0 {
			e.PreviewWidth = 640
		}
		if e.PreviewHeight == 0 {
			e.PreviewHeight = 480
		}
		if e.Framerate == 0 {
			e.Framerate = 5
		}
		if e.PreviewQuality == 0 {
			e.PreviewQuality = 50
		}
		if e.VideoWidth == 0 {
			e.VideoWidth = 1920
		}
		if e.VideoHeight == 0 {
			e.VideoHeight = 1080
		}
		if e.Zoom == 0 {
			e.Zoom = 1.0
		}
	}
}

func (c *Config) Validate() error {
	if c.OutputDir == "" {
		return fmt.Errorf("output_dir is required")
	}
	switch c.CaptureMode {
	case CaptureModePhoto, CaptureModeVideo, CaptureModeBoth:
	default:
		return fmt.Errorf("capture_mode must be photo, video, or both")
	}
	switch c.TriggerMode {
	case TriggerModeMotion, TriggerModeTimed:
	default:
		return fmt.Errorf("trigger_mode must be motion or timed")
	}
	if c.CaptureIntervalSecs < 1 {
		return fmt.Errorf("capture_interval_secs must be >= 1")
	}
	if c.Sensitivity <= 0 {
		return fmt.Errorf("sensitivity must be > 0")
	}
	if len(c.Cameras) == 0 {
		return fmt.Errorf("at least one camera must be configured")
	}
	names := make(map[string]bool)
	for i, e := range c.Cameras {
		if !validName.MatchString(e.Name) {
			return fmt.Errorf("cameras[%d].name %q must match [a-z0-9_-]", i, e.Name)
		}
		if names[e.Name] {
			return fmt.Errorf("duplicate camera name %q", e.Name)
		}
		names[e.Name] = true
		if e.Framerate < 1 {
			return fmt.Errorf("camera %q: framerate must be >= 1", e.Name)
		}
		if e.Zoom < 1.0 {
			return fmt.Errorf("camera %q: zoom must be >= 1.0", e.Name)
		}
		switch e.Backend {
		case BackendLibcamera, BackendV4L2:
		default:
			return fmt.Errorf("camera %q: backend must be libcamera or v4l2", e.Name)
		}
		if e.CaptureMode != "" {
			switch e.CaptureMode {
			case CaptureModePhoto, CaptureModeVideo, CaptureModeBoth:
			default:
				return fmt.Errorf("camera %q: capture_mode must be photo, video, or both", e.Name)
			}
		}
		if e.TriggerMode != "" {
			switch e.TriggerMode {
			case TriggerModeMotion, TriggerModeTimed:
			default:
				return fmt.Errorf("camera %q: trigger_mode must be motion or timed", e.Name)
			}
		}
		if e.CaptureIntervalSecs < 0 {
			return fmt.Errorf("camera %q: capture_interval_secs must be >= 1", e.Name)
		}
	}
	return nil
}
