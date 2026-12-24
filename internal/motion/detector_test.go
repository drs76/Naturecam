package motion

import (
	"bytes"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"testing"
	"time"
)

func frame(t *testing.T, luma uint8) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 16, 16))
	for i := range img.Pix {
		img.Pix[i] = luma
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestCooldownStartsWhenCaptureEnds(t *testing.T) {
	d := NewDetector(5, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	motion := func() bool {
		d.Reset()
		for _, l := range []uint8{0, 200} {
			if err := d.ProcessFrame(frame(t, l)); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case <-d.Events:
			return true
		default:
			return false
		}
	}
	if !motion() {
		t.Fatal("first motion not detected")
	}
	// Simulate a capture that outlasted the cooldown.
	d.lastCapture = time.Now().Add(-2 * time.Hour)
	d.CaptureDone()
	if motion() {
		t.Error("triggered again immediately after a long capture")
	}
	d.lastCapture = time.Now().Add(-2 * time.Hour)
	if !motion() {
		t.Error("did not trigger after the cooldown")
	}
}
