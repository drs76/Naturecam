package motion

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/jpeg" // register JPEG decoder
	"log/slog"
	"math"
	"time"
)

// MotionEvent is sent on the Events channel when motion is detected.
type MotionEvent struct {
	DetectedAt time.Time
	MeanDiff   float64 // mean absolute Y-plane difference that triggered detection
}

// settleTime is how long motion is ignored after a preview starts, while the
// camera adjusts its exposure and white balance.
const settleTime = 3 * time.Second

// Zone is the part of the picture watched for motion, as percentages of its
// width and height. The zero value is the whole picture.
type Zone struct {
	Left, Top, Width, Height float64
}

// rect converts the zone to pixels within b. It is never empty for a
// non-empty b.
func (z Zone) rect(b image.Rectangle) image.Rectangle {
	if z == (Zone{}) || b.Empty() {
		return b
	}
	x0 := b.Min.X + min(int(z.Left*float64(b.Dx())/100), b.Dx()-1)
	y0 := b.Min.Y + min(int(z.Top*float64(b.Dy())/100), b.Dy()-1)
	x1 := b.Min.X + int(math.Round((z.Left+z.Width)*float64(b.Dx())/100))
	y1 := b.Min.Y + int(math.Round((z.Top+z.Height)*float64(b.Dy())/100))
	return image.Rect(x0, y0, max(x1, x0+1), max(y1, y0+1)).Intersect(b)
}

// Detector detects motion by comparing the Y (luma) plane of consecutive
// JPEG frames. It emits MotionEvents when the mean absolute difference
// exceeds the configured threshold, subject to a cooldown period.
type Detector struct {
	threshold   float64
	cooldown    time.Duration
	lastCapture time.Time
	zone        Zone
	settle      time.Duration
	settledAt   time.Time // motion is ignored until then; set on the first frame
	prevLuma    []uint8   // Y-plane of the previous frame; nil on first frame
	Events      chan MotionEvent
	logger      *slog.Logger
	history     history
}

// NewDetector creates a Detector. threshold is the mean Y-plane difference
// (0–255) required to trigger motion. cooldown is the minimum interval
// between consecutive events.
func NewDetector(threshold float64, cooldown time.Duration, logger *slog.Logger) *Detector {
	return &Detector{
		threshold: threshold,
		cooldown:  cooldown,
		settle:    settleTime,
		Events:    make(chan MotionEvent, 1),
		logger:    logger,
	}
}

// SetZone limits detection to part of the picture. Call from the goroutine
// that calls ProcessFrame, followed by Reset if frames were already processed.
func (d *Detector) SetZone(z Zone) {
	if z != d.zone {
		d.history.clear() // old scores do not apply to the new zone
	}
	d.zone = z
}

// Reset clears the previous frame so the next ProcessFrame call starts fresh.
// Call after the preview stream is restarted to avoid false positives.
func (d *Detector) Reset() {
	d.prevLuma = nil
}

// CaptureDone restarts the cooldown, so that it is measured from the end of a
// capture. A video can last longer than the cooldown itself. Call from the
// goroutine that calls ProcessFrame.
func (d *Detector) CaptureDone() {
	d.lastCapture = time.Now()
}

// ProcessFrame decodes a JPEG frame and checks for motion against the
// previous frame. A MotionEvent is sent on Events if motion is detected
// and the cooldown has elapsed.
func (d *Detector) ProcessFrame(jpegData []byte) error {
	img, err := jpeg.Decode(bytes.NewReader(jpegData))
	if err != nil {
		return fmt.Errorf("decode jpeg: %w", err)
	}

	luma := extractLuma(img, d.zone)

	if d.prevLuma == nil {
		d.prevLuma = luma
		d.settledAt = time.Now().Add(d.settle)
		return nil
	}

	diff := meanAbsDiff(luma, d.prevLuma)
	d.prevLuma = luma

	d.logger.Debug("frame diff", "mean_diff", fmt.Sprintf("%.2f", diff))

	if time.Now().Before(d.settledAt) {
		return nil
	}
	d.history.add(diff)

	if diff > d.threshold && time.Since(d.lastCapture) > d.cooldown {
		d.lastCapture = time.Now()
		select {
		case d.Events <- MotionEvent{DetectedAt: d.lastCapture, MeanDiff: diff}:
		default:
			// Channel full — a capture is already pending; discard this event.
		}
	}
	return nil
}

// extractLuma returns the Y (luma) channel of the part of img inside zone.
// JPEGs normally decode to *image.YCbCr, whose rows are copied directly.
func extractLuma(img image.Image, zone Zone) []uint8 {
	r := zone.rect(img.Bounds())
	out := make([]uint8, 0, r.Dx()*r.Dy())
	for y := r.Min.Y; y < r.Max.Y; y++ {
		switch v := img.(type) {
		case *image.YCbCr:
			i := v.YOffset(r.Min.X, y)
			out = append(out, v.Y[i:i+r.Dx()]...)
		case *image.Gray:
			i := v.PixOffset(r.Min.X, y)
			out = append(out, v.Pix[i:i+r.Dx()]...)
		default:
			for x := r.Min.X; x < r.Max.X; x++ {
				out = append(out, color.GrayModel.Convert(img.At(x, y)).(color.Gray).Y)
			}
		}
	}
	return out
}

// meanAbsDiff computes the mean absolute difference between two luma slices.
func meanAbsDiff(a, b []uint8) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if n == 0 {
		return 0
	}
	var sum uint64
	for i := 0; i < n; i++ {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		sum += uint64(d)
	}
	return float64(sum) / float64(n)
}
