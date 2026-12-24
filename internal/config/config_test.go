package config

import "testing"

func TestDetectZone(t *testing.T) {
	for zone, ok := range map[string]bool{
		"[]":                 true,
		"[30, 20, 40, 50]":   true,
		"[0, 0, 100, 100]":   true,
		"[30, 20, 40]":       false,
		"[70, 20, 40, 50]":   false,
		"[-1, 20, 40, 50]":   false,
		"[30, 20, 0, 50]":    false,
		"[.nan, 20, 40, 50]": false,
		"[30, 20, .inf, 50]": false,
	} {
		cfg, err := LoadBytes([]byte("cameras:\n  - name: a\n    detect_zone: " + zone + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.Validate(); (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok = %v", zone, err, ok)
		}
	}
}
