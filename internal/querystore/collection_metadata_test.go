package querystore_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestCollectionLabelMetadataRoundTripsNullAndNonNull(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	named := createCollectionRun(t, source, "named.txt", "a1")
	cleared := createCollectionRun(t, source, "cleared.txt", "b2")
	name := "Portable label"
	_, err := source.SetCollectionLabel(t.Context(), named.ID(), 1, &name)
	require.NoError(t, err)
	set, err := source.SetCollectionLabel(t.Context(), cleared.ID(), 1, new("Temporary"))
	require.NoError(t, err)
	_, err = source.SetCollectionLabel(t.Context(), cleared.ID(), set.Revision, nil)
	require.NoError(t, err)

	exported := storetest.ExportMetadata(t, source)
	assert.Contains(t, string(exported), `{"type":"collection_label","ingest_id":"`+named.ID()+`","label":"Portable label","revision":2,`)
	assert.Contains(t, string(exported), `{"type":"collection_label","ingest_id":"`+cleared.ID()+`","label":null,"revision":3,`)

	target := storetest.RestoreMetadata(t, exported)
	namedLabel, err := target.CollectionLabel(t.Context(), named.ID())
	require.NoError(t, err)
	require.Equal(t, name, *namedLabel.Label)
	clearedLabel, err := target.CollectionLabel(t.Context(), cleared.ID())
	require.NoError(t, err)
	assert.Nil(t, clearedLabel.Label)
	assert.Equal(t, int64(3), clearedLabel.Revision)
	restored := storetest.ExportMetadata(t, target)
	assert.Equal(t, exported, restored)
}

func TestCollectionLabelMetadataRoundTripsAfterFinalMemberPurge(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	named := createCollectionRun(t, source, "named-purge.txt", "c1")
	cleared := createCollectionRun(t, source, "cleared-purge.txt", "d2")
	namedLabel, err := source.SetCollectionLabel(
		t.Context(), named.ID(), 1, new("Retained after purge"),
	)
	require.NoError(t, err)
	temporary, err := source.SetCollectionLabel(
		t.Context(), cleared.ID(), 1, new("Clear before purge"),
	)
	require.NoError(t, err)
	clearedLabel, err := source.SetCollectionLabel(
		t.Context(), cleared.ID(), temporary.Revision, nil,
	)
	require.NoError(t, err)

	for _, ingestID := range []string{named.ID(), cleared.ID()} {
		page, pageErr := source.CollectionMembers(t.Context(), ingestID, 10, 0)
		require.NoError(t, pageErr)
		require.Len(t, page.Items, 1)
		_, _, trashErr := source.Trash(
			t.Context(), page.Items[0].Node.ID, corestore.UnconditionalRev,
		)
		require.NoError(t, trashErr)
	}
	emptied, err := source.TrashEmpty(t.Context(), 0, true)
	require.NoError(t, err)
	require.Equal(t, int64(2), emptied.Deleted)
	var provenance int
	require.NoError(t, source.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM provenance
		WHERE ingest_id IN (?,?)`, named.ID(), cleared.ID()).Scan(&provenance))
	require.Zero(t, provenance)
	require.Equal(t, namedLabel, mustCollectionLabel(t, source, named.ID()))
	require.Equal(t, clearedLabel, mustCollectionLabel(t, source, cleared.ID()))

	exported := storetest.ExportMetadata(t, source)
	require.Contains(t, string(exported),
		`"type":"collection_label","ingest_id":"`+named.ID()+`"`)
	require.Contains(t, string(exported),
		`"type":"collection_label","ingest_id":"`+cleared.ID()+`"`)
	var backup bytes.Buffer
	snapshot, err := source.BeginMetadataSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, snapshot.ExportBackup(t.Context(), &backup))
	require.NoError(t, snapshot.Close())
	require.Contains(t, backup.String(),
		`"type":"collection_label","ingest_id":"`+named.ID()+`"`)
	require.Contains(t, backup.String(),
		`"type":"collection_label","ingest_id":"`+cleared.ID()+`"`)
	target := storetest.RestoreMetadata(t, backup.Bytes())
	require.Equal(t, namedLabel, mustCollectionLabel(t, target, named.ID()))
	require.Equal(t, clearedLabel, mustCollectionLabel(t, target, cleared.ID()))
	collections, total, err := target.Collections(t.Context(), 100, 0)
	require.NoError(t, err)
	require.Empty(t, collections)
	require.Zero(t, total)
}

func TestCollectionLabelMetadataRejectsMalformedAndCollidingRecordsAtomically(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	first := createCollectionRun(t, source, "first.txt", "a1")
	second := createCollectionRun(t, source, "second.txt", "b2")
	label := "First label"
	_, err := source.SetCollectionLabel(t.Context(), first.ID(), 1, &label)
	require.NoError(t, err)
	other := "Second label"
	_, err = source.SetCollectionLabel(t.Context(), second.ID(), 1, &other)
	require.NoError(t, err)
	exported := storetest.ExportMetadata(t, source)

	tests := []struct {
		name   string
		mutate func(string) string
	}{
		{name: "noncanonical NFC", mutate: func(input string) string {
			return strings.Replace(input, `"label":"First label"`, `"label":"Cafe\u0301"`, 1)
		}},
		{name: "zero revision", mutate: func(input string) string {
			return strings.Replace(input, `"label":"First label","revision":2`, `"label":"First label","revision":0`, 1)
		}},
		{name: "invalid time", mutate: func(input string) string {
			return strings.Replace(input, `"updated_at":"`, `"updated_at":"invalid`, 1)
		}},
		{name: "label collision", mutate: func(input string) string {
			return strings.Replace(input, `"label":"Second label"`, `"label":"First label"`, 1)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			target := storetest.New(t)
			err := target.ImportMetadata(t.Context(), strings.NewReader(test.mutate(string(exported))))
			require.Error(t, err)
			var ingests, labels int
			require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT
				(SELECT COUNT(*) FROM ingests), (SELECT COUNT(*) FROM collection_labels)`).Scan(&ingests, &labels))
			assert.Zero(t, ingests)
			assert.Zero(t, labels)
		})
	}
}

