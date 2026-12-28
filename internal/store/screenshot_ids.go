//go:build screenshots

package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
)

func init() {
	configureScreenshotIDs()
}

func configureScreenshotIDs() {
	corestore.ScreenshotID = nil
	corestore.CatalogTime = corestore.Now
	querystore.ReportObservationTime = corestore.Now
	productionstore.ArchivePlan = func(p bundle.Plan) bundle.Plan { return p }
	if seed := os.Getenv("DOCBANK_SCREENSHOT_SEED"); seed != "" {
		corestore.ScreenshotID = fixtureIDs(seed, fixtureIDState(seed))
		if epoch, err := time.Parse(time.RFC3339, os.Getenv("DOCBANK_FIXED_EPOCH")); err == nil {
			corestore.CatalogTime = func() time.Time { return epoch }
			// Recent reports break observation-time ties with random access
			// handles. Give each fixture report a distinct instant instead.
			var reports atomic.Int64
			querystore.ReportObservationTime = func() time.Time {
				return epoch.Add(time.Duration(reports.Add(1)) * time.Millisecond)
			}
			productionstore.ArchivePlan = func(p bundle.Plan) bundle.Plan {
				p.CreatedAt, p.ExpiresAt = productionstore.ExportTime(epoch), productionstore.ExportTime(epoch.Add(10*time.Minute))
				p.Source.CreatedAt, p.Source.ExpiresAt = p.CreatedAt, p.ExpiresAt
				return p
			}
		}
	}
}

// fixtureIDState names the file that keeps a vault's ID counters for one
// capture run, so a daemon that restarts continues its sequence instead of
// reusing identifiers the vault already holds. Each run starts with an empty
// scratch directory, so the sequence still repeats from run to run.
func fixtureIDState(seed string) string {
	home := os.Getenv("DOCBANK_HOME")
	if home == "" {
		return ""
	}
	key := sha256.Sum256([]byte(home + "\x00" + seed))
	return filepath.Join(os.TempDir(), "docbank-screenshot-ids", hex.EncodeToString(key[:16])+".json")
}

func fixtureIDs(seed, state string) func(string) string {
	var mu sync.Mutex
	var counts map[string]int
	return func(kind string) string {
		mu.Lock()
		defer mu.Unlock()
		if counts == nil {
			counts = loadFixtureIDCounts(state)
		}
		counts[kind]++
		saveFixtureIDCounts(state, counts)
		digest := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%d", seed, kind, counts[kind]))
		return corestore.FormatUUIDv4([16]byte(digest[:16]))
	}
}

func loadFixtureIDCounts(state string) map[string]int {
	counts := make(map[string]int)
	if state == "" {
		return counts
	}
	if data, err := os.ReadFile(state); err == nil {
		if err := json.Unmarshal(data, &counts); err != nil {
			panic(fmt.Sprintf("reading screenshot ID counters %s: %v", state, err))
		}
	}
	return counts
}

// saveFixtureIDCounts replaces the state file whole, so a daemon stopped
// mid-write leaves the previous counts rather than a partial file.
func saveFixtureIDCounts(state string, counts map[string]int) {
	if state == "" {
		return
	}
	data, err := json.Marshal(counts)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(state), 0o700)
	}
	if err == nil {
		err = os.WriteFile(state+".tmp", data, 0o600)
	}
	if err == nil {
		err = os.Rename(state+".tmp", state)
	}
	if err != nil {
		panic(fmt.Sprintf("saving screenshot ID counters %s: %v", state, err))
	}
}
