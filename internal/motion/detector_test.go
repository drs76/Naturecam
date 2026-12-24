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
	d.settle = 0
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

func TestMotionIgnoredWhilePreviewSettles(t *testing.T) {
	d := NewDetector(5, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	feed := func(l uint8) {
		if err := d.ProcessFrame(frame(t, l)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ { // startup, then a preview restart
		d.Reset()
		feed(0)
		feed(200)
		if len(d.Events) != 0 {
			t.Fatal("triggered while the exposure was settling")
		}
		d.settledAt = time.Now()
		feed(0)
		if len(d.Events) != 1 {
			t.Fatal("did not trigger after settling")
		}
		<-d.Events
	}
}

func TestZoneIgnoresMotionOutside(t *testing.T) {
	// A 100x100 picture where only the 10x10 square at (x, y) changes.
	picture := func(x, y int, luma uint8) []byte {
		img := image.NewYCbCr(image.Rect(0, 0, 100, 100), image.YCbCrSubsampleRatio420)
		for i := range img.Cb {
			img.Cb[i], img.Cr[i] = 128, 128
		}
		for j := y; j < y+10; j++ {
			for i := x; i < x+10; i++ {
				img.Y[img.YOffset(i, j)] = luma
			}
		}
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 95}); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	triggers := func(z Zone, x, y int) bool {
		d := NewDetector(10, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.settle = 0
		d.SetZone(z)
		for _, l := range []uint8{0, 200} {
			if err := d.ProcessFrame(picture(x, y, l)); err != nil {
				t.Fatal(err)
			}
		}
		return len(d.Events) == 1
	}
	zone := Zone{Left: 40, Top: 40, Width: 20, Height: 20}
	if !triggers(zone, 45, 45) {
		t.Error("bird in the zone missed")
	}
	if triggers(zone, 5, 5) || triggers(zone, 80, 45) {
		t.Error("bush outside the zone triggered")
	}
	// The same bird is diluted when the whole picture is averaged.
	if triggers(Zone{}, 45, 45) {
		t.Error("expected the whole-picture average to stay below the threshold")
	}
}

func TestZoneRect(t *testing.T) {
	b := image.Rect(0, 0, 640, 480)
	for z, want := range map[Zone]image.Rectangle{
		{}:                  b,
		{0, 0, 100, 100}:    b,
		{25, 50, 50, 25}:    image.Rect(160, 240, 480, 360),
		{99.99, 0, 0.01, 1}: image.Rect(639, 0, 640, 5),
	} {
		if got := z.rect(b); got != want {
			t.Errorf("%v: got %v, want %v", z, got, want)
		}
	}
}

func TestStatus(t *testing.T) {
	d := NewDetector(300, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	feed := func(l uint8) {
		if err := d.ProcessFrame(frame(t, l)); err != nil {
			t.Fatal(err)
		}
	}
	feed(0)
	feed(200) // still settling: not scored
	if st := d.Status(); st.Live || st.Peak != 0 || st.Threshold != 300 {
		t.Errorf("while settling: %+v", st)
	}
	d.settledAt = time.Now()
	feed(100)
	feed(100)
	if st := d.Status(); !st.Live || st.Score != 0 || st.Peak < 95 || st.Peak > 105 {
		t.Errorf("after settling: %+v", st)
	}
	for i := 0; i < historyLen; i++ {
		feed(100)
	}
	if st := d.Status(); st.Peak != 0 {
		t.Errorf("old peak kept: %+v", st)
	}
	feed(0)
	d.SetZone(Zone{Width: 50, Height: 50})
	if st := d.Status(); st.Peak != 0 {
		t.Errorf("scores kept after zone change: %+v", st)
	}
}
