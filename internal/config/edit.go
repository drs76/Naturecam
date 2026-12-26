package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"
)

// CameraSetting is a per-camera config key that the web UI can save.
type CameraSetting string

const (
	SettingZoom       CameraSetting = "zoom"
	SettingDetectZone CameraSetting = "detect_zone"
	SettingControls   CameraSetting = "controls"
)

// SetCameraSetting returns raw with one setting of one camera replaced. value
// is YAML on a single line. Only the lines of that setting change, so comments
// and layout elsewhere survive; re-encoding the whole file would lose them.
func SetCameraSetting(raw []byte, camera string, key CameraSetting, value string) ([]byte, error) {
	before, err := LoadBytes(raw)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	entry, err := findCamera(&doc, camera)
	if err != nil {
		return nil, err
	}

	lines := strings.Split(string(raw), "\n")
	text := string(key) + ": " + value
	if k, v := lookup(entry, string(key)); k != nil {
		start, end := k.Line-1, max(k.Line, lastLine(v))
		prefix := string([]rune(lines[start])[:k.Column-1]) // indent, or "  - "
		if v.LineComment != "" {
			text += "  " + v.LineComment
		}
		lines = append(lines[:start], append([]string{prefix + text}, lines[end:]...)...)
	} else {
		k, v := lookup(entry, "name")
		if k == nil {
			k, v = entry.Content[0], entry.Content[1]
		}
		at := max(k.Line, lastLine(v))
		line := strings.Repeat(" ", k.Column-1) + text
		lines = append(lines[:at], append([]string{line}, lines[at:]...)...)
	}
	out := []byte(strings.Join(lines, "\n"))

	// Check that the edit changed this setting and nothing else.
	after, err := LoadBytes(out)
	if err != nil {
		return nil, fmt.Errorf("saving %s would break the config: %w", key, err)
	}
	if err := after.Validate(); err != nil {
		return nil, err
	}
	clearSetting(before, camera, key)
	check, _ := LoadBytes(out)
	clearSetting(check, camera, key)
	if !reflect.DeepEqual(before, check) {
		return nil, fmt.Errorf("cannot save %s automatically; edit the config by hand", key)
	}
	return out, nil
}

func findCamera(doc *yaml.Node, camera string) (*yaml.Node, error) {
	var entry *yaml.Node
	if len(doc.Content) == 1 {
		if _, list := lookup(doc.Content[0], "cameras"); list != nil && len(list.Content) > 0 {
			for i, e := range list.Content {
				name := fmt.Sprintf("cam%d", i)
				if _, n := lookup(e, "name"); n != nil && n.Value != "" {
					name = n.Value
				}
				if name == camera {
					entry = e
				}
			}
		} else if camera == "cam0" {
			_, entry = lookup(doc.Content[0], "camera") // old single-camera format
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("camera %q is not in the config file", camera)
	}
	if entry.Kind != yaml.MappingNode || entry.Style&yaml.FlowStyle != 0 || len(entry.Content) == 0 {
		return nil, fmt.Errorf("camera %q is not written one setting per line; edit the config by hand", camera)
	}
	return entry, nil
}

func lookup(m *yaml.Node, key string) (k, v *yaml.Node) {
	if m.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == key {
				return m.Content[i], m.Content[i+1]
			}
		}
	}
	return nil, nil
}

func lastLine(n *yaml.Node) int {
	last := n.Line
	for _, c := range n.Content {
		last = max(last, lastLine(c))
	}
	return last
}

func clearSetting(c *Config, camera string, key CameraSetting) {
	reset := func(cc *CameraConfig) {
		switch key {
		case SettingZoom:
			cc.Zoom = 0
		case SettingDetectZone:
			cc.DetectZone = nil
		case SettingControls:
			cc.Controls = ImageControls{}
		}
	}
	reset(&c.Camera)
	for i := range c.Cameras {
		if c.Cameras[i].Name == camera {
			reset(&c.Cameras[i].CameraConfig)
		}
	}
}

// WriteFile replaces the config file in one step, so that a power cut cannot
// leave it half written.
func WriteFile(path string, data []byte) error {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	// Keep the owner, so that a daemon running as root does not lock the user
	// out of the file. Only root can do this; for others it is best effort.
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		_ = tmp.Chown(int(st.Uid), int(st.Gid))
	}
	if err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// ZoomYAML formats a zoom level for the config file.
func ZoomYAML(z float64) string {
	if z == float64(int(z)) {
		return strconv.FormatFloat(z, 'f', 1, 64)
	}
	return num(z)
}

// ZoneYAML formats a detection zone for the config file.
func ZoneYAML(zone []float64) string {
	parts := make([]string, len(zone))
	for i, v := range zone {
		parts[i] = num(v)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// YAML formats the controls on one line, leaving out those at their default.
func (ic ImageControls) YAML() string {
	var parts []string
	add := func(name string, v *float64, def float64) {
		if v != nil && *v != def {
			parts = append(parts, name+": "+num(*v))
		}
	}
	add("brightness", ic.Brightness, 0)
	add("contrast", ic.Contrast, 1)
	add("saturation", ic.Saturation, 1)
	add("sharpness", ic.Sharpness, 1)
	if ic.ShutterUS != nil && *ic.ShutterUS != 0 {
		parts = append(parts, fmt.Sprintf("shutter_us: %d", *ic.ShutterUS))
	}
	add("gain", ic.Gain, 0)
	add("ev", ic.EV, 0)
	if ic.AWB != "" && ic.AWB != "auto" {
		parts = append(parts, "awb: "+ic.AWB)
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// Check rejects values the camera tools would refuse. A bad value that was
// saved would stop the camera from starting.
func (ic ImageControls) Check() error {
	for _, c := range []struct {
		name     string
		v        *float64
		min, max float64
	}{
		{"brightness", ic.Brightness, -1, 1},
		{"contrast", ic.Contrast, 0, 2},
		{"saturation", ic.Saturation, 0, 2},
		{"sharpness", ic.Sharpness, 0, 2},
		{"gain", ic.Gain, 0, 16},
		{"ev", ic.EV, -10, 10},
	} {
		if c.v != nil && !(*c.v >= c.min && *c.v <= c.max) {
			return fmt.Errorf("%s must be between %g and %g", c.name, c.min, c.max)
		}
	}
	if ic.ShutterUS != nil && (*ic.ShutterUS < 0 || *ic.ShutterUS > 10_000_000) {
		return fmt.Errorf("shutter_us must be between 0 and 10000000")
	}
	switch ic.AWB {
	case "", "auto", "incandescent", "tungsten", "fluorescent", "indoor", "daylight", "cloudy":
		return nil
	}
	return fmt.Errorf("unknown awb %q", ic.AWB)
}
