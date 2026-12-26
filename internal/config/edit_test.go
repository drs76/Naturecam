package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func edit(t *testing.T, raw, cam string, key CameraSetting, value string) string {
	t.Helper()
	out, err := SetCameraSetting([]byte(raw), cam, key, value)
	if err != nil {
		t.Fatalf("%s %s: %v", key, value, err)
	}
	return string(out)
}

// The shipped config must survive edits with only the expected lines changed.
func TestEditShippedConfig(t *testing.T) {
	b, err := os.ReadFile("../../config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	raw := string(b)
	got := edit(t, raw, "feeder", SettingZoom, "2.5")
	if want := strings.Replace(raw, "    zoom: 1.0\n", "    zoom: 2.5\n", 1); got != want {
		t.Error("zoom edit changed more than one line")
	}
	withZone := edit(t, raw, "feeder", SettingDetectZone, "[1, 2, 30, 40]")
	if strings.Replace(withZone, "    detect_zone: [1, 2, 30, 40]\n", "", 1) != raw {
		t.Error("zone insert changed other lines")
	}
	again := edit(t, withZone, "feeder", SettingDetectZone, "[5, 6, 30, 40]")
	if strings.Count(again, "\n    detect_zone:") != 1 {
		t.Error("zone was duplicated")
	}
	cleared := edit(t, again, "feeder", SettingDetectZone, "[]")
	if cfg, _ := LoadBytes([]byte(cleared)); len(cfg.Cameras[0].DetectZone) != 0 {
		t.Error("zone not cleared")
	}
}

func TestEditLayouts(t *testing.T) {
	block := `cameras:
  - zoom: 1.0   # wide
    name: a
    controls:
      brightness: 0.5
      contrast: 1.5
    detect_zone:
      - 1
      - 2
      - 30
      - 40
    schedule: "05:30-20:00"  # day
  - name: b
    zoom: 3.0
`
	got := edit(t, block, "a", SettingZoom, "2.0")
	got = edit(t, got, "a", SettingControls, "{contrast: 1.2}")
	got = edit(t, got, "a", SettingDetectZone, "[9, 9, 9, 9]")
	want := `cameras:
  - zoom: 2.0  # wide
    name: a
    controls: {contrast: 1.2}
    detect_zone: [9, 9, 9, 9]
    schedule: "05:30-20:00"  # day
  - name: b
    zoom: 3.0
`
	if got != want {
		t.Errorf("got:\n%s", got)
	}
	if out := edit(t, block, "b", SettingZoom, "4.0"); !strings.Contains(out, "zoom: 4.0") || !strings.Contains(out, "zoom: 1.0   # wide") {
		t.Errorf("wrong camera edited:\n%s", out)
	}
	edit(t, "camera:\n  backend: libcamera\n", "cam0", SettingZoom, "2.0")

	for name, raw := range map[string]string{
		"flow camera":    "cameras:\n  - {name: a, zoom: 1}\n",
		"missing camera": "cameras:\n  - name: b\n",
		"broken file":    "cameras: [",
	} {
		if _, err := SetCameraSetting([]byte(raw), "a", SettingZoom, "2.0"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := SetCameraSetting([]byte(block), "a", SettingZoom, "0.5"); err == nil {
		t.Error("invalid zoom accepted")
	}
}

func TestControlsYAMLAndCheck(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	shutter := 5000
	ic := ImageControls{Brightness: f(0), Contrast: f(1.25), Sharpness: f(1), EV: f(-0.5), ShutterUS: &shutter, AWB: "daylight"}
	if got := ic.YAML(); got != "{contrast: 1.25, shutter_us: 5000, ev: -0.5, awb: daylight}" {
		t.Error(got)
	}
	if err := ic.Check(); err != nil {
		t.Error(err)
	}
	for _, bad := range []ImageControls{{Contrast: f(99)}, {AWB: "daylight}\nx: 1"}, {Gain: f(-1)}} {
		if bad.Check() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestWriteFileKeepsMode(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("old"), 0600)
	if err := WriteFile(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	info, _ := os.Stat(p)
	left, _ := os.ReadDir(dir)
	if string(b) != "new" || info.Mode().Perm() != 0600 || len(left) != 1 {
		t.Errorf("%q %v %d files", b, info.Mode(), len(left))
	}
}

// Changing to another group the user belongs to needs no root, so it stands in
// for a root daemon writing a file owned by someone else.
func TestWriteFileKeepsOwner(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("old"), 0600)
	gids, _ := os.Getgroups()
	gid := -1
	for _, g := range gids {
		if g != os.Getegid() && os.Chown(p, -1, g) == nil {
			gid = g
			break
		}
	}
	if gid < 0 {
		t.Skip("needs a second group")
	}
	if err := WriteFile(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(p)
	if got := int(info.Sys().(*syscall.Stat_t).Gid); got != gid {
		t.Errorf("group %d, want %d", got, gid)
	}
}
