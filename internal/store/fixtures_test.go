package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// The package size ceiling counts tests, so some live in package store_test.
var (
	NewTestStore, FakeHash                                       = newTestStore[*testing.T], fakeHash
	MustDir, MustFile, MustMove, MustNode, MustNodeAt, MustTrash = mustDir, mustFile, mustMove, mustNode, mustNodeAt, mustTrash
)

// The must helpers are the setup steps that tests share. Each one fails the
// test when its step fails. Call the Store method directly when its error, or
// a result that the helper leaves out, is what the test checks.

func mustFile(tb testing.TB, s *Store, parentID int64, name, hash string, size int64, mimeType string, physical ...corestore.BlobPhysical) corestore.Node {
	tb.Helper()
	node, err := s.CreateFile(tb.Context(), parentID, name, hash, size, mimeType, physical...)
	require.NoError(tb, err)
	return node
}

func mustDir(tb testing.TB, s *Store, parentID int64, name string) corestore.Node {
	tb.Helper()
	node, err := s.Mkdir(tb.Context(), parentID, name)
	require.NoError(tb, err)
	return node
}

func mustNode(tb testing.TB, s *Store, id int64) corestore.Node {
	tb.Helper()
	node, err := s.NodeByID(tb.Context(), id)
	require.NoError(tb, err)
	return node
}

func mustNodeAt(tb testing.TB, s *Store, path string) corestore.Node {
	tb.Helper()
	node, err := s.NodeByPath(tb.Context(), path)
	require.NoError(tb, err)
	return node
}

func mustTrash(tb testing.TB, s *Store, id, revision int64) corestore.Node {
	tb.Helper()
	node, _, err := s.Trash(tb.Context(), id, revision)
	require.NoError(tb, err)
	return node
}

func mustMove(tb testing.TB, s *Store, id, parentID int64, name string, revision int64) corestore.Node {
	tb.Helper()
	node, _, err := s.Move(tb.Context(), id, parentID, name, revision)
	require.NoError(tb, err)
	return node
}

func mustReplace(tb testing.TB, s *Store, nodeID, revision int64, hash string, size int64, mimeType string, physical ...corestore.BlobPhysical) (corestore.Node, corestore.ContentVersion) {
	tb.Helper()
	node, version, err := s.ReplaceContent(tb.Context(), nodeID, revision, hash, size, mimeType, physical...)
	require.NoError(tb, err)
	return node, version
}

func mustVersion(tb testing.TB, s *Store, id string) corestore.ContentVersion {
	tb.Helper()
	version, err := s.ContentVersionByID(tb.Context(), id)
	require.NoError(tb, err)
	return version
}

func mustIngestRun(tb testing.TB, s *Store, sourceKind, description string) photostore.IngestRun {
	tb.Helper()
	run, err := s.BeginIngest(tb.Context(), sourceKind, description)
	require.NoError(tb, err)
	return run
}

func mustPerson(tb testing.TB, s *Store, name, origin string) photostore.Person {
	tb.Helper()
	person, err := s.CreatePerson(tb.Context(), name, origin)
	require.NoError(tb, err)
	return person
}

func mustTag(tb testing.TB, s *Store, name string) vaultrecord.Tag {
	tb.Helper()
	tag, err := s.CreateTag(tb.Context(), name)
	require.NoError(tb, err)
	return tag
}

func mustAssignTag(tb testing.TB, s *Store, tagID string, nodeID, revision int64) corestore.TagAssignmentChange {
	tb.Helper()
	change, err := s.AssignTag(tb.Context(), tagID, nodeID, revision)
	require.NoError(tb, err)
	return change
}

// mustAssetOf returns the photo asset that owns a file.
func mustAssetOf(tb testing.TB, s *Store, nodeID int64) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.PhotoAssetForNode(tb.Context(), nodeID)
	require.NoError(tb, err)
	return asset
}

func mustAsset(tb testing.TB, s *Store, id string) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.PhotoAssetByID(tb.Context(), id)
	require.NoError(tb, err)
	return asset
}

func mustHideAsset(tb testing.TB, s *Store, id string, revision int64, hidden bool) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.SetPhotoAssetHidden(tb.Context(), id, revision, hidden)
	require.NoError(tb, err)
	return asset
}

