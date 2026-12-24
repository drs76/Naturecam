package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"naturecam/internal/config"
)

const photo = "20260101_000000_back_garden_photo.jpg"

func setup(t *testing.T, password string) (http.Handler, string, string) {
	t.Helper()
	t.Setenv(PasswordEnv, password)
	dir := t.TempDir()
	out := filepath.Join(dir, "captures")
	os.Mkdir(out, 0755)
	os.WriteFile(filepath.Join(out, photo), []byte("jpeg"), 0644)
	os.WriteFile(filepath.Join(out, "id_rsa"), []byte("secret"), 0644)
	os.Symlink(filepath.Join(out, "id_rsa"), filepath.Join(out, "20260101_000001_a_photo.jpg"))
	yaml := "output_dir: " + out + "\ncameras:\n  - name: feeder\n"
	path := filepath.Join(dir, "config.yaml")
	os.WriteFile(path, []byte(yaml), 0644)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, path, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, make(chan struct{}, 1))
	return s.secure(s.mux), out, yaml
}

func do(h http.Handler, method, path, body, pass string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://picam:8080"+path, strings.NewReader(body))
	if pass != "" {
		r.SetBasicAuth("any", pass)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func want(t *testing.T, what string, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Errorf("%s: got %d (%s), want %d", what, w.Code, strings.TrimSpace(w.Body.String()), code)
	}
}

func TestPasswordRequired(t *testing.T) {
	h, _, yaml := setup(t, "pw")
	for _, p := range []string{"/", "/config", "/api/config", "/api/captures", "/media/" + photo, "/thumb/" + photo} {
		want(t, p, do(h, "GET", p, "", ""), 401)
		want(t, p+" wrong", do(h, "GET", p, "", "nope"), 401)
		want(t, p+" right", do(h, "GET", p, "", "pw"), 200)
	}
	want(t, "health", do(h, "GET", "/health", "", ""), 200)
	want(t, "save", do(h, "POST", "/api/config", yaml, "pw"), 200)
}

func TestWithoutPasswordConfigAndDeleteAreOff(t *testing.T) {
	h, out, yaml := setup(t, "")
	want(t, "gallery", do(h, "GET", "/", "", ""), 200)
	want(t, "editor", do(h, "GET", "/config", "", ""), 403)
	want(t, "read", do(h, "GET", "/api/config", "", ""), 403)
	want(t, "write", do(h, "POST", "/api/config", yaml, ""), 403)
	want(t, "delete", do(h, "POST", "/api/delete", `{"filenames":["`+photo+`"]}`, ""), 403)
	if _, err := os.Stat(filepath.Join(out, photo)); err != nil {
		t.Error("photo was deleted")
	}
}

func TestCrossOriginPostsBlocked(t *testing.T) {
	h, _, yaml := setup(t, "pw")
	want(t, "origin", do(h, "POST", "/api/config", yaml, "pw", "Origin", "http://evil.example"), 403)
	want(t, "null", do(h, "POST", "/api/config", yaml, "pw", "Origin", "null"), 403)
	want(t, "fetch-site", do(h, "POST", "/api/config", yaml, "pw", "Sec-Fetch-Site", "cross-site"), 403)
	want(t, "own page", do(h, "POST", "/api/config", yaml, "pw", "Origin", "http://picam:8080"), 200)
}

func TestWebConfigCannotRedirectPaths(t *testing.T) {
	h, out, yaml := setup(t, "pw")
	want(t, "output_dir", do(h, "POST", "/api/config", strings.Replace(yaml, out, "/etc", 1), "pw"), 422)
	want(t, "http_addr", do(h, "POST", "/api/config", yaml+"http_addr: ':9'\n", "pw"), 422)
	want(t, "device", do(h, "POST", "/api/config", yaml+"    backend: v4l2\n    device: /etc/passwd\n", "pw"), 422)
	want(t, "device ..", do(h, "POST", "/api/config", yaml+"    backend: v4l2\n    device: /dev/../etc/passwd\n", "pw"), 422)
	want(t, "url", do(h, "POST", "/api/config", yaml+"    backend: mjpeg\n    url: file:///etc/passwd\n", "pw"), 422)
}

func TestTraversalDoesNotReachConfig(t *testing.T) {
	h, _, _ := setup(t, "pw")
	w := do(h, "GET", "/media/..%2fconfig.yaml", "", "pw")
	if loc := w.Header().Get("Location"); w.Code != 301 || loc != "/config.yaml" {
		t.Fatalf("got %d %q", w.Code, loc)
	}
	want(t, "redirect target", do(h, "GET", "/config.yaml", "", "pw"), 404)
}

func TestOnlyCapturesAreServedOrDeleted(t *testing.T) {
	h, out, _ := setup(t, "pw")
	for _, n := range []string{"id_rsa", "20260101_000001_a_photo.jpg"} {
		want(t, "media "+n, do(h, "GET", "/media/"+n, "", "pw"), 404)
		want(t, "view "+n, do(h, "GET", "/view/"+n, "", "pw"), 404)
	}
	do(h, "POST", "/api/delete", `{"filenames":["id_rsa","`+photo+`"]}`, "pw")
	if _, err := os.Stat(filepath.Join(out, "id_rsa")); err != nil {
		t.Error("non-capture file was deleted")
	}
	if _, err := os.Stat(filepath.Join(out, photo)); !os.IsNotExist(err) {
		t.Error("photo was not deleted")
	}
}
