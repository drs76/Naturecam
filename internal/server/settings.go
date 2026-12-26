package server

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	"naturecam/internal/camera"
	"naturecam/internal/config"
	"naturecam/internal/motion"
)

var errConfigChanged = errors.New("not saved: the config file has changed since this page was opened. Copy your edits, reload the page and make them again")

// maxZoom returns the zoom limit for a configured camera. The web sliders go
// up to 8 for every model.
func (s *Server) maxZoom(name string) float64 {
	for _, e := range s.cfg.Cameras {
		if e.Name == name {
			if p, ok := camera.KnownProfiles[e.Model]; ok {
				return max(8, p.MaxZoom)
			}
		}
	}
	return 8
}

// saveSetting writes one camera setting to the config file, so that it
// survives a restart. It returns "" on success, or why it was not saved.
func (s *Server) saveSetting(cam string, key config.CameraSetting, value string) string {
	if s.password == "" {
		return "no web password is set"
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	raw, err := os.ReadFile(s.configPath)
	if err == nil {
		raw, err = config.SetCameraSetting(raw, cam, key, value)
	}
	if err == nil {
		err = config.WriteFile(s.configPath, raw)
	}
	if err != nil {
		s.logger.Warn("setting not saved", "camera", cam, "setting", key, "err", err)
		return err.Error()
	}
	s.logger.Info("setting saved", "camera", cam, "setting", key, "value", value)
	return ""
}

// configTag identifies a version of the config file, as an HTTP ETag.
func configTag(raw []byte) string {
	return fmt.Sprintf(`"%x"`, sha256.Sum256(raw))
}

// replaceConfig writes a whole new config file. If tag is not empty and the
// file is no longer the version it names, nothing is written and it returns
// errConfigChanged.
func (s *Server) replaceConfig(raw []byte, tag string) error {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if tag != "" {
		current, err := os.ReadFile(s.configPath)
		if err != nil {
			return err
		}
		if configTag(current) != tag {
			return errConfigChanged
		}
	}
	return config.WriteFile(s.configPath, raw)
}

// keepUnusedControls fills in the libcamera-only controls that a request for
// another kind of camera left out. The Setup page does not show them for those
// cameras, so saving must not drop them from the config file.
func (s *Server) keepUnusedControls(name string, ic *config.ImageControls, current config.ImageControls) {
	for _, e := range s.cfg.Cameras {
		if e.Name == name && e.Backend == config.BackendLibcamera {
			return
		}
	}
	if ic.ShutterUS == nil {
		ic.ShutterUS = current.ShutterUS
	}
	if ic.Gain == nil {
		ic.Gain = current.Gain
	}
	if ic.EV == nil {
		ic.EV = current.EV
	}
	if ic.AWB == "" {
		ic.AWB = current.AWB
	}
}

// writeApplied reports a change that is live, and whether it was also saved.
func writeApplied(w http.ResponseWriter, body map[string]any, notSaved string) {
	body["status"] = "ok"
	body["saved"] = notSaved == ""
	if notSaved != "" {
		body["save_error"] = notSaved
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

// handleAPIZone sets the motion detection zone. An empty zone means the whole
// picture.
func (s *Server) handleAPIZone(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Camera string    `json:"camera"`
		Zone   []float64 `json:"zone"`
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
	if err := config.ValidateZone(body.Zone); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cc.SetZone(body.Zone)
	notSaved := s.saveSetting(body.Camera, config.SettingDetectZone, config.ZoneYAML(body.Zone))
	writeApplied(w, map[string]any{"camera": body.Camera, "zone": body.Zone}, notSaved)
}

// handleAPIMotion returns recent motion scores, keyed by camera name.
func (s *Server) handleAPIMotion(w http.ResponseWriter, r *http.Request) {
	out := make(map[string]motion.Status, len(s.cameras))
	for name, cc := range s.cameras {
		out[name] = cc.MotionStatus()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(out)
}
