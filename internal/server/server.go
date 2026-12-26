package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"naturecam/internal/camera"
	"naturecam/internal/config"
	"naturecam/internal/motion"
	"naturecam/internal/storage"
)

// CameraController is implemented by capture.Orchestrator.
type CameraController interface {
	GetZoom() float64
	SetZoom(float64) error
	Subscribe() chan []byte
	Unsubscribe(chan []byte)
	TriggerFocus() error
	TriggerCapture() error
	TimeUntilCapture() (time.Duration, bool)
	GetControls() config.ImageControls
	SetControls(config.ImageControls)
	IsEnabled() bool
	SetEnabled(bool)
	Schedule() string
	GetZone() []float64
	SetZone([]float64)
	MotionStatus() motion.Status
}

// CaptureInfo describes a single capture file for the JSON API.
type CaptureInfo struct {
	Filename  string    `json:"filename"`
	SizeBytes int64     `json:"size_bytes"`
	CreatedAt time.Time `json:"created_at"`
	Type      string    `json:"type"`   // "photo" or "video"
	Camera    string    `json:"camera"` // camera name parsed from filename; "" for old files
	URL       string    `json:"url"`
	ViewURL   string    `json:"view_url"`
}

// CameraStatus is returned by GET /api/cameras.
type CameraStatus struct {
	Name                string  `json:"name"`
	Model               string  `json:"model"`
	Backend             string  `json:"backend"`
	Zoom                float64 `json:"zoom"`
	Autofocus           bool    `json:"autofocus"`
	TriggerMode         string  `json:"trigger_mode"`
	CaptureIntervalSecs int     `json:"capture_interval_secs"`
	NextCaptureSecs     float64 `json:"next_capture_secs"` // -1 if not timed or timer not running
	Enabled             bool    `json:"enabled"`
	DetectZone          []float64 `json:"detect_zone,omitempty"` // [left, top, width, height] in percent
	Schedule            string  `json:"schedule"`      // empty = no schedule
	ScheduleActive      bool    `json:"schedule_active"` // true if currently within schedule window
}

// Server serves the web gallery and REST API.
type Server struct {
	cfg        *config.Config
	configPath string
	configMu   sync.Mutex // serialises writes to the config file
	password   string // empty = no login; config editing and deletion are off
	logger     *slog.Logger
	cameras    map[string]CameraController // keyed by camera name
	mux        *http.ServeMux
	reloadCh   chan<- struct{} // send to trigger an in-process config reload
}

// New creates a Server. cameras maps camera names to their CameraControllers.
// configPath is the path to the YAML config file, used by the config editor.
// reloadCh is signalled when the config editor saves a valid config.
func New(cfg *config.Config, configPath string, logger *slog.Logger, cameras map[string]CameraController, reloadCh chan<- struct{}) *Server {
	s := &Server{cfg: cfg, configPath: configPath, password: os.Getenv(PasswordEnv), logger: logger, cameras: cameras, mux: http.NewServeMux(), reloadCh: reloadCh}
	s.registerRoutes()
	return s
}

// Start begins serving HTTP. Blocks until ctx is cancelled, then shuts down gracefully.
func (s *Server) Start(ctx context.Context) error {
	srv := &http.Server{Addr: s.cfg.HTTPAddr, Handler: s.secure(s.mux), ReadHeaderTimeout: 10 * time.Second}
	if s.password == "" {
		s.logger.Warn("no web password set; config editing and deletion are disabled", "env", PasswordEnv)
	}
	s.logger.Info("http server listening", "addr", s.cfg.HTTPAddr)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	}
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/", s.handleIndex)
	s.mux.HandleFunc("/setup", s.handleSetup)
	s.mux.HandleFunc("/preview/", s.handlePreview)
	s.mux.HandleFunc("/media/", s.handleMedia)
	s.mux.HandleFunc("/thumb/", s.handleThumb)
	s.mux.HandleFunc("/view/", s.handleView)
	s.mux.HandleFunc("/api/captures", s.handleAPICaptures)
	s.mux.HandleFunc("/api/cameras", s.handleAPICameras)
	s.mux.HandleFunc("/api/zoom", s.handleAPIZoom)
	s.mux.HandleFunc("/api/zone", s.handleAPIZone)
	s.mux.HandleFunc("/api/motion", s.handleAPIMotion)
	s.mux.HandleFunc("/api/focus", s.handleAPIFocus)
	s.mux.HandleFunc("/api/snapshot", s.handleAPISnapshot)
	s.mux.HandleFunc("/api/controls", s.handleAPIControls)
	s.mux.HandleFunc("/api/delete", s.handleAPIDelete)
	s.mux.HandleFunc("/api/cameras/enable", s.handleAPIEnable)
	s.mux.HandleFunc("/api/config", s.handleAPIConfig)
	s.mux.HandleFunc("/manage", s.handleManage)
	s.mux.HandleFunc("/config", s.handleConfigEditor)
	s.mux.HandleFunc("/health", s.handleHealth)
}

