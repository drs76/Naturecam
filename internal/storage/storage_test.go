package storage

import (
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCameraName(t *testing.T) {
	for name, want := range map[string]string{
		"20260330_143512_garden_photo.jpg":           "garden",
		"20260330_143512_back_garden_video.mp4":      "back_garden",
		"20260330_143512_back_garden_video.mp4.h264": "back_garden",
		"20260330_143512_photo.jpg":                  "",
	} {
		if !IsCapture(name) || CameraName(name) != want {
			t.Errorf("%s: IsCapture=%v CameraName=%q, want %q", name, IsCapture(name), CameraName(name), want)
		}
	}
	for _, name := range []string{"id_rsa", "holiday.jpg", "../20260330_143512_photo.jpg", "20260330_143512_photo.jpg.bak"} {
		if IsCapture(name) {
			t.Errorf("IsCapture(%q) = true", name)
		}
	}
}

func write(t *testing.T, dir, name string, size int, age time.Duration) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, make([]byte, size), 0644); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
}

func TestPruneDeletesOldestCapturesOnly(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "holiday.jpg", 1000, 100*time.Hour)
	write(t, dir, "20260101_000000_a_photo.jpg", 100, 3*time.Hour)
	write(t, dir, "20260101_010000_a_photo.jpg", 100, 2*time.Hour)
	write(t, dir, "20260101_020000_a_video.mp4", 100, time.Hour)

	if got, err := Prune(dir, 0); err != nil || len(got) != 0 {
		t.Fatalf("no limit: %v %v", got, err)
	}
	got, err := Prune(dir, 200)
	if err != nil || len(got) != 1 || got[0] != "20260101_000000_a_photo.jpg" {
		t.Fatalf("got %v %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "holiday.jpg")); err != nil {
		t.Error("unrelated file was deleted")
	}
}

func TestPruneKeepsFilesInUse(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "20260101_000000_a_video.mp4", 100, 0)
	if got, _ := Prune(dir, 1); len(got) != 0 {
		t.Errorf("deleted a file still being written: %v", got)
	}
}

func TestThumbnail(t *testing.T) {
	dir := t.TempDir()
	name := "20260101_000000_a_photo.jpg"
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	jpeg.Encode(f, image.NewYCbCr(image.Rect(0, 0, 4056, 3040), image.YCbCrSubsampleRatio420), nil)
	f.Close()
	path, err := Thumbnail(dir, name)
	if err != nil {
		t.Fatal(err)
	}
	in, _ := os.Open(path)
	defer in.Close()
	cfg, err := jpeg.DecodeConfig(in)
	if err != nil || cfg.Width != 480 || cfg.Height != 359 {
		t.Errorf("thumbnail %dx%d, err %v", cfg.Width, cfg.Height, err)
	}
	if err := Remove(dir, name); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("thumbnail not removed with its photo")
	}
}
