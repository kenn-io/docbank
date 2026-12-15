//go:build screenshots

package store

import (
	"crypto/sha256"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/docbank/document/bundle"
)

func init() {
	configureScreenshotIDs()
}

func configureScreenshotIDs() {
	screenshotID = nil
	catalogTime = Now
	reportObservationTime = Now
	archivePlan = func(p bundle.Plan) bundle.Plan { return p }
	if seed := os.Getenv("DOCBANK_SCREENSHOT_SEED"); seed != "" {
		screenshotID = fixtureIDs(seed)
		if epoch, err := time.Parse(time.RFC3339, os.Getenv("DOCBANK_FIXED_EPOCH")); err == nil {
			catalogTime = func() time.Time { return epoch }
			// Recent reports break observation-time ties with random access
			// handles. Give each fixture report a distinct instant instead.
			var reports atomic.Int64
			reportObservationTime = func() time.Time {
				return epoch.Add(time.Duration(reports.Add(1)) * time.Millisecond)
			}
			archivePlan = func(p bundle.Plan) bundle.Plan {
				p.CreatedAt, p.ExpiresAt = exportTime(epoch), exportTime(epoch.Add(10*time.Minute))
				p.Source.CreatedAt, p.Source.ExpiresAt = p.CreatedAt, p.ExpiresAt
				return p
			}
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
