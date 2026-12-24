package motion

import (
	"math"
	"sync"
	"time"
)

// historyLen is 10 s of scores at the default 5 fps.
const historyLen = 50

// history keeps recent motion scores for the web UI. It is safe for
// concurrent use, unlike the rest of Detector.
type history struct {
	mu     sync.Mutex
	scores []float64
	last   time.Time
}

func (h *history) add(score float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.scores) == historyLen {
		h.scores = append(h.scores[:0], h.scores[1:]...)
	}
	h.scores = append(h.scores, math.Round(score*100)/100)
	h.last = time.Now()
}

func (h *history) clear() {
	h.mu.Lock()
	h.scores = nil
	h.mu.Unlock()
}

// Status is a snapshot of recent motion scores.
type Status struct {
	Threshold float64 `json:"threshold"`
	Score     float64 `json:"score"` // latest frame
	Peak      float64 `json:"peak"`  // highest of the recent frames (about 10 s)
	Live      bool    `json:"live"`  // false when no frame was scored recently
}

// Status returns the recent scores. It may be called from any goroutine.
func (d *Detector) Status() Status {
	h := &d.history
	h.mu.Lock()
	defer h.mu.Unlock()
	st := Status{Threshold: d.threshold}
	if n := len(h.scores); n > 0 {
		st.Score = h.scores[n-1]
		for _, s := range h.scores {
			st.Peak = max(st.Peak, s)
		}
		st.Live = time.Since(h.last) < 2*time.Second
	}
	return st
}
