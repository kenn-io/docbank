package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func ByTargetID(targets []peoplestore.DocumentEventTarget, id string) peoplestore.DocumentEventTarget {
	for _, target := range targets {
		if target.ContentVersionID == id {
			return target
		}
	}
	return peoplestore.DocumentEventTarget{}
}

func RequireDocumentEventTarget(
	t *testing.T,
	s *store.Store,
	versionID string,
) peoplestore.DocumentEventTarget {
	t.Helper()
	targets, err := s.MissingDocumentEventTargetsAfter(
		t.Context(), querystore.DocumentEventsDeriverFingerprint, "", 100,
	)
	require.NoError(t, err)
	target := ByTargetID(targets, versionID)
	require.Equal(t, versionID, target.ContentVersionID)
	return target
}
