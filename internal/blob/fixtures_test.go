package blob

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustPlanPlacement(tb testing.TB, target *store.Store, request store.PlacementRequest) store.PlacementPlan {
	tb.Helper()
	result, err := target.PlanPlacement(tb.Context(), request)
	require.NoError(tb, err)
	return result
}

func mustStorageOperation(tb testing.TB, target *store.Store, id string) store.StorageOperation {
	tb.Helper()
	result, err := target.StorageOperation(tb.Context(), id)
	require.NoError(tb, err)
	return result
}
