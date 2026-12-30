package storetest

import (
	"testing"

	"go.kenn.io/docbank/internal/store"
)

func WatchPhotoChanges(t *testing.T, s *store.Store) <-chan struct{} {
	t.Helper()
	events, stop := s.SubscribePhotoEvents()
	t.Cleanup(stop)
	return events
}
