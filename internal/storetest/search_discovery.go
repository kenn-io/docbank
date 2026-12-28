package storetest

import (
	"context"
	"testing"

	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

// DiscoverUnbudgeted: Recall tests use no deadline so a loaded host cannot turn them into
// time_budget receipts. TestSearchDiscoveryCancellation and
// TestSearchDiscoveryRollbackOutcomes cover the deadline itself.
func DiscoverUnbudgeted(
	t *testing.T, s *store.Store, query string, limit int, opts querystore.SearchOptions,
) ([]querystore.SearchHit, bool, querystore.FuzzyReceipt, error) {
	t.Helper()
	deps := s.DiscoveryDependencies()
	deps.Budget = context.WithCancel
	return s.DiscoverySearchPage(t.Context(), query, limit, opts, deps)
}
