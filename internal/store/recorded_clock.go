package store

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"
)

// FixedEpochEnv names the environment variable that starts the recorded
// clock at a fixed time. Documentation captures set it so the timestamps a
// vault stores, and the screenshots that show them, repeat from run to run.
const FixedEpochEnv = "DOCBANK_FIXED_EPOCH"

type recordedClock struct {
	epoch   time.Time
	started time.Time
}

var recordedStart atomic.Pointer[recordedClock]

// Now returns the time the vault records: node, audit, lease, and expiry
// timestamps, and the comparisons against them. It is the real time unless
// StartRecordingAt set a fixed start. Deadlines and timers that never meet a
// stored time keep using the time package.
func Now() time.Time {
	if c := recordedStart.Load(); c != nil {
		return c.epoch.Add(time.Since(c.started))
	}
	return time.Now()
}

// StartRecordingAt makes Now read epoch at this moment and advance in real
// time from there, so leases and expiries still elapse normally.
func StartRecordingAt(epoch time.Time) {
	recordedStart.Store(&recordedClock{epoch: epoch.Round(0), started: time.Now()})
}

// StartFixedEpochFromEnv starts the recorded clock at the time in
// FixedEpochEnv when it is set, and returns that time. Every process that
// writes the vault calls it before opening the store: the daemon, and the
// fixture programs documentation captures run.
func StartFixedEpochFromEnv() (time.Time, error) {
	value := os.Getenv(FixedEpochEnv)
	if value == "" {
		return time.Time{}, nil
	}
	epoch, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s must be an RFC 3339 time: %w", FixedEpochEnv, err)
	}
	StartRecordingAt(epoch)
	return epoch, nil
}
