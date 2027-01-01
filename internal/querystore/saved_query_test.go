package querystore_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

func oversizedSavedQueryPayload() []byte {
	return []byte(`{"filters":{"paths":["/` + strings.Repeat("x", 70_000) + `"]}}`)
}

func TestSavedQueryNormalizesDescriptionLineEndings(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	created, err := s.CreateSavedQuery(t.Context(), "Multiline", "First\r\nSecond",
		querystore.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	assert.Equal(t, "First\nSecond", created.Description)

	unchanged, err := s.UpdateSavedQuery(t.Context(), created.ID, created.Revision,
		querystore.SavedQueryPatch{Description: new("First\r\nSecond")})
	require.NoError(t, err)
	assert.Equal(t, created, unchanged)

	updated, err := s.UpdateSavedQuery(t.Context(), created.ID, created.Revision,
		querystore.SavedQueryPatch{Description: new("Third\r\nFourth")})
	require.NoError(t, err)
	assert.Equal(t, "Third\nFourth", updated.Description)
	stored, err := s.SavedQueryByID(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, updated, stored)
}

func TestSavedQueryValidationAndNameCollisions(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first, err := s.CreateSavedQuery(ctx, "café", "", querystore.SavedQueryKindQuery, []byte(`{"text":"one"}`))
	require.NoError(t, err)
	_, err = s.CreateSavedQuery(ctx, "cafe\u0301", "", querystore.SavedQueryKindQuery, []byte(`{"text":"two"}`))
	require.ErrorIs(t, err, corestore.ErrExists)
	second, err := s.CreateSavedQuery(ctx, "second", "", querystore.SavedQueryKindQuery, []byte(`{"text":"two"}`))
	require.NoError(t, err)
	_, err = s.UpdateSavedQuery(ctx, second.ID, second.Revision, querystore.SavedQueryPatch{Name: new(first.Name)})
	require.ErrorIs(t, err, corestore.ErrExists)
	secondAfter, err := s.SavedQueryByID(ctx, second.ID)
	require.NoError(t, err)
	assert.Equal(t, second, secondAfter)
	boundary, err := s.CreateSavedQuery(ctx, strings.Repeat("x", 256),
		strings.Repeat("y", 4094)+"\t\n", querystore.SavedQueryKindQuery, []byte(`{"text":"boundary"}`))
	require.NoError(t, err)
	assert.Len(t, boundary.Name, 256)
	assert.Len(t, boundary.Description, 4096)

	longName := strings.Repeat("é", 129)
	longDescription := strings.Repeat("x", 4097)
	for _, test := range []struct {
		name, description, kind, payload string
	}{
		{name: "", kind: querystore.SavedQueryKindQuery, payload: `{"text":"ok"}`},
		{name: " \t\n", kind: querystore.SavedQueryKindQuery, payload: `{"text":"ok"}`},
		{name: "bad\u0000name", kind: querystore.SavedQueryKindQuery, payload: `{"text":"ok"}`},
		{name: string([]byte{0xff}), kind: querystore.SavedQueryKindQuery, payload: `{"text":"ok"}`},
		{name: longName, kind: querystore.SavedQueryKindQuery, payload: `{"text":"ok"}`},
		{name: "description", description: longDescription, kind: querystore.SavedQueryKindQuery, payload: `{"text":"ok"}`},
		{name: "description-control", description: "bad\rvalue", kind: querystore.SavedQueryKindQuery, payload: `{"text":"ok"}`},
		{name: "unknown-kind", kind: "unknown", payload: `{"text":"ok"}`},
		{name: "invalid-query", kind: querystore.SavedQueryKindQuery, payload: `{"text":"a","text":"b"}`},
		{name: "query-kind-mismatch", kind: querystore.SavedQueryKindQuery, payload: storetest.SavedHighlightPayload},
		{name: "highlight-kind-mismatch", kind: querystore.SavedQueryKindHighlightSet, payload: `{"text":"ok"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, createErr := s.CreateSavedQuery(ctx, test.name, test.description, test.kind, []byte(test.payload))
			require.ErrorIs(t, createErr, querystore.ErrInvalidSavedQuery)
		})
	}

	invalidName := string([]byte{0xff})
	_, err = s.UpdateSavedQuery(ctx, first.ID, first.Revision, querystore.SavedQueryPatch{Name: &invalidName})
	require.ErrorIs(t, err, querystore.ErrInvalidSavedQuery)
	current, err := s.SavedQueryByID(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first, current)
}

func TestSavedQueryPolicyValidationDoesNotMutateAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	created, err := s.CreateSavedQuery(t.Context(), "stable", "before",
		querystore.SavedQueryKindQuery, []byte(`{"text":"stable"}`))
	require.NoError(t, err)

	_, err = s.CreateSavedQuery(t.Context(), "unknown", "", "future_kind", []byte(`{}`))
	require.ErrorIs(t, err, querystore.ErrInvalidSavedQuery)
	_, err = s.CreateSavedQuery(t.Context(), "oversized", "", querystore.SavedQueryKindQuery,
		oversizedSavedQueryPayload())
	require.ErrorIs(t, err, querystore.ErrInvalidSavedQuery)
	_, err = s.UpdateSavedQuery(t.Context(), created.ID, created.Revision,
		querystore.SavedQueryPatch{Payload: new(oversizedSavedQueryPayload())})
	require.ErrorIs(t, err, querystore.ErrInvalidSavedQuery)

	after, err := s.SavedQueryByID(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, created, after)
	items, total, err := s.SavedQueries(t.Context(), "", 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, items, 1)
	assert.Equal(t, created, items[0])
}

func TestSavedQueryMutationsRejectActiveAuditAuthorityWithoutHidingReads(t *testing.T) {
	t.Parallel()
	for _, test := range storetest.V090UpgradeDrivers() {
		t.Run(test.Name, func(t *testing.T) {
			s := storetest.NewTestStoreWithDriver(t, test.Driver)
			created, err := s.CreateSavedQuery(t.Context(), "existing", "before",
				querystore.SavedQueryKindQuery, []byte(`{"text":"existing"}`))
			require.NoError(t, err)
			storetest.SeedInitialAuditAuthority(t, s, s.RootID())

			_, err = s.CreateSavedQuery(t.Context(), "blocked", "", querystore.SavedQueryKindQuery,
				[]byte(`{"text":"blocked"}`))
			require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
			_, err = s.UpdateSavedQuery(t.Context(), created.ID, created.Revision,
				querystore.SavedQueryPatch{Description: new("blocked")})
			require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
			_, err = s.DeleteSavedQuery(t.Context(), created.ID, created.Revision)
			require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)

			read, err := s.SavedQueryByID(t.Context(), created.ID)
			require.NoError(t, err)
			assert.Equal(t, created, read)
			page, total, err := s.SavedQueries(t.Context(), "", 10, 0)
			require.NoError(t, err)
			assert.Equal(t, 1, total)
			require.Len(t, page, 1)
			assert.Equal(t, created, page[0])
		})
	}
}
