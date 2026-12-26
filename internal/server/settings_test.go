package server

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"naturecam/internal/config"
)

type fakeCamera struct {
	CameraController
	controls config.ImageControls
}

func (f *fakeCamera) GetControls() config.ImageControls   { return f.controls }
func (f *fakeCamera) SetControls(ic config.ImageControls) { f.controls = ic }

func TestConfigSaveRejectsStaleCopy(t *testing.T) {
	h, out, yaml := setup(t, "pw")
	path := filepath.Join(filepath.Dir(out), "config.yaml")
	tag := do(h, "GET", "/api/config", "", "pw").Header().Get("ETag")
	page := do(h, "GET", "/config", "", "pw").Body.String()
	if tag == "" || !strings.Contains(page, `data-tag="`+strings.ReplaceAll(tag, `"`, "&#34;")+`"`) {
		t.Fatalf("editor page does not carry tag %q", tag)
	}

	changed := yaml + "    zoom: 2.0\n"
	os.WriteFile(path, []byte(changed), 0644)
	want(t, "stale save", do(h, "POST", "/api/config", yaml, "pw", "If-Match", tag), 412)
	if b, _ := os.ReadFile(path); string(b) != changed {
		t.Errorf("stale save changed the file: %q", b)
	}

	tag = do(h, "GET", "/api/config", "", "pw").Header().Get("ETag")
	w := do(h, "POST", "/api/config", yaml, "pw", "If-Match", tag)
	want(t, "fresh save", w, 200)
	want(t, "second save", do(h, "POST", "/api/config", changed, "pw", "If-Match", w.Header().Get("ETag")), 200)
}

func TestControlsKeepUnusedSettings(t *testing.T) {
	for _, tc := range []struct {
		backend string
		keep    bool
	}{{"v4l2", true}, {"libcamera", false}} {
		t.Setenv(PasswordEnv, "pw")
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		os.WriteFile(path, []byte("output_dir: "+dir+"\ncameras:\n  - name: feeder\n    backend: "+tc.backend+
			"\n    device: /dev/video2\n    controls: {shutter_us: 5000, gain: 2, ev: -1, awb: daylight}\n"), 0644)
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		cam := &fakeCamera{controls: cfg.Cameras[0].Controls}
		s := New(cfg, path, slog.New(slog.NewTextHandler(io.Discard, nil)),
			map[string]CameraController{"feeder": cam}, make(chan struct{}, 1))
		h := s.secure(s.mux)
		want(t, tc.backend, do(h, "POST", "/api/controls", `{"camera":"feeder","brightness":0.5}`, "pw"), 200)
		b, _ := os.ReadFile(path)
		if !strings.Contains(string(b), "brightness: 0.5") {
			t.Errorf("%s: brightness not saved:\n%s", tc.backend, b)
		}
		for _, k := range []string{"shutter_us: 5000", "gain: 2", "ev: -1", "awb: daylight"} {
			if strings.Contains(string(b), k) != tc.keep {
				t.Errorf("%s: %q kept = %v, want %v", tc.backend, k, !tc.keep, tc.keep)
			}
		}
	}
}