func TestCollectionLabelMetadataRejectsMaterializedVirtualState(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	run := createCollectionRun(t, source, "note.txt", "a1")
	_, err := source.SetCollectionLabel(t.Context(), run.ID(), 1, new("Temporary"))
	require.NoError(t, err)
	exported := storetest.ExportMetadata(t, source)
	malformed := strings.Replace(string(exported),
		`"label":"Temporary","revision":2`, `"label":null,"revision":1`, 1)
	require.NotEqual(t, string(exported), malformed)

	target := storetest.New(t)
	err = target.ImportMetadata(t.Context(), strings.NewReader(malformed))
	require.Error(t, err)
	var labels int
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM collection_labels`).Scan(&labels))
	assert.Zero(t, labels)
}

func TestReleasedMetadataWithoutCollectionLabelsImports(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	createCollectionRun(t, source, "note.txt", "a1")
	exported := storetest.ExportMetadata(t, source)
	lines := bytes.Split(bytes.TrimSpace(exported), []byte{'\n'})
	filtered := make([][]byte, 0, len(lines))
	for _, line := range lines {
		if !bytes.Contains(line, []byte(`"type":"collection_label"`)) {
			filtered = append(filtered, line)
		}
	}
	legacy := append(bytes.Join(filtered, []byte{'\n'}), '\n')
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(t.Context(), bytes.NewReader(legacy)))
	var labels int
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM collection_labels`).Scan(&labels))
	assert.Zero(t, labels)
}

func mustCollectionLabel(t *testing.T, s *store.Store, ingestID string) querystore.CollectionLabel {
	t.Helper()
	label, err := s.CollectionLabel(t.Context(), ingestID)
	require.NoError(t, err)
	return label
}