func mustBrowse(tb testing.TB, s *Store, request photostore.PhotoBrowseRequest, boundary *photostore.PhotoBrowsePosition) photostore.PhotoBrowsePage {
	tb.Helper()
	page, err := s.ListPhotoAssets(tb.Context(), request, boundary)
	require.NoError(tb, err)
	return page
}

func mustEnqueueRendition(tb testing.TB, s *Store, request processingstore.RenditionJobRequest) (processingstore.RenditionJob, processingstore.RenditionJobWaiter) {
	tb.Helper()
	job, waiter, err := s.EnqueueRenditionJob(tb.Context(), request)
	require.NoError(tb, err)
	return job, waiter
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// mustExec changes the catalog behind the Store's back, for states that its
// methods never write.
func mustExec(tb testing.TB, db execer, query string, args ...any) {
	tb.Helper()
	_, err := db.ExecContext(tb.Context(), query, args...)
	require.NoError(tb, err)
}

// exportMetadata returns the catalog's portable JSONL backup.
func exportMetadata(tb testing.TB, s *Store) []byte {
	tb.Helper()
	var export bytes.Buffer
	require.NoError(tb, s.ExportMetadata(tb.Context(), &export))
	return export.Bytes()
}

// restoreMetadata imports a backup into a new empty SQLite vault.
func restoreMetadata(t *testing.T, export []byte) *Store {
	t.Helper()
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(export)))
	return restored
}

// editMetadataRecord returns the backup with one record changed, as a damaged or
// hostile backup would. It edits the first record of recordType that match
// accepts. A map[string]jsontext.Value record reaches fields by their JSON name.
func editMetadataRecord[T any](
	tb testing.TB, export []byte, recordType string, edit func(*T), match ...func(T) bool,
) []byte {
	tb.Helper()
	lines := bytes.Split(bytes.TrimSpace(export), []byte{'\n'})
	for index, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(tb, json.Unmarshal(line, &header))
		if header.Type != recordType {
			continue
		}
		var record T
		require.NoError(tb, json.Unmarshal(line, &record))
		if len(match) != 0 && !match[0](record) {
			continue
		}
		edit(&record)
		encoded, err := json.Marshal(record, json.Deterministic(true))
		require.NoError(tb, err)
		lines[index] = encoded
		return append(bytes.Join(lines, []byte{'\n'}), '\n')
	}
	require.FailNow(tb, "metadata record not found", recordType)
	return nil
}

// requireImportRefused imports a backup into a new vault and requires that the
// import fails with message and leaves that vault as it was.
func requireImportRefused(t *testing.T, export []byte, message string) {
	t.Helper()
	target := newTestStore(t)
	vaultID := target.VaultID()

	err := target.ImportMetadata(t.Context(), bytes.NewReader(export))
	require.ErrorContains(t, err, message)

	require.Equal(t, vaultID, target.VaultID())
	var storedVaultID string
	var nodes, imported int
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT vault_uid FROM vault_metadata WHERE singleton=1),
		(SELECT COUNT(*) FROM nodes),
		(SELECT COUNT(*) FROM tags)+(SELECT COUNT(*) FROM ingests)+(SELECT COUNT(*) FROM provenance)+
		(SELECT COUNT(*) FROM extracted_text)+(SELECT COUNT(*) FROM watch_sources)+
		(SELECT COUNT(*) FROM audit_records)+(SELECT COUNT(*) FROM audit_scopes)`,
	).Scan(&storedVaultID, &nodes, &imported))
	require.Equal(t, vaultID, storedVaultID)
	require.Equal(t, 1, nodes, "a refused import must leave only the root")
	require.Zero(t, imported, "a refused import must not keep records")
}

// grantConsentFor records consent for exactly what an authorization asks.
func grantConsentFor(tb testing.TB, s *Store, authorization processingstore.ProviderOperationAuthorizationRequest) {
	tb.Helper()
	_, err := s.GrantConsent(tb.Context(), grantRequestForAuthorization(authorization, nil))
	require.NoError(tb, err)
}

// revokeConsentFor revokes the principal's consent in an authorization's scope.
func revokeConsentFor(tb testing.TB, s *Store, authorization processingstore.ProviderOperationAuthorizationRequest) {
	tb.Helper()
	_, err := s.RevokeConsent(tb.Context(), processingstore.ProcessingConsentRevocationRequest{
		Principal: authorization.Principal, Scope: authorization.Scope,
	})
	require.NoError(tb, err)
}
