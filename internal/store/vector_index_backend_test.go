package store

import (
	"database/sql"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/processingstore"
)

func checkVectorIndexPublicationRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := newTemplateDatabase(t)
	s, _, source := publishedVectorIndexFixture(t, openPostgresStore(t, owner, login))
	now := time.Now().UTC()
	first, found, err := s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID, source.ManifestChecksum, "builder\\one\x00", now, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	staged := stageVectorIndexForTest(t, s, first, source, now, vectorIndexPublish{})
	prior, err := s.PublishVectorIndexGeneration(t.Context(), first, staged.GenerationID, now)
	require.NoError(t, err)
	claim, found, err := s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID, source.ManifestChecksum, "next", now.Add(time.Second), time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	candidate := stageVectorIndexForTest(t, s, claim, source, now.Add(time.Second), vectorIndexPublish{Rebuild: true})

	var role string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role))
	err = pgstoretest.RevokeColumnUpdates(t.Context(), setup, pgx.Identifier{role}.Sanitize(), "vector_index_build_jobs", "lease_expires_at")
	require.NoError(t, err)
	_, err = s.PublishVectorIndexGeneration(t.Context(), claim, candidate.GenerationID, now.Add(time.Second))
	require.ErrorContains(t, err, "permission denied")
	active, err := s.ActiveVectorIndexGeneration(t.Context(), source.VectorSpaceID)
	require.NoError(t, err)
	require.Equal(t, prior, active)
	_, err = setup.ExecContext(t.Context(), "GRANT UPDATE ON documents.vector_index_build_jobs TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	published, err := s.PublishVectorIndexGeneration(t.Context(), claim, candidate.GenerationID, now.Add(time.Second))
	require.NoError(t, err)
	active, err = s.ActiveVectorIndexGeneration(t.Context(), source.VectorSpaceID)
	require.NoError(t, err)
	require.Equal(t, published, active)
}

func checkVectorIndexGenerationSnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s, _, source := publishedVectorIndexFixture(t, newPostgresQueryStore(t))
	now := time.Now().UTC()
	claim, found, err := s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID, source.ManifestChecksum, "first", now, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	staged := stageVectorIndexForTest(t, s, claim, source, now, vectorIndexPublish{})
	prior, err := s.PublishVectorIndexGeneration(t.Context(), claim, staged.GenerationID, now)
	require.NoError(t, err)
	next, found, err := s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID, source.ManifestChecksum, "second", now.Add(time.Second), time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	candidate := stageVectorIndexForTest(t, s, next, source, now.Add(time.Second), vectorIndexPublish{Rebuild: true})
	var replacement processingstore.VectorIndexGenerationRecord
	conn, err := s.DB.Conn(t.Context())
	require.NoError(t, err)
	var config *pgx.ConnConfig
	require.NoError(t, conn.Raw(func(driverConn any) error {
		pgConn, ok := driverConn.(interface{ Conn() *pgx.Conn })
		require.True(t, ok)
		config = pgConn.Conn().Config().Copy()
		return nil
	}))
	require.NoError(t, conn.Close())
	replaced := false
	config.Tracer = &afterFirstSelect{run: func() {
		var err error
		replacement, err = s.PublishVectorIndexGeneration(t.Context(), next, candidate.GenerationID, now.Add(time.Second))
		require.NoError(t, err)
		removed, err := s.ReclaimVectorIndexGenerations(t.Context(), now.Add(2*time.Second))
		require.NoError(t, err)
		require.Equal(t, 1, removed)
		replaced = true
	}}
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := New(&corestore.Core{DB: db})
	got, err := reader.ActiveVectorIndexGeneration(t.Context(), source.VectorSpaceID)
	require.NoError(t, err)
	require.True(t, replaced)
	require.Equal(t, prior, got)
	got, err = s.ActiveVectorIndexGeneration(t.Context(), source.VectorSpaceID)
	require.NoError(t, err)
	require.Equal(t, replacement, got)
}

func checkVectorReaderInvalidationRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := newTemplateDatabase(t)
	s, record, source := publishedVectorIndexFixture(t, openPostgresStore(t, owner, login))
	require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
	var role string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role))
	err := pgstoretest.RevokeColumnUpdates(t.Context(), setup, pgx.Identifier{role}.Sanitize(), "vector_membership_epochs", "revision")
	require.NoError(t, err)
	version := mustVersion(t, s, record.ContentVersionID)
	revision := s.WriteRevision()
	_, _, err = s.Trash(t.Context(), version.NodeID, corestore.UnconditionalRev)
	require.ErrorContains(t, err, "permission denied")
	node := mustNode(t, s, version.NodeID)
	require.Nil(t, node.TrashedAt)
	require.Equal(t, revision, s.WriteRevision())
	require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
	_, err = setup.ExecContext(t.Context(), "GRANT UPDATE ON documents.vector_membership_epochs TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	mustTrash(t, s, version.NodeID, corestore.UnconditionalRev)
	require.NoError(t, s.WithReadTx(t.Context(), func(tx *sql.Tx) error {
		_, err := s.VectorIndexSourceChecksumTx(t.Context(), tx, source.VectorSpaceID)
		require.ErrorIs(t, err, corestore.ErrNotFound)
		return nil
	}))
}

func checkVectorReaderRejectsConcurrentHeadReplacementPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s, _, source := publishedVectorIndexFixture(t, newPostgresQueryStore(t))
	now := time.Now().UTC()
	publishVectorIndexForTest(t, s, source.VectorSpaceID, now, vectorIndexPublish{})
	next, found, err := s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID, source.ManifestChecksum, "replacement", now, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	candidate := stageVectorIndexForTest(t, s, next, source, now, vectorIndexPublish{Rebuild: true})
	var replacement processingstore.VectorIndexGenerationRecord
	replaced := false
	reader := postgresSnapshotReader(t, s, func() {
		var err error
		replacement, err = s.PublishVectorIndexGeneration(t.Context(), next, candidate.GenerationID, now)
		require.NoError(t, err)
		removed, err := s.ReclaimVectorIndexGenerations(t.Context(), now)
		require.NoError(t, err)
		require.Equal(t, 1, removed)
		replaced = true
	})
	reader.WriteDB = s.WriteDB
	_, err = reader.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "reader", now, time.Minute)
	require.True(t, replaced)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
	var leases int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM vector_index_reader_leases`).Scan(&leases))
	require.Zero(t, leases)
	lease, err := s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "next-reader", now, time.Minute)
	require.NoError(t, err)
	require.Equal(t, replacement, lease.Generation)
}
