package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"naturecam/internal/config"
	"naturecam/internal/storage"
)

// PasswordEnv names the environment variable holding the web UI password. It
// is kept out of config.yaml because that file is in git and web-editable.
const PasswordEnv = "NATURECAM_PASSWORD"

const noPasswordMsg = "disabled: set the " + PasswordEnv + " environment variable to enable config editing and deletion"

// secure wraps the mux with cross-site request blocking and, when a password
// is set, HTTP Basic auth (any username). /health stays open for monitoring.
func (s *Server) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
			http.Error(w, "cross-origin request blocked", http.StatusForbidden)
			return
		}
		if s.password != "" && r.URL.Path != "/health" {
			_, pass, ok := r.BasicAuth()
			got, want := sha256.Sum256([]byte(pass)), sha256.Sum256([]byte(s.password))
			if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="Nature Cam", charset="UTF-8"`)
				http.Error(w, "password required", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// sameOrigin rejects state-changing requests sent by other websites. Clients
// that send neither header (curl, scripts) are not browsers and are allowed.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "":
	default:
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

// checkWebConfig limits what the web editor may change, so that it cannot be
// used to expose or overwrite files outside the captures directory.
func (s *Server) checkWebConfig(next *config.Config) error {
	if next.OutputDir != s.cfg.OutputDir {
		return fmt.Errorf("output_dir can only be changed by editing the config file on the device")
	}
	if next.HTTPAddr != s.cfg.HTTPAddr {
		return fmt.Errorf("http_addr can only be changed by editing the config file on the device")
	}
	return nil
}

// captureFile resolves name to an existing regular capture file.
func (s *Server) captureFile(name string) (string, bool) {
	full, ok := s.safeFilename(name)
	if !ok || !storage.IsCapture(name) {
		return "", false
	}
	info, err := os.Lstat(full)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return full, true
}

func deleteDisabled(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	json.NewEncoder(w).Encode(map[string]any{
		"deleted": []string{},
		"errors":  map[string]string{"delete": noPasswordMsg},
	})
}
