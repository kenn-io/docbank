package storetest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

func PreparedPhotoTargets(ctx context.Context, t *testing.T, s *store.Store, selection photostore.PhotoSetSelection) []photostore.PhotoAuthoredEditTarget {
	t.Helper()
	prepared, err := s.PreparePhotoAuthored(ctx, selection)
	require.NoError(t, err)
	targets := make([]photostore.PhotoAuthoredEditTarget, len(prepared.Targets))
	for i, target := range prepared.Targets {
		targets[i] = photostore.PhotoAuthoredEditTarget{PhotoAuthoredTargetRevision: target.PhotoAuthoredTargetRevision}
	}
	return targets
}
