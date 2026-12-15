//go:build screenshots

package store

import (
	"crypto/sha256"
	"fmt"
	"os"
	"sync"
	"time"
)

func init() {
	configureScreenshotIDs()
}

func configureScreenshotIDs() {
	screenshotID = nil
	catalogTime = Now
	if seed := os.Getenv("DOCBANK_SCREENSHOT_SEED"); seed != "" {
		screenshotID = fixtureIDs(seed)
		if epoch, err := time.Parse(time.RFC3339, os.Getenv("DOCBANK_FIXED_EPOCH")); err == nil {
			catalogTime = func() time.Time { return epoch }
		}
	}
}

func fixtureIDs(seed string) func(string) string {
	var mu sync.Mutex
	counts := make(map[string]int)
	return func(kind string) string {
		mu.Lock()
		defer mu.Unlock()
		counts[kind]++
		digest := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%d", seed, kind, counts[kind]))
		return formatUUIDv4([16]byte(digest[:16]))
	}
}
