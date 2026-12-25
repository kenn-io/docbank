package daemonconn

import (
	"io"
	"os"
	"path/filepath"
	"slices"

	"go.kenn.io/docbank/internal/home"
	kitlogging "go.kenn.io/kit/logging"
)

// ServiceLogPrefix names the service's daily log files.
const ServiceLogPrefix = "docbank"

// LogRunFailure keeps a background daemon's error in the service log, which
// outlives the starter's temporary output. It creates no log folder.
func LogRunFailure(runErr error) {
	layout, err := home.Resolve()
	if err != nil {
		return
	}
	if _, err := os.Stat(layout.LogsDir()); err != nil {
		return
	}
	// The daemon has released the vault, so own it again to write. While
	// another process owns it, its log is not ours to write.
	lock, err := layout.TryLockExclusive()
	if err != nil {
		return
	}
	defer func() { _ = lock.Release() }()
	logger, result, err := kitlogging.NewLogger(kitlogging.Options{
		// The starter already gets the error on stderr.
		Stderr: io.Discard,
		File: kitlogging.FileOptions{
			Enabled:         true,
			Dir:             layout.LogsDir(),
			DailyFilePrefix: ServiceLogPrefix,
		},
	})
	if err != nil {
		return
	}
	defer func() { _ = result.Close() }()
	logger.Error("daemon stopped with an error", "error", runErr)
}

// NewestServiceLog returns the service's latest daily log, or "" without one.
func NewestServiceLog(layout home.Layout) string {
	// ReadDir sorts by name, so the last dated log is the newest.
	entries, err := os.ReadDir(layout.LogsDir())
	if err != nil {
		return ""
	}
	for _, entry := range slices.Backward(entries) {
		// The pattern is constant and valid, so Match cannot fail.
		if ok, _ := filepath.Match(ServiceLogPrefix+"-????-??-??.log", entry.Name()); ok {
			return filepath.Join(layout.LogsDir(), entry.Name())
		}
	}
	return ""
}
