package storetest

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
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func MustFile(tb testing.TB, s *store.Store, parentID int64, name, hash string, size int64, mimeType string, physical ...corestore.BlobPhysical) corestore.Node {
	tb.Helper()
	node, err := s.CreateFile(tb.Context(), parentID, name, hash, size, mimeType, physical...)
	require.NoError(tb, err)
	return node
}

func MustDir(tb testing.TB, s *store.Store, parentID int64, name string) corestore.Node {
	tb.Helper()
	node, err := s.Mkdir(tb.Context(), parentID, name)
	require.NoError(tb, err)
	return node
}

func MustNode(tb testing.TB, s *store.Store, id int64) corestore.Node {
	tb.Helper()
	node, err := s.NodeByID(tb.Context(), id)
	require.NoError(tb, err)
	return node
}

func MustNodeAt(tb testing.TB, s *store.Store, path string) corestore.Node {
	tb.Helper()
	node, err := s.NodeByPath(tb.Context(), path)
	require.NoError(tb, err)
	return node
}

func MustTrash(tb testing.TB, s *store.Store, id, revision int64) corestore.Node {
	tb.Helper()
	node, _, err := s.Trash(tb.Context(), id, revision)
	require.NoError(tb, err)
	return node
}

func MustMove(tb testing.TB, s *store.Store, id, parentID int64, name string, revision int64) corestore.Node {
	tb.Helper()
	node, _, err := s.Move(tb.Context(), id, parentID, name, revision)
	require.NoError(tb, err)
	return node
}

func MustReplace(tb testing.TB, s *store.Store, nodeID, revision int64, hash string, size int64, mimeType string, physical ...corestore.BlobPhysical) (corestore.Node, corestore.ContentVersion) {
	tb.Helper()
	node, version, err := s.ReplaceContent(tb.Context(), nodeID, revision, hash, size, mimeType, physical...)
	require.NoError(tb, err)
	return node, version
}

func MustVersion(tb testing.TB, s *store.Store, id string) corestore.ContentVersion {
	tb.Helper()
	version, err := s.ContentVersionByID(tb.Context(), id)
	require.NoError(tb, err)
	return version
}

func MustIngestRun(tb testing.TB, s *store.Store, sourceKind, description string) photostore.IngestRun {
	tb.Helper()
	run, err := s.BeginIngest(tb.Context(), sourceKind, description)
	require.NoError(tb, err)
	return run
}

func MustPerson(tb testing.TB, s *store.Store, name, origin string) photostore.Person {
	tb.Helper()
	person, err := s.CreatePerson(tb.Context(), name, origin)
	require.NoError(tb, err)
	return person
}

func MustTag(tb testing.TB, s *store.Store, name string) vaultrecord.Tag {
	tb.Helper()
	tag, err := s.CreateTag(tb.Context(), name)
	require.NoError(tb, err)
	return tag
}

func MustAssignTag(tb testing.TB, s *store.Store, tagID string, nodeID, revision int64) corestore.TagAssignmentChange {
	tb.Helper()
	change, err := s.AssignTag(tb.Context(), tagID, nodeID, revision)
	require.NoError(tb, err)
	return change
}

// MustAssetOf returns the photo asset that owns a file.
func MustAssetOf(tb testing.TB, s *store.Store, nodeID int64) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.PhotoAssetForNode(tb.Context(), nodeID)
	require.NoError(tb, err)
	return asset
}

func MustAsset(tb testing.TB, s *store.Store, id string) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.PhotoAssetByID(tb.Context(), id)
	require.NoError(tb, err)
	return asset
}

func MustHideAsset(tb testing.TB, s *store.Store, id string, revision int64, hidden bool) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.SetPhotoAssetHidden(tb.Context(), id, revision, hidden)
	require.NoError(tb, err)
	return asset
}

func MustBrowse(tb testing.TB, s *store.Store, request photostore.PhotoBrowseRequest, boundary *photostore.PhotoBrowsePosition) photostore.PhotoBrowsePage {
	tb.Helper()
	page, err := s.ListPhotoAssets(tb.Context(), request, boundary)
	require.NoError(tb, err)
	return page
}

func MustEnqueueRendition(tb testing.TB, s *store.Store, request processingstore.RenditionJobRequest) (processingstore.RenditionJob, processingstore.RenditionJobWaiter) {
	tb.Helper()
	job, waiter, err := s.EnqueueRenditionJob(tb.Context(), request)
	require.NoError(tb, err)
	return job, waiter
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// MustExec changes the catalog behind the Store's back, for states that its
// methods never write.
func MustExec(tb testing.TB, db execer, query string, args ...any) {
	tb.Helper()
	_, err := db.ExecContext(tb.Context(), query, args...)
	require.NoError(tb, err)
}

// ExportMetadata returns the catalog's portable JSONL backup.
func ExportMetadata(tb testing.TB, s *store.Store) []byte {
	tb.Helper()
	var export bytes.Buffer
	require.NoError(tb, s.ExportMetadata(tb.Context(), &export))
	return export.Bytes()
}

// RestoreMetadata imports a backup into a new empty SQLite vault.
func RestoreMetadata(t *testing.T, export []byte) *store.Store {
	t.Helper()
	restored := New(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(export)))
	return restored
}

// EditMetadataRecord returns the backup with one record changed, as a damaged or
// hostile backup would. It edits the first record of recordType that match
// accepts. A map[string]jsontext.Value record reaches fields by their JSON name.
func EditMetadataRecord[T any](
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

// GrantConsentFor records consent for exactly what an authorization asks.
func GrantConsentFor(tb testing.TB, s *store.Store, authorization processingstore.ProviderOperationAuthorizationRequest) {
	tb.Helper()
	_, err := s.GrantConsent(tb.Context(), GrantRequestForAuthorization(authorization, nil))
	require.NoError(tb, err)
}

// RevokeConsentFor revokes the principal's consent in an authorization's scope.
func RevokeConsentFor(tb testing.TB, s *store.Store, authorization processingstore.ProviderOperationAuthorizationRequest) {
	tb.Helper()
	_, err := s.RevokeConsent(tb.Context(), processingstore.ProcessingConsentRevocationRequest{
		Principal: authorization.Principal, Scope: authorization.Scope,
	})
	require.NoError(tb, err)
}
