package pgschema

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func TestEmbeddedMigrationChainValid(t *testing.T) {
	t.Parallel()
	require.NoError(t, migrationLoadErr)
	require.NotEmpty(t, migrations)
}

func TestRejectBrokenMigrationChains(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		files []string
	}{
		{"missing version", []string{"000001_initial.up.sql", "000003_gap.up.sql"}},
		{"repeated version", []string{"000001_initial.up.sql", "000001_other.up.sql"}},
		{"down migration", []string{"000001_initial.down.sql"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := fstest.MapFS{}
			for _, name := range tc.files {
				files["migrations/"+name] = &fstest.MapFile{Data: []byte("SELECT 1;")}
			}
			_, err := loadMigrations(files)
			require.ErrorContains(t, err, "must be forward migration")
		})
	}
}

func TestRejectInvalidNamesBeforeConnecting(t *testing.T) {
	t.Parallel()
	for _, c := range []Config{
		{Schema: "", SchemaOwner: "owner"},
		{Schema: "public", SchemaOwner: "owner"},
		{Schema: "pg_temp", SchemaOwner: "owner"},
		{Schema: "information_schema", SchemaOwner: "owner"},
		{Schema: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SchemaOwner: "owner"},
		{Schema: "MixedCase", SchemaOwner: "owner"},
		{Schema: `docs"; DROP SCHEMA public; --`, SchemaOwner: "owner"},
		{Schema: "documents", SchemaOwner: ""},
		{Schema: "documents", SchemaOwner: "owner\x00"},
	} {
		_, err := Setup(t.Context(), nil, c)
		require.Error(t, err)
		_, err = Validate(t.Context(), nil, c)
		require.Error(t, err)
	}
}

func TestVectorSchemaPreservesReleased63ByteAndSuffixNames(t *testing.T) {
	t.Parallel()
	max63 := "a" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	require.Len(t, max63, 63)
	for _, schema := range []string{"documents", "documents_vectors", max63} {
		require.NoError(t, Config{Schema: schema, SchemaOwner: "owner"}.Validate())
		companion := VectorSchema(schema)
		require.True(t, identifier.MatchString(companion), "companion %q must be a valid <=63-byte identifier", companion)
		require.NotEqual(t, schema, companion)
	}
	require.Equal(t, "documents_vectors", VectorSchema("documents"))
	require.Equal(t, "documents_vectors_vectors", VectorSchema("documents_vectors"))
	// Distinct 63-byte names with the same 42-byte prefix get distinct companion names.
	other63 := max63[:62] + "c"
	require.NotEqual(t, VectorSchema(max63), VectorSchema(other63))
}

func TestVectorExtensionSupported(t *testing.T) {
	t.Parallel()
	require.False(t, VectorExtensionSupported(""))
	require.False(t, VectorExtensionSupported("0.7.4"))
	require.False(t, VectorExtensionSupported("0.8"))
	require.False(t, VectorExtensionSupported("0.8.7-beta1"))
	require.False(t, VectorExtensionSupported(" 0.8.0 "))
	require.True(t, VectorExtensionSupported("0.8.0"))
	require.True(t, VectorExtensionSupported("0.8.7"))
	require.True(t, VectorExtensionSupported("1.0.0"))
}
