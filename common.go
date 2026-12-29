package filtered_camera

import (
	"context"
	"sync"
	"time"

	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
)

var Family = resource.ModelNamespace("viam").WithFamily("camera")

func IsFromDataMgmt(ctx context.Context, extra map[string]interface{}) bool {
	if extra != nil && extra[data.FromDMString] == true {
		return true
	}

	return false
}

// sourceErrorReminder is how often a still-failing source camera is logged again.
const sourceErrorReminder = 10 * time.Minute

// SourceErrorTracker turns source camera failures during data capture into
// data.ErrNoCaptureToStore. A source that is down for a long time (for example a
// screenshot camera sitting at the Windows login screen) would otherwise make the data
// manager log a failed read on every capture tick. The tracker logs the outage itself:
// once when it starts, every sourceErrorReminder while it lasts, and once on recovery.
type SourceErrorTracker struct {
	mu      sync.Mutex
	failing bool
	lastLog time.Time
	now     func() time.Time
}

// NoCapture logs err as a source failure and returns data.ErrNoCaptureToStore.
func (t *SourceErrorTracker) NoCapture(logger logging.Logger, err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	switch {
	case !t.failing:
		logger.Warnf("source camera failed; skipping data capture until it recovers: %v", err)
		t.lastLog = now
	case now.Sub(t.lastLog) >= sourceErrorReminder:
		logger.Warnf("source camera still failing; data capture still skipped: %v", err)
		t.lastLog = now
	}
	t.failing = true
	return data.ErrNoCaptureToStore
}

// Recovered logs once when a failing source camera starts returning images again.
func (t *SourceErrorTracker) Recovered(logger logging.Logger) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failing {
		logger.Info("source camera recovered; data capture resumed")
		t.failing = false
	}
}

func (t *SourceErrorTracker) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}