// listCaptures scans the output directory and returns captures sorted newest first.
func (s *Server) listCaptures() ([]CaptureInfo, error) {
	entries, err := os.ReadDir(s.cfg.OutputDir)
	if err != nil {
		return nil, err
	}
	var captures []CaptureInfo
	for _, e := range entries {
		if !e.Type().IsRegular() || !storage.IsCapture(e.Name()) {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		var typ string
		switch ext {
		case ".jpg", ".jpeg":
			typ = "photo"
		case ".mp4", ".h264":
			typ = "video"
		default:
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		captures = append(captures, CaptureInfo{
			Filename:  name,
			SizeBytes: info.Size(),
			CreatedAt: info.ModTime(),
			Type:      typ,
			Camera:    storage.CameraName(name),
			URL:       "/media/" + name,
			ViewURL:   "/view/" + name,
		})
	}
	sort.Slice(captures, func(i, j int) bool {
		return captures[i].CreatedAt.After(captures[j].CreatedAt)
	})
	return captures, nil
}

// safeFilename validates that a filename stays within the output directory.
func (s *Server) safeFilename(name string) (string, bool) {
	clean := filepath.Clean(name)
	if strings.ContainsAny(clean, "/\\") || clean == ".." {
		return "", false
	}
	full := filepath.Join(s.cfg.OutputDir, clean)
	rel, err := filepath.Rel(s.cfg.OutputDir, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", false
	}
	return full, true
}

// cameraStatuses builds the list used by GET /api/cameras and the gallery header.
func (s *Server) cameraStatuses() []CameraStatus {
	out := make([]CameraStatus, 0, len(s.cfg.Cameras))
	for _, e := range s.cfg.Cameras {
		camCfg := s.cfg.ForCamera(e)
		zoom := 1.0
		nextCaptureSecs := -1.0
		enabled := true
		var schedule string
		zone := e.DetectZone
		scheduleActive := true
		if cc, ok := s.cameras[e.Name]; ok {
			zoom = cc.GetZoom()
			enabled = cc.IsEnabled()
			zone = cc.GetZone()
			schedule = cc.Schedule()
			if schedule != "" {
				if sw, ok, _ := config.ParseSchedule(schedule); ok {
					scheduleActive = sw.Active(time.Now())
				}
			}
			if d, ok := cc.TimeUntilCapture(); ok {
				nextCaptureSecs = d.Seconds()
			}
		}
		af := false
		if p, ok := camera.KnownProfiles[e.Model]; ok {
			af = p.Autofocus
		}
		out = append(out, CameraStatus{
			Name:                e.Name,
			Model:               e.Model,
			Backend:             string(e.Backend),
			Zoom:                zoom,
			Autofocus:           af,
			TriggerMode:         string(camCfg.TriggerMode),
			CaptureIntervalSecs: camCfg.CaptureIntervalSecs,
			NextCaptureSecs:     nextCaptureSecs,
			Enabled:             enabled,
			DetectZone:          zone,
			Schedule:            schedule,
			ScheduleActive:      scheduleActive,
		})
	}
	return out
}

// galleryPageSize is the number of captures on one gallery page.
const galleryPageSize = 60

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	captures, err := s.listCaptures()
	if err != nil {
		s.logger.Error("list captures", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	total := len(captures)
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(1, min(page, (total+galleryPageSize-1)/galleryPageSize))
	start := (page - 1) * galleryPageSize
	end := min(start+galleryPageSize, total)
	data := struct {
		Captures   []CaptureInfo
		Cameras    []CameraStatus
		Total      int
		Page       int
		Prev, Next int // 0 = no such page
	}{
		Captures: captures[start:end],
		Cameras:  s.cameraStatuses(),
		Total:    total,
		Page:     page,
		Prev:     page - 1,
	}
	if end < total {
		data.Next = page + 1
	}
	t := template.Must(template.New("index").Parse(indexHTML))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.Execute(w, data); err != nil {
		s.logger.Error("render index", "err", err)
	}
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/media/")
	full, ok := s.captureFile(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, full)
}

// handleThumb serves a small copy of a photo for the gallery grid.
func (s *Server) handleThumb(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/thumb/")
	full, ok := s.captureFile(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	thumb, err := storage.Thumbnail(s.cfg.OutputDir, name)
	if err != nil {
		s.logger.Warn("thumbnail failed; serving full photo", "file", name, "err", err)
		thumb = full
	}
	http.ServeFile(w, r, thumb)
}

func (s *Server) handleView(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/view/")
	full, ok := s.captureFile(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ext := strings.ToLower(filepath.Ext(name))
	typ := "photo"
	if ext == ".mp4" || ext == ".h264" {
		typ = "video"
	}
	data := struct {
		Filename string
		Type     string
		Camera   string
		Size     int64
		ModTime  time.Time
		MediaURL string
	}{
		Filename: name,
		Type:     typ,
		Camera:   storage.CameraName(name),
		Size:     info.Size(),
		ModTime:  info.ModTime(),
		MediaURL: "/media/" + name,
	}
	t := template.Must(template.New("viewer").Parse(viewerHTML))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.Execute(w, data); err != nil {
		s.logger.Error("render viewer", "err", err)
	}
}

func (s *Server) handleAPICaptures(w http.ResponseWriter, r *http.Request) {
	captures, err := s.listCaptures()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(captures)
}

func (s *Server) handleAPICameras(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.cameraStatuses())
}

func (s *Server) handleAPIZoom(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.cameraStatuses())

	case http.MethodPost:
		var body struct {
			Camera string  `json:"camera"`
			Zoom   float64 `json:"zoom"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		// If camera not specified and there's exactly one, default to it.
		if body.Camera == "" {
			if len(s.cameras) == 1 {
				for name := range s.cameras {
					body.Camera = name
				}
			} else {
				http.Error(w, `"camera" field required when multiple cameras are configured`, http.StatusBadRequest)
				return
			}
		}
		cc, ok := s.cameras[body.Camera]
		if !ok {
			http.Error(w, "unknown camera: "+body.Camera, http.StatusNotFound)
			return
		}
		if limit := s.maxZoom(body.Camera); body.Zoom > limit {
			http.Error(w, fmt.Sprintf("zoom must be at most %g", limit), http.StatusBadRequest)
			return
		}
		if err := cc.SetZoom(body.Zoom); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		notSaved := s.saveSetting(body.Camera, config.SettingZoom, config.ZoomYAML(body.Zoom))
		writeApplied(w, map[string]any{"camera": body.Camera, "zoom": body.Zoom}, notSaved)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	data := struct{ Cameras []CameraStatus }{Cameras: s.cameraStatuses()}
	t := template.Must(template.New("setup").Parse(setupHTML))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.Execute(w, data); err != nil {
		s.logger.Error("render setup", "err", err)
	}
}

// handlePreview streams live MJPEG frames for one camera as a
// multipart/x-mixed-replace response. Browsers display this directly in <img>.
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	camName := strings.TrimPrefix(r.URL.Path, "/preview/")
	cc, ok := s.cameras[camName]
	if !ok {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=frame")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "close")
	flusher, _ := w.(http.Flusher)

	ch := cc.Subscribe()
	defer cc.Unsubscribe(ch)

	for {
		select {
		case <-r.Context().Done():
			return
		case frame, ok := <-ch:
			if !ok {
				return
			}
			fmt.Fprintf(w, "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame))
			if _, err := w.Write(frame); err != nil {
				return
			}
			fmt.Fprintf(w, "\r\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func (s *Server) handleAPIFocus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Camera string `json:"camera"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	cc, ok := s.cameras[body.Camera]
	if !ok {
		http.Error(w, "unknown camera: "+body.Camera, http.StatusNotFound)
		return
	}
	if err := cc.TriggerFocus(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleAPISnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Camera string `json:"camera"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if body.Camera == "" {
		if len(s.cameras) == 1 {
			for name := range s.cameras {
				body.Camera = name
			}
		} else {
			http.Error(w, `"camera" field required when multiple cameras are configured`, http.StatusBadRequest)
			return
		}
	}
	cc, ok := s.cameras[body.Camera]
	if !ok {
		http.Error(w, "unknown camera: "+body.Camera, http.StatusNotFound)
		return
	}
	if err := cc.TriggerCapture(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "camera": body.Camera})
}

func (s *Server) handleAPIControls(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		type cameraControls struct {
			Camera   string              `json:"camera"`
			Controls config.ImageControls `json:"controls"`
		}
		out := make([]cameraControls, 0, len(s.cfg.Cameras))
		for _, e := range s.cfg.Cameras {
			cc, ok := s.cameras[e.Name]
			if !ok {
				continue
			}
			out = append(out, cameraControls{Camera: e.Name, Controls: cc.GetControls()})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)

	case http.MethodPost:
		var body struct {
			Camera     string   `json:"camera"`
			Brightness *float64 `json:"brightness"`
			Contrast   *float64 `json:"contrast"`
			Saturation *float64 `json:"saturation"`
			Sharpness  *float64 `json:"sharpness"`
			ShutterUS  *int     `json:"shutter_us"`
			Gain       *float64 `json:"gain"`
			EV         *float64 `json:"ev"`
			AWB        string   `json:"awb"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if body.Camera == "" {
			if len(s.cameras) == 1 {
				for name := range s.cameras {
					body.Camera = name
				}
			} else {
				http.Error(w, `"camera" field required when multiple cameras are configured`, http.StatusBadRequest)
				return
			}
		}
		cc, ok := s.cameras[body.Camera]
		if !ok {
			http.Error(w, "unknown camera: "+body.Camera, http.StatusNotFound)
			return
		}
		ic := config.ImageControls{
			Brightness: body.Brightness,
			Contrast:   body.Contrast,
			Saturation: body.Saturation,
			Sharpness:  body.Sharpness,
			ShutterUS:  body.ShutterUS,
			Gain:       body.Gain,
			EV:         body.EV,
			AWB:        body.AWB,
		}
		s.keepUnusedControls(body.Camera, &ic, cc.GetControls())
		if err := ic.Check(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cc.SetControls(ic)
		notSaved := s.saveSetting(body.Camera, config.SettingControls, ic.YAML())
		writeApplied(w, map[string]any{"camera": body.Camera}, notSaved)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAPIDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.password == "" {
		deleteDisabled(w)
		return
	}
	var body struct {
		Filenames []string `json:"filenames"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if len(body.Filenames) == 0 {
		http.Error(w, "filenames must not be empty", http.StatusBadRequest)
		return
	}

	deleted := []string{}
	errors := map[string]string{}
	for _, name := range body.Filenames {
		if _, ok := s.captureFile(name); !ok {
			errors[name] = "invalid filename"
			continue
		}
		if err := storage.Remove(s.cfg.OutputDir, name); err != nil {
			errors[name] = err.Error()
			continue
		}
		s.logger.Info("deleted capture", "file", name)
		deleted = append(deleted, name)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"deleted": deleted, "errors": errors})
}

func (s *Server) handleManage(w http.ResponseWriter, r *http.Request) {
	data := struct{ Cameras []CameraStatus }{Cameras: s.cameraStatuses()}
	t := template.Must(template.New("manage").Parse(manageHTML))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.Execute(w, data); err != nil {
		s.logger.Error("render manage", "err", err)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleAPIEnable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Camera  string `json:"camera"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	cc, ok := s.cameras[body.Camera]
	if !ok {
		http.Error(w, "unknown camera: "+body.Camera, http.StatusNotFound)
		return
	}
	cc.SetEnabled(body.Enabled)
	s.logger.Info("camera enabled state changed", "camera", body.Camera, "enabled", body.Enabled)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"camera": body.Camera, "enabled": body.Enabled})
}

func (s *Server) handleConfigEditor(w http.ResponseWriter, r *http.Request) {
	if s.password == "" {
		http.Error(w, "Config editing is "+noPasswordMsg, http.StatusForbidden)
		return
	}
	raw, err := os.ReadFile(s.configPath)
	if err != nil {
		http.Error(w, "cannot read config: "+err.Error(), http.StatusInternalServerError)
		return
	}
	data := struct{ Content, Tag string }{Content: string(raw), Tag: configTag(raw)}
	t := template.Must(template.New("config").Parse(configEditorHTML))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.Execute(w, data); err != nil {
		s.logger.Error("render config editor", "err", err)
	}
}

func (s *Server) handleAPIConfig(w http.ResponseWriter, r *http.Request) {
	if s.password == "" {
		http.Error(w, "Config editing is "+noPasswordMsg, http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodGet:
		raw, err := os.ReadFile(s.configPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("ETag", configTag(raw))
		w.Write(raw)

	case http.MethodPost:
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
			return
		}
		// Validate: parse + apply defaults + validate constraints.
		cfg, err := config.LoadBytes(raw)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		if err := cfg.Validate(); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		if err := s.checkWebConfig(cfg); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		err = s.replaceConfig(raw, r.Header.Get("If-Match"))
		if errors.Is(err, errConfigChanged) {
			http.Error(w, err.Error(), http.StatusPreconditionFailed)
			return
		}
		if err != nil {
			http.Error(w, "write config: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.logger.Info("config updated via web editor; reloading")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Connection", "close")
		w.Header().Set("ETag", configTag(raw))
		json.NewEncoder(w).Encode(map[string]string{"status": "reloading"})
		select {
		case s.reloadCh <- struct{}{}:
		default:
		}

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}


// formatSize returns a human-readable file size string.
func formatSize(b int64) string {
	const unit = 1024
	if b < unit {
		return strconv.FormatInt(b, 10) + " B"
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return strconv.FormatFloat(float64(b)/float64(div), 'f', 1, 64) + " " + "KMGTPE"[exp:exp+1] + "iB"
}

// ---- Embedded HTML templates -----------------------------------------------

const indexHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Nature Cam</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body { font-family: system-ui, sans-serif; background: #1a1a1a; color: #eee; }
  header { background: #111; padding: 1rem 1.5rem; display: flex; align-items: center; gap: 1rem; flex-wrap: wrap; border-bottom: 1px solid #222; }
  header h1 { font-size: 1.25rem; margin-right: 0.5rem; }
  header .setup-link { font-size: 0.8rem; color: #7af; text-decoration: none; padding: 0.25rem 0.6rem; border: 1px solid #334; border-radius: 4px; }
  header .setup-link:hover { background: #1a2a3a; }
  .cam-controls { display: flex; gap: 1.5rem; flex-wrap: wrap; margin-left: auto; align-items: center; }
  .cam-zoom { display: flex; align-items: center; gap: 0.4rem; background: #1e1e1e; padding: 0.3rem 0.7rem; border-radius: 6px; }
  .cam-zoom label a { font-size: 0.8rem; color: #7af; font-weight: 600; text-decoration: none; }
  .cam-zoom label a:hover { text-decoration: underline; }
  .cam-zoom input[type=range] { width: 90px; }
  .cam-zoom .zval { font-size: 0.8rem; min-width: 2.2rem; color: #ccc; }
  .btn-snap { font-size: 0.75rem; padding: 0.2rem 0.55rem; border: none; border-radius: 4px; cursor: pointer; background: #2a4a2a; color: #8f8; }
  .btn-snap:hover { background: #3a6a3a; }
  .btn-snap:disabled { background: #222; color: #555; cursor: default; }
  .btn-toggle { font-size: 0.75rem; padding: 0.2rem 0.55rem; border: none; border-radius: 4px; cursor: pointer; background: #2a4a2a; color: #8f8; }
  .btn-toggle.disabled { background: #2a2a2a; color: #666; }
  .btn-toggle:hover { opacity: 0.8; }
  .cam-schedule { font-size: 0.7rem; color: #666; white-space: nowrap; }
  .cam-schedule.active { color: #8a8; }
  .gallery { display: grid; grid-template-columns: repeat(auto-fill, minmax(240px, 1fr)); gap: 1rem; padding: 1.5rem; }
  .card { background: #242424; border-radius: 8px; overflow: hidden; transition: transform 0.15s; }
  .card:hover { transform: translateY(-2px); }
  .card a { text-decoration: none; color: inherit; }
  .card-thumb { width: 100%; aspect-ratio: 16/9; background: #333; display: flex; align-items: center; justify-content: center; font-size: 3rem; overflow: hidden; }
  .card-thumb img { width: 100%; height: 100%; object-fit: cover; }
  .card-info { padding: 0.6rem 0.8rem; font-size: 0.8rem; color: #aaa; }
  .card-info .name { color: #eee; font-weight: 500; margin-bottom: 0.3rem; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .badges { display: flex; gap: 0.3rem; margin-bottom: 0.2rem; }
  .badge { font-size: 0.65rem; padding: 0.1rem 0.4rem; border-radius: 3px; }
  .badge-photo { background: #1a4a1a; color: #6f6; }
  .badge-video { background: #1a1a4a; color: #66f; }
  .badge-cam  { background: #2a2a1a; color: #fa6; }
  .empty { grid-column: 1/-1; text-align: center; padding: 4rem; color: #555; }
  footer { text-align: center; padding: 1.5rem; font-size: 0.75rem; color: #555; }
  .statusbar { background: #161616; border-bottom: 1px solid #222; padding: 0.4rem 1.5rem; display: flex; gap: 1rem; flex-wrap: wrap; align-items: center; }
  .status-chip { display: flex; align-items: center; gap: 0.4rem; font-size: 0.75rem; background: #1e1e1e; border-radius: 4px; padding: 0.2rem 0.6rem; }
  .status-chip .chip-cam { color: #fa6; font-weight: 600; }
  .status-chip .chip-mode { color: #888; }
  .status-chip .chip-mode.motion { color: #6af; }
  .status-chip .chip-mode.timed  { color: #8f8; }
  .status-chip .chip-countdown { color: #ccc; font-variant-numeric: tabular-nums; }
</style>
</head>
<body>
<header>
  <h1>🐦 Nature Cam</h1>
  <a class="setup-link" href="/setup">Setup</a>
  <a class="setup-link" href="/manage">Manage</a>
  <a class="setup-link" href="/config">Config</a>
  <div class="cam-controls">
    {{range .Cameras}}
    <div class="cam-zoom">
      <label><a href="/setup#cam-{{.Name}}">{{.Name}}</a></label>
      <input type="range" min="1" max="8" step="0.5" value="{{.Zoom}}"
             oninput="document.getElementById('z-{{.Name}}').textContent = this.value + 'x'"
             onchange="updateZoom('{{.Name}}', this)">
      <span class="zval" id="z-{{.Name}}">{{.Zoom}}x</span>
      <button class="btn-snap" id="snap-{{.Name}}" onclick="takeSnapshot('{{.Name}}')">Snapshot</button>
      <button class="btn-toggle{{if .Enabled}}{{else}} disabled{{end}}" id="toggle-{{.Name}}" onclick="toggleCamera('{{.Name}}', this)">{{if .Enabled}}● Live{{else}}○ Off{{end}}</button>
      {{if .Schedule}}<span class="cam-schedule{{if .ScheduleActive}} active{{end}}" title="Operating schedule">⏱ {{.Schedule}}</span>{{end}}
    </div>
    {{end}}
  </div>
</header>
<div class="statusbar">
  {{range .Cameras}}
  <div class="status-chip">
    <span class="chip-cam">{{.Name}}</span>
    {{if eq .TriggerMode "timed"}}
    <span class="chip-mode timed">timed</span>
    <span class="chip-countdown" id="cd-{{.Name}}"
          data-interval="{{.CaptureIntervalSecs}}"
          data-next="{{printf "%.1f" .NextCaptureSecs}}">—</span>
    {{else}}
    <span class="chip-mode motion">motion detection</span>
    {{end}}
  </div>
  {{end}}
</div>
<div class="gallery">
  {{if not .Captures}}
  <div class="empty">No captures yet — waiting for motion...</div>
  {{end}}
  {{range .Captures}}
  <div class="card">
    <a href="{{.ViewURL}}">
      {{if eq .Type "photo"}}
      <div class="card-thumb"><img src="/thumb/{{.Filename}}" alt="{{.Filename}}" loading="lazy"></div>
      {{else}}
      <div class="card-thumb">🎬</div>
      {{end}}
      <div class="card-info">
        <div class="name">{{.Filename}}</div>
        <div class="badges">
          <span class="badge badge-{{.Type}}">{{.Type}}</span>
          {{if .Camera}}<span class="badge badge-cam">{{.Camera}}</span>{{end}}
        </div>
        {{.CreatedAt.Format "02 Jan 15:04:05"}}
      </div>
    </a>
  </div>
  {{end}}
</div>
<footer>
  {{if .Prev}}<a href="/?page={{.Prev}}" style="color:#7af">← Newer</a> &nbsp;·&nbsp; {{end}}Page {{.Page}}{{if .Next}} &nbsp;·&nbsp; <a href="/?page={{.Next}}" style="color:#7af">Older →</a>{{end}}
</footer>
<footer>Auto-refreshes every 30 s &nbsp;·&nbsp; {{.Total}} captures</footer>
<script>
  // Timed-mode countdown logic.
  // Initialise each countdown chip from its data-next attribute, then tick
  // every second. Re-fetches /api/cameras when a countdown expires.
  var countdowns = {}; // camName → {targetMs, intervalSecs}
  function fmtSecs(s) {
    if (s < 0) return '—';
    var m = Math.floor(s / 60), ss = Math.floor(s % 60);
    return m + ':' + (ss < 10 ? '0' : '') + ss;
  }
  function refreshCountdowns() {
    fetch('/api/cameras').then(r => r.json()).then(cams => {
      cams.forEach(cam => {
        if (cam.trigger_mode !== 'timed') return;
        var el = document.getElementById('cd-' + cam.name);
        if (!el) return;
        if (cam.next_capture_secs >= 0) {
          countdowns[cam.name] = {targetMs: Date.now() + cam.next_capture_secs * 1000, intervalSecs: cam.capture_interval_secs};
          el.textContent = 'next in ' + fmtSecs(cam.next_capture_secs);
        } else {
          el.textContent = 'waiting...';
        }
      });
    }).catch(() => {});
  }
  function tickCountdowns() {
    var needRefresh = false;
    Object.keys(countdowns).forEach(cam => {
      var el = document.getElementById('cd-' + cam);
      if (!el) return;
      var rem = (countdowns[cam].targetMs - Date.now()) / 1000;
      if (rem <= 0) { el.textContent = 'capturing...'; needRefresh = true; }
      else { el.textContent = 'next in ' + fmtSecs(rem); }
    });
    if (needRefresh) setTimeout(refreshCountdowns, 2000);
  }
  // Boot: initialise from server-rendered data attributes.
  document.querySelectorAll('.chip-countdown').forEach(el => {
    var next = parseFloat(el.dataset.next);
    var interval = parseInt(el.dataset.interval);
    var cam = el.id.replace('cd-', '');
    if (next >= 0) {
      countdowns[cam] = {targetMs: Date.now() + next * 1000, intervalSecs: interval};
      el.textContent = 'next in ' + fmtSecs(next);
    } else {
      el.textContent = 'waiting...';
      setTimeout(refreshCountdowns, 3000);
    }
  });
  if (Object.keys(countdowns).length > 0) setInterval(tickCountdowns, 1000);

  function updateZoom(camName, slider) {
    fetch('/api/zoom', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({camera: camName, zoom: parseFloat(slider.value)})
    }).catch(e => console.error('zoom update failed:', e));
  }
  function takeSnapshot(camName) {
    const btn = document.getElementById('snap-' + camName);
    btn.disabled = true; btn.textContent = 'Capturing...';
    fetch('/api/snapshot', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({camera: camName})
    }).then(r => {
      btn.textContent = r.ok ? 'Done!' : 'Error';
      setTimeout(() => { btn.disabled = false; btn.textContent = 'Snapshot'; }, 3000);
      if (r.ok) setTimeout(() => location.reload(), 4000);
    }).catch(() => { btn.textContent = 'Error'; setTimeout(() => { btn.disabled = false; btn.textContent = 'Snapshot'; }, 3000); });
  }
  function toggleCamera(camName, btn) {
    const enabled = btn.classList.contains('disabled'); // currently off → turn on
    fetch('/api/cameras/enable', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({camera: camName, enabled: enabled})
    }).then(r => {
      if (r.ok) {
        if (enabled) { btn.classList.remove('disabled'); btn.textContent = '\u25cf Live'; }
        else         { btn.classList.add('disabled');    btn.textContent = '\u25cb Off'; }
      }
    }).catch(e => console.error('toggle failed:', e));
  }
  setTimeout(() => location.reload(), 30000);
</script>
</body>
</html>`

const setupHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Camera Setup — Nature Cam</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body { font-family: system-ui, sans-serif; background: #1a1a1a; color: #eee; }
  header { background: #111; padding: 1rem 1.5rem; display: flex; align-items: center; gap: 1rem; border-bottom: 1px solid #222; }
  header h1 { font-size: 1.25rem; }
  header a { color: #7af; text-decoration: none; font-size: 0.85rem; margin-left: auto; }
  header a:hover { text-decoration: underline; }
  .cameras { display: grid; grid-template-columns: repeat(auto-fill, minmax(480px, 1fr)); gap: 1.5rem; padding: 1.5rem; }
  .cam-panel { background: #242424; border-radius: 10px; overflow: hidden; }
  .cam-header { padding: 0.75rem 1rem; background: #1e1e1e; border-bottom: 1px solid #333; display: flex; align-items: center; gap: 0.5rem; }
  .cam-name { font-weight: 600; font-size: 1rem; }
  .cam-meta { font-size: 0.75rem; color: #888; margin-left: auto; }
  .cam-preview { width: 100%; aspect-ratio: 4/3; background: #111; position: relative; overflow: hidden; cursor: zoom-in; }
  .cam-preview img { width: 100%; height: 100%; object-fit: contain; display: block; }
  .cam-preview .waiting { position: absolute; inset: 0; display: flex; align-items: center; justify-content: center; color: #555; font-size: 0.85rem; pointer-events: none; }
  .cam-preview.drawing { cursor: crosshair; touch-action: none; }
  .zone-box { position: absolute; display: none; border: 2px solid #fd4; box-shadow: 0 0 0 1px #000; pointer-events: none; }
  .btn-zone { background: #4a4420; color: #fd4; }
  .btn-zone:hover { background: #6a6230; }
  .motion-row { display: flex; align-items: center; gap: 0.6rem; padding: 0.6rem 1rem 0; font-size: 0.75rem; color: #aaa; }
  .motion-bar { position: relative; flex: 1; min-width: 80px; height: 10px; background: #111; border-radius: 5px; overflow: hidden; }
  .motion-fill { position: absolute; inset: 0 auto 0 0; width: 0; background: #4a8; }
  .motion-fill.over { background: #fa6; }
  .motion-peak, .motion-limit { position: absolute; top: 0; bottom: 0; width: 2px; background: #eee; }
  .motion-limit { background: #f55; }
  .motion-text { font-variant-numeric: tabular-nums; min-width: 17rem; }
  .zone-out .btn { margin-right: 0.4rem; }
  .zone-out { font-size: 0.78rem; color: #ccc; padding: 0 1rem 0.75rem; }
  .zone-out:empty { display: none; }
  .cam-preview .fs-hint { position: absolute; bottom: 6px; right: 8px; font-size: 0.7rem; color: #666; pointer-events: none; opacity: 0; transition: opacity 0.2s; }
  .cam-preview:hover .fs-hint { opacity: 1; }
  .cam-controls { padding: 0.8rem 1rem; display: flex; align-items: center; gap: 0.75rem; flex-wrap: wrap; }
  .zoom-row { display: flex; align-items: center; gap: 0.5rem; flex: 1; min-width: 0; }
  .zoom-row label { font-size: 0.8rem; color: #aaa; white-space: nowrap; }
  .zoom-row input[type=range] { flex: 1; min-width: 60px; }
  .zoom-row .zval { font-size: 0.8rem; color: #eee; min-width: 2.5rem; text-align: right; }
  .btn { padding: 0.35rem 0.8rem; border: none; border-radius: 4px; cursor: pointer; font-size: 0.8rem; }
  .btn-focus { background: #2a4a6a; color: #8af; }
  .btn-focus:hover { background: #3a6a8a; }
  .btn-focus:disabled { background: #222; color: #555; cursor: default; }
  .btn-snap { background: #2a4a2a; color: #8f8; }
  .btn-snap:hover { background: #3a6a3a; }
  .btn-snap:disabled { background: #222; color: #555; cursor: default; }
  .btn-toggle { background: #2a4a2a; color: #8f8; }
  .btn-toggle.disabled { background: #2a2a2a; color: #666; }
  .btn-toggle:hover { opacity: 0.8; }
  .cam-schedule { font-size: 0.72rem; color: #666; }
  .cam-schedule.active { color: #8a8; }
  .cam-status { font-size: 0.75rem; color: #888; padding: 0 1rem 0.75rem; min-height: 1.2em; }
  .img-controls { padding: 0 1rem 0.75rem; border-top: 1px solid #2a2a2a; margin-top: 0.25rem; }
  .img-controls summary { font-size: 0.75rem; color: #888; cursor: pointer; padding: 0.5rem 0; user-select: none; }
  .img-controls summary:hover { color: #ccc; }
  .ctrl-grid { display: grid; grid-template-columns: 7rem 1fr auto; align-items: center; gap: 0.3rem 0.5rem; padding-top: 0.4rem; }
  .ctrl-grid label { font-size: 0.75rem; color: #aaa; }
  .ctrl-grid input[type=range] { width: 100%; }
  .ctrl-grid .cval { font-size: 0.75rem; color: #eee; text-align: right; min-width: 3rem; font-variant-numeric: tabular-nums; }
  .ctrl-grid input[type=number] { width: 100%; background: #1a1a1a; color: #eee; border: 1px solid #333; border-radius: 3px; padding: 0.15rem 0.3rem; font-size: 0.75rem; }
  .ctrl-grid select { background: #1a1a1a; color: #eee; border: 1px solid #333; border-radius: 3px; padding: 0.15rem 0.3rem; font-size: 0.75rem; width: 100%; }
  .ctrl-divider { grid-column: 1/-1; font-size: 0.65rem; color: #555; padding-top: 0.3rem; }
  .btn-reset { grid-column: 1/-1; justify-self: start; font-size: 0.72rem; padding: 0.2rem 0.6rem; border: none; border-radius: 3px; cursor: pointer; background: #2a2a2a; color: #888; margin-top: 0.3rem; }
  .btn-reset:hover { background: #333; color: #ccc; }
  /* fullscreen modal */
  #fs-modal { display: none; position: fixed; inset: 0; z-index: 1000; background: #000; flex-direction: column; }
  #fs-modal.open { display: flex; }
  #fs-modal img { flex: 1; width: 100%; height: 0; object-fit: contain; display: block; }
  #fs-bar { background: #111; padding: 0.5rem 1rem; display: flex; align-items: center; gap: 1rem; flex-shrink: 0; }
  #fs-title { font-size: 0.9rem; color: #ccc; flex: 1; }
  .fs-zoom-row { display: flex; align-items: center; gap: 0.5rem; }
  .fs-zoom-row label { font-size: 0.8rem; color: #aaa; }
  .fs-zoom-row input[type=range] { width: 140px; }
  .fs-zoom-row .zval { font-size: 0.8rem; color: #eee; min-width: 2.5rem; }
  #fs-close { background: #3a2222; color: #f88; border: none; border-radius: 4px; padding: 0.3rem 0.8rem; cursor: pointer; font-size: 0.85rem; }
  #fs-close:hover { background: #5a3333; }
</style>
</head>
<body>
<header>
  <h1>Camera Setup</h1>
  <a href="/config">Config</a>
  <a href="/manage">Manage</a>
  <a href="/">← Gallery</a>
</header>
<div class="cameras">
  {{range .Cameras}}
  <div class="cam-panel" id="cam-{{.Name}}">
    <div class="cam-header">
      <span class="cam-name">{{.Name}}</span>
      <span class="cam-meta">{{.Model}} / {{.Backend}}</span>
    </div>
    <div class="cam-preview" id="wrap-{{.Name}}" data-zone="{{range .DetectZone}}{{.}} {{end}}" onclick="previewClick('{{.Name}}',{{.Zoom}})">
      <div class="waiting" id="wait-{{.Name}}">Waiting for stream...</div>
      <img src="/preview/{{.Name}}" alt="{{.Name}}"
           onload="document.getElementById('wait-{{.Name}}').style.display='none'"
           onerror="document.getElementById('wait-{{.Name}}').textContent='Stream unavailable'">
      <div class="zone-box" id="zone-{{.Name}}"></div>
      <span class="fs-hint">click to expand</span>
    </div>
    {{if ne .TriggerMode "timed"}}
    <div class="motion-row" title="Red line: score that triggers a capture (sensitivity). White line: highest score of the last 10 seconds.">
      <span>Motion</span>
      <div class="motion-bar"><div class="motion-fill" id="mf-{{.Name}}"></div><div class="motion-peak" id="mp-{{.Name}}"></div><div class="motion-limit" id="ml-{{.Name}}"></div></div>
      <span class="motion-text" id="mt-{{.Name}}">—</span>
    </div>
    {{end}}
    <div class="cam-controls">
      <div class="zoom-row">
        <label>Zoom</label>
        <input type="range" min="1" max="8" step="0.5" value="{{.Zoom}}"
               oninput="setZoomVal('{{.Name}}',this.value)"
               onchange="applyZoom('{{.Name}}',this.value)">
        <span class="zval" id="zv-{{.Name}}">{{.Zoom}}x</span>
      </div>
      {{if .Autofocus}}
      <button class="btn btn-focus" id="af-{{.Name}}"
              onclick="triggerAF('{{.Name}}')">Trigger AF</button>
      {{end}}
      <button class="btn btn-snap" id="snap-{{.Name}}"
              onclick="takeSnapshot('{{.Name}}')">Snapshot</button>
      <button class="btn btn-zone" id="zb-{{.Name}}"
              onclick="zoneDraw('{{.Name}}')">Detection zone</button>
      <button class="btn btn-toggle{{if .Enabled}}{{else}} disabled{{end}}" id="toggle-{{.Name}}"
              onclick="toggleCamera('{{.Name}}', this)">{{if .Enabled}}● Live{{else}}○ Off{{end}}</button>
      {{if .Schedule}}<span class="cam-schedule{{if .ScheduleActive}} active{{end}}" title="Operating schedule">⏱ {{.Schedule}}</span>{{end}}
    </div>
    <div class="cam-status" id="st-{{.Name}}"></div>
    <div class="zone-out" id="zo-{{.Name}}"></div>
    <details class="img-controls" id="ic-{{.Name}}">
      <summary>Image controls</summary>
      <div class="ctrl-grid">
        <label>Brightness</label>
        <input type="range" min="-1" max="1" step="0.05" value="0"
               id="ic-brightness-{{.Name}}"
               oninput="icSync('{{.Name}}','brightness',this.value)"
               onchange="icApply('{{.Name}}')">
        <span class="cval" id="icv-brightness-{{.Name}}">0.00</span>

        <label>Contrast</label>
        <input type="range" min="0" max="2" step="0.05" value="1"
               id="ic-contrast-{{.Name}}"
               oninput="icSync('{{.Name}}','contrast',this.value)"
               onchange="icApply('{{.Name}}')">
        <span class="cval" id="icv-contrast-{{.Name}}">1.00</span>

        <label>Saturation</label>
        <input type="range" min="0" max="2" step="0.05" value="1"
               id="ic-saturation-{{.Name}}"
               oninput="icSync('{{.Name}}','saturation',this.value)"
               onchange="icApply('{{.Name}}')">
        <span class="cval" id="icv-saturation-{{.Name}}">1.00</span>

        <label>Sharpness</label>
        <input type="range" min="0" max="2" step="0.05" value="1"
               id="ic-sharpness-{{.Name}}"
               oninput="icSync('{{.Name}}','sharpness',this.value)"
               onchange="icApply('{{.Name}}')">
        <span class="cval" id="icv-sharpness-{{.Name}}">1.00</span>

        {{if eq .Backend "libcamera"}}
        <span class="ctrl-divider">libcamera only</span>

        <label>Shutter (µs)</label>
        <input type="number" min="0" max="10000000" step="100" value="0" placeholder="0 = auto"
               id="ic-shutter_us-{{.Name}}"
               onchange="icApply('{{.Name}}')">
        <span class="cval" style="color:#555">µs</span>

        <label>Gain</label>
        <input type="number" min="0" max="16" step="0.1" value="0" placeholder="0 = auto"
               id="ic-gain-{{.Name}}"
               onchange="icApply('{{.Name}}')">
        <span class="cval" style="color:#555">×</span>

        <label>EV comp.</label>
        <input type="range" min="-4" max="4" step="0.5" value="0"
               id="ic-ev-{{.Name}}"
               oninput="icSync('{{.Name}}','ev',this.value)"
               onchange="icApply('{{.Name}}')">
        <span class="cval" id="icv-ev-{{.Name}}">0.0</span>

        <label>White balance</label>
        <select id="ic-awb-{{.Name}}" onchange="icApply('{{.Name}}')">
          <option value="">auto</option>
          <option value="incandescent">incandescent</option>
          <option value="tungsten">tungsten</option>
          <option value="fluorescent">fluorescent</option>
          <option value="indoor">indoor</option>
          <option value="daylight">daylight</option>
          <option value="cloudy">cloudy</option>
        </select>
        <span></span>
        {{end}}

        <button class="btn-reset" onclick="icReset('{{.Name}}', '{{.Backend}}')">Reset to defaults</button>
      </div>
    </details>
  </div>
  {{end}}
</div>
<!-- fullscreen modal -->
<div id="fs-modal">
  <img id="fs-img" src="" alt="">
  <div id="fs-bar">
    <span id="fs-title"></span>
    <div class="fs-zoom-row">
      <label>Zoom</label>
      <input type="range" id="fs-zoom" min="1" max="8" step="0.5" value="1"
             oninput="fsSyncZoom(this.value)"
             onchange="fsApplyZoom(this.value)">
      <span class="zval" id="fs-zval">1.0x</span>
    </div>
    <button id="fs-close" onclick="closeFS()">✕ Close</button>
  </div>
</div>
<script>
var fsCam = '';
function openFS(cam, zoom) {
  fsCam = cam;
  document.getElementById('fs-title').textContent = cam;
  var zr = document.getElementById('fs-zoom');
  zr.value = zoom;
  document.getElementById('fs-zval').textContent = parseFloat(zoom).toFixed(1) + 'x';
  document.getElementById('fs-img').src = '/preview/' + cam;
  document.getElementById('fs-modal').classList.add('open');
  document.documentElement.requestFullscreen && document.documentElement.requestFullscreen();
}
function closeFS() {
  document.getElementById('fs-modal').classList.remove('open');
  document.getElementById('fs-img').src = '';
  fsCam = '';
  document.fullscreenElement && document.exitFullscreen();
}
function fsSyncZoom(v) {
  document.getElementById('fs-zval').textContent = parseFloat(v).toFixed(1) + 'x';
  // mirror to panel slider if visible
  var pr = document.querySelector('#wrap-' + fsCam + ' ~ .cam-controls input[type=range]');
  if (pr) { pr.value = v; document.getElementById('zv-' + fsCam).textContent = parseFloat(v).toFixed(1) + 'x'; }
}
function fsApplyZoom(v) {
  if (!fsCam) return;
  fetch('/api/zoom', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({camera: fsCam, zoom: parseFloat(v)})
  }).then(r => {
    if (r.ok) {
      // reload stream in modal after short delay for stream restart
      setTimeout(() => { document.getElementById('fs-img').src = '/preview/' + fsCam + '?t=' + Date.now(); }, 1500);
    }
  });
}
document.addEventListener('keydown', e => { if (e.key === 'Escape' && fsCam) closeFS(); });
document.addEventListener('fullscreenchange', () => { if (!document.fullscreenElement && fsCam) closeFS(); });

// ---- Detection zone ----
var zones = {};      // cam → [left, top, width, height] in percent, as shown
var savedZones = {}; // cam → zone in use on the server
var zoneDrawing = ''; // camera being drawn on
// Area of the preview box covered by the picture (object-fit: contain).
function picRect(cam) {
  var wrap = document.getElementById('wrap-' + cam), img = wrap.querySelector('img');
  var W = wrap.clientWidth, H = wrap.clientHeight;
  var nw = img.naturalWidth || 4, nh = img.naturalHeight || 3;
  var s = Math.min(W / nw, H / nh);
  return {x: (W - nw * s) / 2, y: (H - nh * s) / 2, w: nw * s, h: nh * s};
}
function zoneShow(cam) {
  var box = document.getElementById('zone-' + cam), z = zones[cam];
  if (!z) { box.style.display = 'none'; return; }
  var p = picRect(cam);
  box.style.left   = (p.x + z[0] * p.w / 100) + 'px';
  box.style.top    = (p.y + z[1] * p.h / 100) + 'px';
  box.style.width  = (z[2] * p.w / 100) + 'px';
  box.style.height = (z[3] * p.h / 100) + 'px';
  box.style.display = 'block';
}
function previewClick(cam, zoom) {
  var wrap = document.getElementById('wrap-' + cam);
  if (zoneDrawing === cam || wrap.dataset.drew) { delete wrap.dataset.drew; return; }
  openFS(cam, zoom);
}
function zoneMode(cam, on) {
  zoneDrawing = on ? cam : '';
  document.getElementById('wrap-' + cam).classList.toggle('drawing', on);
  document.getElementById('zb-' + cam).textContent = on ? 'Cancel' : 'Detection zone';
}
function zoneDraw(cam) {
  if (zoneDrawing === cam) { zoneRevert(cam, ''); return; }
  if (zoneDrawing) zoneRevert(zoneDrawing, '');
  zoneMode(cam, true);
  zoneMsg(cam, 'Drag a box around the feeder on the picture above. ',
    savedZones[cam] ? [['Remove zone', () => zoneSave(cam, [])]] : []);
}
// Show a message with optional [label, handler] buttons in front of it.
function zoneMsg(cam, text, buttons) {
  var out = document.getElementById('zo-' + cam);
  out.textContent = '';
  (buttons || []).forEach(b => {
    var el = document.createElement('button');
    el.className = 'btn btn-zone'; el.textContent = b[0]; el.onclick = b[1];
    out.appendChild(el);
  });
  out.appendChild(document.createTextNode(text));
}
function zoneRevert(cam, text) {
  zoneMode(cam, false);
  zones[cam] = savedZones[cam];
  zoneShow(cam);
  zoneMsg(cam, text);
}
function zoneResult(cam) {
  zoneMsg(cam, 'Not saved yet.', [['Save zone', () => zoneSave(cam, zones[cam])], ['Discard', () => zoneRevert(cam, '')]]);
}
function zoneSave(cam, zone) {
  zoneMsg(cam, 'Saving...');
  postSetting('/api/zone', {camera: cam, zone: zone}).then(note => {
    savedZones[cam] = zone.length ? zone : undefined;
    zoneRevert(cam, (zone.length ? 'Zone set' : 'Zone removed') + note);
  }).catch(e => zoneRevert(cam, 'Zone not changed: ' + e.message));
}
// POST a camera setting. Resolves to a note saying whether it was also saved.
function postSetting(url, body) {
  return fetch(url, {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify(body)
  }).then(r => r.ok ? r.json() : r.text().then(t => { throw new Error(t.trim()); }))
    .then(d => d.saved ? ' and saved.' : ' until the next restart. Not saved: ' + d.save_error);
}
// ---- Live motion score ----
function pollMotion() {
  if (document.hidden) return;
  fetch('/api/motion').then(r => r.json()).then(all => Object.keys(all).forEach(cam => {
    var text = document.getElementById('mt-' + cam), m = all[cam];
    if (!text) return;
    var top = Math.max(m.threshold * 2, m.peak), pct = v => Math.min(100, v * 100 / top) + '%';
    var fill = document.getElementById('mf-' + cam);
    fill.style.width = m.live ? pct(m.score) : '0';
    fill.classList.toggle('over', m.score > m.threshold);
    document.getElementById('mp-' + cam).style.left = pct(m.peak);
    document.getElementById('ml-' + cam).style.left = pct(m.threshold);
    text.textContent = m.live
      ? 'now ' + m.score.toFixed(1) + ' · peak ' + m.peak.toFixed(1) + ' · triggers above ' + m.threshold
      : 'paused (starting, capturing or off) · peak ' + m.peak.toFixed(1);
  })).catch(() => {});
}
setInterval(pollMotion, 500);
document.querySelectorAll('.cam-preview').forEach(wrap => {
  var cam = wrap.id.replace('wrap-', ''), start = null, before;
  var saved = wrap.dataset.zone.trim();
  if (saved) zones[cam] = savedZones[cam] = saved.split(' ').map(Number);
  var img = wrap.querySelector('img');
  img.draggable = false;
  img.addEventListener('load', () => zoneShow(cam));
  zoneShow(cam);
  function at(e) {
    var r = wrap.getBoundingClientRect(), p = picRect(cam);
    var pct = (v, size) => Math.round(Math.max(0, Math.min(100, v * 100 / size)));
    return [pct(e.clientX - r.left - p.x, p.w), pct(e.clientY - r.top - p.y, p.h)];
  }
  wrap.addEventListener('pointerdown', e => {
    if (zoneDrawing !== cam) return;
    e.preventDefault();
    wrap.setPointerCapture(e.pointerId);
    start = at(e); before = zones[cam];
  });
  wrap.addEventListener('pointermove', e => {
    if (!start) return;
    var c = at(e);
    zones[cam] = [Math.min(start[0], c[0]), Math.min(start[1], c[1]), Math.abs(c[0] - start[0]), Math.abs(c[1] - start[1])];
    zoneShow(cam);
  });
  wrap.addEventListener('pointerup', () => {
    if (!start) return;
    start = null;
    var z = zones[cam];
    if (!z || z === before || z[2] < 2 || z[3] < 2) { zones[cam] = before; zoneShow(cam); return; } // a tap, not a drag
    wrap.dataset.drew = '1'; // swallow the click that follows
    setTimeout(() => delete wrap.dataset.drew, 100);
    zoneMode(cam, false);
    zoneResult(cam);
  });
  wrap.addEventListener('pointercancel', () => {
    if (start) { start = null; zones[cam] = before; zoneShow(cam); }
  });
});
window.addEventListener('resize', () => Object.keys(zones).forEach(zoneShow));

function setZoomVal(cam, v) {
  document.getElementById('zv-' + cam).textContent = parseFloat(v).toFixed(1) + 'x';
}
function applyZoom(cam, v) {
  const st = document.getElementById('st-' + cam);
  postSetting('/api/zoom', {camera: cam, zoom: parseFloat(v)}).then(note => {
    st.textContent = 'Zoom set' + note + (savedZones[cam] ? ' Check that the detection zone still fits.' : '');
    setTimeout(() => st.textContent = '', 8000);
  }).catch(e => st.textContent = 'Zoom not changed: ' + e.message);
}
function triggerAF(cam) {
  const btn = document.getElementById('af-' + cam);
  const st  = document.getElementById('st-' + cam);
  btn.disabled = true; btn.textContent = 'Focusing...';
  fetch('/api/focus', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({camera: cam})
  }).then(r => {
    if (r.ok) {
      st.textContent = 'Autofocus triggered — stream restarting...';
      setTimeout(() => { st.textContent = ''; btn.disabled = false; btn.textContent = 'Trigger AF'; }, 3000);
    } else {
      r.text().then(t => { st.textContent = 'Error: ' + t; btn.disabled = false; btn.textContent = 'Trigger AF'; });
    }
  }).catch(() => { st.textContent = 'Network error'; btn.disabled = false; btn.textContent = 'Trigger AF'; });
}
// ---- Image controls ----
function icSync(cam, field, v) {
  var el = document.getElementById('icv-' + field + '-' + cam);
  if (el) el.textContent = parseFloat(v).toFixed(field === 'ev' ? 1 : 2);
}
function icVal(cam, field) {
  var el = document.getElementById('ic-' + field + '-' + cam);
  if (!el) return null;
  var v = parseFloat(el.value);
  return isNaN(v) ? null : v;
}
function icApply(cam) {
  var st = document.getElementById('st-' + cam);
  var body = {camera: cam};
  ['brightness','contrast','saturation','sharpness'].forEach(f => {
    var v = icVal(cam, f); if (v !== null) body[f] = v;
  });
  // libcamera-only: shutter, gain, ev, awb
  var shutterEl = document.getElementById('ic-shutter_us-' + cam);
  if (shutterEl) {
    var sv = parseInt(shutterEl.value);
    body['shutter_us'] = isNaN(sv) ? 0 : sv;
  }
  var gainEl = document.getElementById('ic-gain-' + cam);
  if (gainEl) {
    var gv = parseFloat(gainEl.value);
    body['gain'] = isNaN(gv) ? 0 : gv;
  }
  var evEl = document.getElementById('ic-ev-' + cam);
  if (evEl) { var ev = parseFloat(evEl.value); body['ev'] = isNaN(ev) ? 0 : ev; }
  var awbEl = document.getElementById('ic-awb-' + cam);
  if (awbEl) body['awb'] = awbEl.value;

  postSetting('/api/controls', body).then(note => {
    st.textContent = 'Image settings applied' + note;
    setTimeout(() => st.textContent = '', 5000);
  }).catch(e => st.textContent = 'Image settings not changed: ' + e.message);
}
function icReset(cam, backend) {
  ['brightness'].forEach(f => {
    var el = document.getElementById('ic-' + f + '-' + cam);
    if (el) { el.value = '0'; icSync(cam, f, '0'); }
  });
  ['contrast','saturation','sharpness'].forEach(f => {
    var el = document.getElementById('ic-' + f + '-' + cam);
    if (el) { el.value = '1'; icSync(cam, f, '1'); }
  });
  if (backend === 'libcamera') {
    var se = document.getElementById('ic-shutter_us-' + cam); if (se) se.value = '0';
    var ge = document.getElementById('ic-gain-' + cam); if (ge) ge.value = '0';
    var ee = document.getElementById('ic-ev-' + cam); if (ee) { ee.value = '0'; icSync(cam, 'ev', '0'); }
    var ae = document.getElementById('ic-awb-' + cam); if (ae) ae.value = '';
  }
  icApply(cam);
}
// Load current controls from server on page open.
fetch('/api/controls').then(r => r.json()).then(list => {
  list.forEach(item => {
    var cam = item.camera, ic = item.controls || {};
    var fields = {brightness: ic.brightness, contrast: ic.contrast, saturation: ic.saturation, sharpness: ic.sharpness, ev: ic.ev};
    Object.entries(fields).forEach(([f, v]) => {
      if (v == null) return;
      var el = document.getElementById('ic-' + f + '-' + cam);
      if (el) { el.value = v; icSync(cam, f, v); }
    });
    if (ic.shutter_us != null) { var se = document.getElementById('ic-shutter_us-' + cam); if (se) se.value = ic.shutter_us; }
    if (ic.gain != null) { var ge = document.getElementById('ic-gain-' + cam); if (ge) ge.value = ic.gain; }
    if (ic.awb != null) { var ae = document.getElementById('ic-awb-' + cam); if (ae) ae.value = ic.awb; }
  });
}).catch(() => {});

function takeSnapshot(cam) {
  const btn = document.getElementById('snap-' + cam);
  const st  = document.getElementById('st-' + cam);
  btn.disabled = true; btn.textContent = 'Capturing...';
  fetch('/api/snapshot', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({camera: cam})
  }).then(r => {
    if (r.ok) {
      st.textContent = 'Snapshot captured — stream restarting...';
      setTimeout(() => { st.textContent = ''; btn.disabled = false; btn.textContent = 'Snapshot'; }, 4000);
    } else {
      r.text().then(t => { st.textContent = 'Error: ' + t; btn.disabled = false; btn.textContent = 'Snapshot'; });
    }
  }).catch(() => { st.textContent = 'Network error'; btn.disabled = false; btn.textContent = 'Snapshot'; });
}
function toggleCamera(cam, btn) {
  const enabled = btn.classList.contains('disabled');
  fetch('/api/cameras/enable', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({camera: cam, enabled: enabled})
  }).then(r => {
    if (r.ok) {
      if (enabled) { btn.classList.remove('disabled'); btn.textContent = '\u25cf Live'; }
      else         { btn.classList.add('disabled');    btn.textContent = '\u25cb Off'; }
    }
  }).catch(e => console.error('toggle failed:', e));
}
</script>
</body>
</html>`

const viewerHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Filename}}</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body { font-family: system-ui, sans-serif; background: #111; color: #eee; min-height: 100vh; display: flex; flex-direction: column; }
  nav { background: #1a1a1a; padding: 0.8rem 1.5rem; font-size: 0.85rem; }
  nav a { color: #7af; text-decoration: none; }
  nav a:hover { text-decoration: underline; }
  .media-wrap { flex: 1; display: flex; align-items: center; justify-content: center; padding: 1.5rem; }
  .media-wrap img { max-width: 100%; max-height: 80vh; border-radius: 6px; }
  .media-wrap video { max-width: 100%; max-height: 80vh; border-radius: 6px; }
  .meta { padding: 1rem 1.5rem; background: #1a1a1a; font-size: 0.8rem; color: #888; display: flex; gap: 1.5rem; flex-wrap: wrap; }
  .meta span { display: flex; flex-direction: column; gap: 0.1rem; }
  .meta strong { color: #ccc; }
  .download { display: inline-block; margin: 0.5rem 0.5rem 1rem 1.5rem; padding: 0.4rem 1rem; background: #2a4a2a; color: #8f8; border-radius: 4px; text-decoration: none; font-size: 0.85rem; }
  .download:hover { background: #3a6a3a; }
  .btn-delete-file { display: inline-block; margin: 0.5rem 0.5rem 1rem; padding: 0.4rem 1rem; background: #3a1a1a; color: #f88; border: none; border-radius: 4px; font-size: 0.85rem; cursor: pointer; }
  .btn-delete-file:hover { background: #5a2a2a; }
</style>
</head>
<body>
<nav><a href="/">← Back to gallery</a></nav>
<div class="media-wrap">
  {{if eq .Type "photo"}}
  <img src="{{.MediaURL}}" alt="{{.Filename}}">
  {{else}}
  <video controls autoplay loop>
    <source src="{{.MediaURL}}">
    Your browser does not support HTML5 video.
  </video>
  {{end}}
</div>
<div class="meta">
  <span><strong>File</strong>{{.Filename}}</span>
  {{if .Camera}}<span><strong>Camera</strong>{{.Camera}}</span>{{end}}
  <span><strong>Captured</strong>{{.ModTime.Format "02 Jan 2006 15:04:05"}}</span>
  <span><strong>Size</strong>{{.Size | printf "%d bytes"}}</span>
  <span><strong>Type</strong>{{.Type}}</span>
</div>
<a class="download" href="{{.MediaURL}}" download>Download</a>
<button class="btn-delete-file" onclick="deleteSingle('{{.Filename}}')">Delete file</button>
<script>
function deleteSingle(filename) {
  if (!confirm('Delete ' + filename + '?\nThis cannot be undone.')) return;
  fetch('/api/delete', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({filenames: [filename]})
  }).then(r => r.json()).then(data => {
    if (data.deleted && data.deleted.length > 0) {
      window.location.href = '/';
    } else {
      var errs = Object.values(data.errors || {}).join(', ');
      alert('Delete failed: ' + errs);
    }
  }).catch(e => alert('Network error: ' + e));
}
</script>
</body>
</html>`

const manageHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Manage Captures — Nature Cam</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body { font-family: system-ui, sans-serif; background: #1a1a1a; color: #eee; }
  header { background: #111; padding: 1rem 1.5rem; display: flex; align-items: center; gap: 1rem; border-bottom: 1px solid #222; }
  header h1 { font-size: 1.25rem; }
  header a { color: #7af; text-decoration: none; font-size: 0.85rem; margin-left: auto; }
  header a:hover { text-decoration: underline; }
  .toolbar { background: #161616; border-bottom: 1px solid #222; padding: 0.6rem 1.5rem; display: flex; gap: 0.75rem; flex-wrap: wrap; align-items: center; }
  .toolbar select, .toolbar input[type=date] { background: #1e1e1e; color: #eee; border: 1px solid #333; border-radius: 4px; padding: 0.3rem 0.5rem; font-size: 0.8rem; }
  .toolbar label { font-size: 0.8rem; color: #888; }
  .toolbar-status { margin-left: auto; font-size: 0.8rem; color: #888; }
  .action-bar { display: none; background: #1e1e1e; border-bottom: 1px solid #333; padding: 0.4rem 1.5rem; align-items: center; gap: 1rem; }
  .action-bar.visible { display: flex; }
  .sel-count { font-size: 0.85rem; color: #fa6; font-weight: 600; }
  .btn-danger { background: #4a1a1a; color: #f88; border: none; border-radius: 4px; padding: 0.3rem 0.8rem; cursor: pointer; font-size: 0.8rem; }
  .btn-danger:hover { background: #6a2a2a; }
  .btn-danger:disabled { background: #2a1a1a; color: #744; cursor: default; }
  .btn-muted { background: #2a2a2a; color: #888; border: none; border-radius: 4px; padding: 0.3rem 0.8rem; cursor: pointer; font-size: 0.8rem; }
  .btn-muted:hover { background: #333; color: #ccc; }
  .table-wrap { padding: 0 1.5rem 2rem; overflow-x: auto; }
  table { width: 100%; border-collapse: collapse; margin-top: 0.5rem; }
  thead th { text-align: left; font-size: 0.75rem; color: #888; padding: 0.5rem 0.6rem; border-bottom: 1px solid #2a2a2a; white-space: nowrap; user-select: none; }
  thead th.sortable { cursor: pointer; }
  thead th.sortable:hover { color: #ccc; }
  thead th.sort-active { color: #7af; }
  tbody tr { border-bottom: 1px solid #1e1e1e; }
  tbody tr:hover { background: #222; }
  tbody tr.selected { background: #2a2a1a; }
  tbody td { padding: 0.45rem 0.6rem; font-size: 0.8rem; vertical-align: middle; }
  .td-check { width: 36px; }
  .td-size { text-align: right; font-variant-numeric: tabular-nums; color: #aaa; }
  .td-actions { white-space: nowrap; }
  .td-actions a { color: #7af; text-decoration: none; font-size: 0.75rem; }
  .td-actions a:hover { text-decoration: underline; }
  .td-actions .del-one { background: none; border: none; color: #f66; cursor: pointer; font-size: 0.75rem; margin-left: 0.5rem; padding: 0; }
  .td-actions .del-one:hover { color: #f88; }
  .td-date { white-space: nowrap; color: #ccc; }
  .badge { font-size: 0.65rem; padding: 0.1rem 0.4rem; border-radius: 3px; }
  .badge-photo { background: #1a4a1a; color: #6f6; }
  .badge-video { background: #1a1a4a; color: #66f; }
  .badge-cam { background: #2a2a1a; color: #fa6; }
  .empty-row td { text-align: center; padding: 3rem; color: #555; }
</style>
</head>
<body>
<header>
  <h1>Manage Captures</h1>
  <a href="/config">Config</a>
  <a href="/setup">Setup</a>
  <a href="/">← Gallery</a>
</header>
<div class="toolbar">
  <label>Camera</label>
  <select id="filter-camera" onchange="renderTable()">
    <option value="">All cameras</option>
    {{range .Cameras}}<option value="{{.Name}}">{{.Name}}</option>{{end}}
  </select>
  <label>Type</label>
  <select id="filter-type" onchange="renderTable()">
    <option value="">All types</option>
    <option value="photo">Photos</option>
    <option value="video">Videos</option>
  </select>
  <label>From</label>
  <input type="date" id="filter-from" onchange="renderTable()">
  <label>To</label>
  <input type="date" id="filter-to" onchange="renderTable()">
  <span class="toolbar-status" id="toolbar-status">Loading...</span>
</div>
<div class="action-bar" id="action-bar">
  <span class="sel-count" id="sel-count"></span>
  <button class="btn-danger" id="btn-delete-sel" onclick="deleteSelected()">Delete selected</button>
  <button class="btn-muted" onclick="clearSelection()">Clear selection</button>
</div>
<div class="table-wrap">
<table>
  <thead>
    <tr>
      <th class="td-check"><input type="checkbox" id="select-all" onchange="toggleAll(this.checked)"></th>
      <th class="sortable sort-active" data-col="date" onclick="setSort('date')">Date / Time ▼</th>
      <th class="sortable" data-col="camera" onclick="setSort('camera')">Camera</th>
      <th class="sortable" data-col="type" onclick="setSort('type')">Type</th>
      <th class="sortable td-size" data-col="size" onclick="setSort('size')">Size</th>
      <th>Actions</th>
    </tr>
  </thead>
  <tbody id="tbody">
    <tr class="empty-row" id="empty-row"><td colspan="6">Loading captures...</td></tr>
  </tbody>
</table>
</div>
<script>
var allCaptures = [];
var selectedSet = new Set();
var sortCol = 'date', sortDir = 'desc';
var visibleCaptures = [];

function formatBytes(n) {
  if (n < 1024) return n + ' B';
  var units = ['KiB','MiB','GiB','TiB'], i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < units.length - 2);
  return n.toFixed(1) + ' ' + units[i];
}

function fmtDate(iso) {
  var d = new Date(iso);
  var pad = n => String(n).padStart(2,'0');
  var months = ['Jan','Feb','Mar','Apr','May','Jun','Jul','Aug','Sep','Oct','Nov','Dec'];
  return pad(d.getDate()) + ' ' + months[d.getMonth()] + ' ' + d.getFullYear() + ' ' +
         pad(d.getHours()) + ':' + pad(d.getMinutes()) + ':' + pad(d.getSeconds());
}

function applyFilters(captures) {
  var cam  = document.getElementById('filter-camera').value;
  var typ  = document.getElementById('filter-type').value;
  var from = document.getElementById('filter-from').value;
  var to   = document.getElementById('filter-to').value;
  return captures.filter(c => {
    if (cam && c.camera !== cam) return false;
    if (typ && c.type !== typ) return false;
    if (from && c.created_at.slice(0,10) < from) return false;
    if (to   && c.created_at.slice(0,10) > to)   return false;
    return true;
  });
}

function sortCaptures(captures) {
  var col = sortCol, dir = sortDir;
  return captures.slice().sort((a, b) => {
    var av, bv;
    if (col === 'date')   { av = a.created_at; bv = b.created_at; }
    else if (col === 'size')   { av = a.size_bytes; bv = b.size_bytes; }
    else if (col === 'camera') { av = a.camera || ''; bv = b.camera || ''; }
    else                       { av = a.type;   bv = b.type; }
    if (av < bv) return dir === 'asc' ? -1 : 1;
    if (av > bv) return dir === 'asc' ? 1 : -1;
    return 0;
  });
}

function setSort(col) {
  if (sortCol === col) { sortDir = sortDir === 'asc' ? 'desc' : 'asc'; }
  else { sortCol = col; sortDir = 'desc'; }
  // Update header indicators.
  document.querySelectorAll('thead th[data-col]').forEach(th => {
    th.classList.remove('sort-active');
    th.textContent = th.textContent.replace(/ [▲▼]$/, '');
  });
  var active = document.querySelector('thead th[data-col="' + col + '"]');
  if (active) {
    active.classList.add('sort-active');
    active.textContent += ' ' + (sortDir === 'asc' ? '▲' : '▼');
  }
  renderTable();
}

function renderTable() {
  var filtered = applyFilters(allCaptures);
  visibleCaptures = sortCaptures(filtered);

  var tbody = document.getElementById('tbody');
  var emptyRow = document.getElementById('empty-row');
  // Remove all rows except empty-row.
  Array.from(tbody.rows).forEach(r => { if (r.id !== 'empty-row') tbody.removeChild(r); });

  if (visibleCaptures.length === 0) {
    emptyRow.style.display = '';
    emptyRow.querySelector('td').textContent = allCaptures.length === 0 ? 'No captures found.' : 'No captures match the current filters.';
    document.getElementById('toolbar-status').textContent = '0 files';
    updateSelectAll();
    return;
  }
  emptyRow.style.display = 'none';

  var frag = document.createDocumentFragment();
  visibleCaptures.forEach(c => {
    var tr = document.createElement('tr');
    if (selectedSet.has(c.filename)) tr.classList.add('selected');

    var tdCheck = document.createElement('td');
    tdCheck.className = 'td-check';
    var cb = document.createElement('input');
    cb.type = 'checkbox';
    cb.className = 'row-check';
    cb.dataset.filename = c.filename;
    cb.checked = selectedSet.has(c.filename);
    cb.onchange = function() { toggleRow(c.filename, this.checked, tr); };
    tdCheck.appendChild(cb);

    var tdDate = document.createElement('td');
    tdDate.className = 'td-date';
    var a = document.createElement('a');
    a.href = c.view_url;
    a.textContent = fmtDate(c.created_at);
    a.style.color = '#ccc'; a.style.textDecoration = 'none';
    a.onmouseover = function() { this.style.textDecoration = 'underline'; };
    a.onmouseout  = function() { this.style.textDecoration = 'none'; };
    tdDate.appendChild(a);

    var tdCam = document.createElement('td');
    if (c.camera) {
      var s = document.createElement('span');
      s.className = 'badge badge-cam'; s.textContent = c.camera;
      tdCam.appendChild(s);
    } else { tdCam.style.color = '#555'; tdCam.textContent = '—'; }

    var tdType = document.createElement('td');
    var tb = document.createElement('span');
    tb.className = 'badge badge-' + c.type; tb.textContent = c.type;
    tdType.appendChild(tb);

    var tdSize = document.createElement('td');
    tdSize.className = 'td-size'; tdSize.textContent = formatBytes(c.size_bytes);

    var tdAct = document.createElement('td');
    tdAct.className = 'td-actions';
    var viewLink = document.createElement('a');
    viewLink.href = c.view_url; viewLink.textContent = 'View';
    var delBtn = document.createElement('button');
    delBtn.className = 'del-one'; delBtn.textContent = '✕';
    delBtn.title = 'Delete ' + c.filename;
    delBtn.onclick = function() { deleteFiles([c.filename]); };
    tdAct.appendChild(viewLink);
    tdAct.appendChild(delBtn);

    tr.append(tdCheck, tdDate, tdCam, tdType, tdSize, tdAct);
    frag.appendChild(tr);
  });
  tbody.insertBefore(frag, emptyRow);

  // Status text.
  var totalBytes = visibleCaptures.reduce((s, c) => s + c.size_bytes, 0);
  document.getElementById('toolbar-status').textContent =
    visibleCaptures.length + ' file' + (visibleCaptures.length !== 1 ? 's' : '') + ' · ' + formatBytes(totalBytes);

  updateSelectAll();
}

function toggleRow(filename, checked, tr) {
  if (checked) { selectedSet.add(filename); tr.classList.add('selected'); }
  else         { selectedSet.delete(filename); tr.classList.remove('selected'); }
  updateSelectAll();
  updateActionBar();
}

function toggleAll(checked) {
  visibleCaptures.forEach(c => {
    if (checked) selectedSet.add(c.filename);
    else         selectedSet.delete(c.filename);
  });
  renderTable();
  updateActionBar();
}

function updateSelectAll() {
  var sa = document.getElementById('select-all');
  var visibleSelected = visibleCaptures.filter(c => selectedSet.has(c.filename)).length;
  if (visibleSelected === 0) { sa.checked = false; sa.indeterminate = false; }
  else if (visibleSelected === visibleCaptures.length) { sa.checked = true; sa.indeterminate = false; }
  else { sa.checked = false; sa.indeterminate = true; }
}

function clearSelection() {
  selectedSet.clear();
  renderTable();
  updateActionBar();
}

function updateActionBar() {
  var bar = document.getElementById('action-bar');
  var n = selectedSet.size;
  if (n === 0) { bar.classList.remove('visible'); return; }
  bar.classList.add('visible');
  var totalBytes = allCaptures.filter(c => selectedSet.has(c.filename)).reduce((s, c) => s + c.size_bytes, 0);
  document.getElementById('sel-count').textContent = n + ' file' + (n !== 1 ? 's' : '') + ' selected · ' + formatBytes(totalBytes);
}

function deleteSelected() { deleteFiles([...selectedSet]); }

function deleteFiles(filenames) {
  if (filenames.length === 0) return;
  var totalBytes = allCaptures.filter(c => filenames.includes(c.filename)).reduce((s, c) => s + c.size_bytes, 0);
  if (!confirm('Delete ' + filenames.length + ' file' + (filenames.length !== 1 ? 's' : '') +
               ' (' + formatBytes(totalBytes) + ')?\nThis cannot be undone.')) return;
  var btn = document.getElementById('btn-delete-sel');
  if (btn) { btn.disabled = true; btn.textContent = 'Deleting...'; }
  fetch('/api/delete', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({filenames: filenames})
  }).then(r => r.json()).then(data => {
    (data.deleted || []).forEach(f => {
      allCaptures = allCaptures.filter(c => c.filename !== f);
      selectedSet.delete(f);
    });
    var errCount = Object.keys(data.errors || {}).length;
    renderTable();
    updateActionBar();
    if (errCount > 0) {
      document.getElementById('toolbar-status').textContent = 'Warning: ' + errCount + ' file(s) could not be deleted.';
    }
  }).catch(e => alert('Network error: ' + e))
    .finally(() => { if (btn) { btn.disabled = false; btn.textContent = 'Delete selected'; } });
}

// Load captures on page open.
fetch('/api/captures').then(r => r.json()).then(data => {
  allCaptures = data || [];
  renderTable();
}).catch(() => {
  document.getElementById('toolbar-status').textContent = 'Failed to load captures.';
  document.querySelector('#empty-row td').textContent = 'Failed to load captures.';
});
</script>
</body>
</html>`

const configEditorHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Config Editor — Nature Cam</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body { font-family: system-ui, sans-serif; background: #1a1a1a; color: #eee; display: flex; flex-direction: column; height: 100vh; }
  header { background: #111; padding: 0.75rem 1.5rem; display: flex; align-items: center; gap: 1rem; border-bottom: 1px solid #222; flex-shrink: 0; }
  header h1 { font-size: 1.1rem; }
  header a { color: #7af; text-decoration: none; font-size: 0.85rem; }
  header a:hover { text-decoration: underline; }
  header .spacer { flex: 1; }
  .toolbar { background: #161616; border-bottom: 1px solid #222; padding: 0.5rem 1.5rem; display: flex; gap: 0.75rem; align-items: center; flex-shrink: 0; }
  .btn-save { background: #1a4a2a; color: #8f8; border: none; border-radius: 4px; padding: 0.35rem 1rem; cursor: pointer; font-size: 0.85rem; font-weight: 600; }
  .btn-save:hover { background: #2a6a3a; }
  .btn-save:disabled { background: #1e2e1e; color: #4a7a4a; cursor: default; }
  #status { font-size: 0.8rem; color: #888; }
  #status.ok { color: #8f8; }
  #status.err { color: #f88; white-space: pre-wrap; }
  #status.restarting { color: #fa6; }
  .editor-wrap { flex: 1; padding: 1rem 1.5rem; overflow: hidden; display: flex; flex-direction: column; }
  textarea { flex: 1; width: 100%; background: #111; color: #ddd; border: 1px solid #2a2a2a; border-radius: 6px; padding: 0.75rem 1rem; font-family: 'Courier New', monospace; font-size: 0.85rem; line-height: 1.5; resize: none; outline: none; tab-size: 2; }
  textarea:focus { border-color: #334; }
</style>
</head>
<body>
<header>
  <h1>Config Editor</h1>
  <div class="spacer"></div>
  <a href="/setup">Setup</a>
  <a href="/manage">Manage</a>
  <a href="/">← Gallery</a>
</header>
<div class="toolbar">
  <button class="btn-save" id="save-btn" onclick="saveConfig()">Save &amp; Restart</button>
  <span id="status"></span>
</div>
<div class="editor-wrap">
  <textarea id="editor" spellcheck="false" autocomplete="off" data-tag="{{.Tag}}">{{.Content}}</textarea>
</div>
<script>
function saveConfig() {
  const btn = document.getElementById('save-btn');
  const status = document.getElementById('status');
  const editor = document.getElementById('editor');
  const yaml = editor.value;
  btn.disabled = true;
  status.className = '';
  status.textContent = 'Saving\u2026';
  fetch('/api/config', {
    method: 'POST',
    headers: {'Content-Type': 'text/plain', 'If-Match': editor.dataset.tag},
    body: yaml,
  }).then(async r => {
    const text = await r.text();
    if (!r.ok) {
      status.className = 'err';
      status.textContent = text.trim();
      btn.disabled = false;
    } else {
      editor.dataset.tag = r.headers.get('ETag') || '';
      status.className = 'restarting';
      status.textContent = 'Saved \u2014 reloading\u2026';
      const deadline = Date.now() + 30000;
      const poll = () => {
        if (Date.now() > deadline) {
          status.textContent = 'Timed out waiting for reload \u2014 try refreshing manually.';
          btn.disabled = false;
          return;
        }
        fetch('/health').then(r => {
          if (r.ok) { location.href = '/'; }
          else setTimeout(poll, 500);
        }).catch(() => setTimeout(poll, 500));
      };
      setTimeout(poll, 800);
    }
  }).catch(e => {
    status.className = 'err';
    status.textContent = 'Network error: ' + e;
    btn.disabled = false;
  });
}

// Ctrl+S / Cmd+S to save.
document.addEventListener('keydown', e => {
  if ((e.ctrlKey || e.metaKey) && e.key === 's') {
    e.preventDefault();
    saveConfig();
  }
});

// Tab inserts two spaces in the textarea.
document.getElementById('editor').addEventListener('keydown', e => {
  if (e.key === 'Tab') {
    e.preventDefault();
    const el = e.target;
    const start = el.selectionStart;
    const end = el.selectionEnd;
    el.value = el.value.slice(0, start) + '  ' + el.value.slice(end);
    el.selectionStart = el.selectionEnd = start + 2;
  }
});
</script>
</body>
</html>`
