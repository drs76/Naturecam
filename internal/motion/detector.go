package motion

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/jpeg" // register JPEG decoder
	"log/slog"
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

// Detector detects motion by comparing the Y (luma) plane of consecutive
// JPEG frames. It emits MotionEvents when the mean absolute difference
// exceeds the configured threshold, subject to a cooldown period.
type Detector struct {
	threshold   float64
	cooldown    time.Duration
	lastCapture time.Time
	settle      time.Duration
	settledAt   time.Time // motion is ignored until then; set on the first frame
	prevLuma    []uint8   // Y-plane of the previous frame; nil on first frame
	Events      chan MotionEvent
	logger      *slog.Logger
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

	luma := extractLuma(img)

	if d.prevLuma == nil {
		d.prevLuma = luma
		d.settledAt = time.Now().Add(d.settle)
		return nil
	}

	diff := meanAbsDiff(luma, d.prevLuma)
	d.prevLuma = luma

	d.logger.Debug("frame diff", "mean_diff", fmt.Sprintf("%.2f", diff))

	if diff > d.threshold && !time.Now().Before(d.settledAt) && time.Since(d.lastCapture) > d.cooldown {
		d.lastCapture = time.Now()
		select {
		case d.Events <- MotionEvent{DetectedAt: d.lastCapture, MeanDiff: diff}:
		default:
			// Channel full — a capture is already pending; discard this event.
		}
	}
	return nil
}

// extractLuma returns the Y (luma) channel of an image as a []uint8.
// For *image.YCbCr (standard JPEG decode output) it directly returns the
// Y slice — O(1), no pixel conversion. Other types fall back to a loop.
func extractLuma(img image.Image) []uint8 {
	switch v := img.(type) {
	case *image.YCbCr:
		// Direct slice — most efficient path, used for all standard JPEGs.
		out := make([]byte, len(v.Y))
		copy(out, v.Y)
		return out
	case *image.Gray:
		out := make([]byte, len(v.Pix))
		copy(out, v.Pix)
		return out
	default:
		b := img.Bounds()
		out := make([]uint8, b.Dx()*b.Dy())
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				r, g, bl, _ := img.At(x, y).RGBA()
				// BT.601 luma coefficients, shifted to uint8.
				out[(y-b.Min.Y)*b.Dx()+(x-b.Min.X)] = uint8((2126*r + 7152*g + 722*bl) / 10000 >> 8)
			}
		}
		return out
	}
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
