package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
)

func TestPackageImportCancellationRemovesOnlyUnreceiptedDocuments(t *testing.T) {
	t.Parallel()
	checkPackageImportCancellationRemovesOnlyUnreceiptedDocuments(t, sqlitePackageImportCatalog)
}

func checkPackageImportCancellationRemovesOnlyUnreceiptedDocuments(t *testing.T, openCatalog openPackageImportCatalog) {
	t.Helper()
	for _, afterText := range []bool{false, true} {
		t.Run(fmt.Sprintf("after_text_publication_%t", afterText), func(t *testing.T) {
			env := buildPackageImportFixture(t, openCatalog, 2, false, false, true, "", nil)
			ctx := t.Context()
			key, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 2, "DOC-B")
			require.NoError(t, err)
			occurrence := productionstore.PackageOccurrenceID(env.PackageID, key)
			pendingPath := "/" + env.PackageID + "/" + occurrence + "-00-native.txt"
			textPath := "/" + env.PackageID + "/" + occurrence + "-01-supplied_text.txt"
			firstKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
			require.NoError(t, err)
			var cancelled bool
			var firstGeneration string
			var pending corestore.Node
			var shared corestore.Node
			cfg := env.config()
			cfg.Mutate = func(ctx context.Context, fn func() error) error {
				err := fn()
				if err != nil || cancelled {
					return err
				}
				_, err = env.Catalog.PackageImportHead(ctx, env.PackageID, firstKey)
				if errors.Is(err, corestore.ErrNotFound) {
					return nil
				}
				require.NoError(t, err)
				pending, err = env.Catalog.NodeByPath(ctx, pendingPath)
				if errors.Is(err, corestore.ErrNotFound) {
					return nil
				}
				require.NoError(t, err)
				if afterText {
					// Only publishing the second record's text advances the index after the first receipt.
					generation, err := env.Catalog.ActiveLexicalGeneration(ctx)
					require.NoError(t, err)
					require.NotEmpty(t, generation.ID)
					if firstGeneration == "" {
						firstGeneration = generation.ID
					}
					if generation.ID == firstGeneration {
						return nil
					}
				}
				// A separately imported document uses the same bytes as the
				// cancelled record. Its content must survive cancellation.
				run, err := env.Catalog.BeginIngest(ctx, "manual", "synthetic shared document")
				require.NoError(t, err)
				root, err := env.Catalog.NodeByPath(ctx, "/")
				require.NoError(t, err)
				shared, err = env.Catalog.IngestFileExact(ctx, run, root.ID, "shared.txt",
					pending.BlobHash, pending.Size, pending.MimeType, "shared.txt", "")
				require.NoError(t, err)
				_, err = env.Catalog.CancelPackageImportJob(ctx, env.Owner, env.OperationID)
				require.NoError(t, err)
				cancelled = true
				return nil
			}
			worker, err := NewPackageImportWorker(cfg)
			require.NoError(t, err)
			_, err = worker.ProcessOnce(ctx)
			require.Error(t, err)
			require.True(t, cancelled)
			pkg, err := env.Catalog.Package(ctx, env.PackageID)
			require.NoError(t, err)
			require.Equal(t, "cancelled", pkg.State)
			require.Empty(t, pkg.SnapshotID)
			_, err = env.Catalog.PackageImportHead(ctx, env.PackageID, key)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			for _, name := range []string{pendingPath, textPath} {
				_, err = env.Catalog.NodeByPath(ctx, name)
				require.ErrorIs(t, err, corestore.ErrNotFound)
			}
			_, err = env.Catalog.ContentVersionByID(ctx, pending.CurrentVersionID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			gotShared, err := env.Catalog.NodeByPath(ctx, "/shared.txt")
			require.NoError(t, err)
			require.Equal(t, shared, gotShared)
			stream, _, err := env.Blobs.OpenStreamContext(ctx, shared.BlobHash)
			require.NoError(t, err)
			content, err := io.ReadAll(stream)
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			require.Equal(t, env.Contents[1], content)
			first, err := env.Catalog.PackageImportHead(ctx, env.PackageID, firstKey)
			require.NoError(t, err)
			var receipt packageImportReceiptData
			require.NoError(t, json.Unmarshal(first.ReceiptJSON, &receipt))
			require.NotNil(t, receipt.Member)
			for _, rep := range receipt.Member.Representations {
				if rep.Status == "available" {
					_, err = env.Catalog.ContentVersionByID(ctx, rep.ContentVersionID)
					require.NoError(t, err, "committed representations must survive")
				}
			}
			require.NoError(t, env.Catalog.ValidateMetadata(ctx))
		})
	}
}

func TestPackageImportDiscardKeepsReplacedDocuments(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"cancelled", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			env := newPackageImportTestEnv(t, 2, false)
			ctx := t.Context()
			firstKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
			require.NoError(t, err)
			key, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 2, "DOC-B")
			require.NoError(t, err)
			pendingPath := "/" + env.PackageID + "/" + productionstore.PackageOccurrenceID(env.PackageID, key) + "-00-native.txt"
			var replaced corestore.ContentVersion
			cfg := env.config()
			cfg.Mutate = func(ctx context.Context, fn func() error) error {
				err := fn()
				if err != nil || replaced.ID != "" {
					return err
				}
				if _, err = env.Catalog.PackageImportHead(ctx, env.PackageID, firstKey); errors.Is(err, corestore.ErrNotFound) {
					return nil
				}
				require.NoError(t, err)
				pending, err := env.Catalog.NodeByPath(ctx, pendingPath)
				if errors.Is(err, corestore.ErrNotFound) {
					return nil
				}
				require.NoError(t, err)
				written, err := env.Blobs.WriteDetailedContext(ctx, bytes.NewReader([]byte("Synthetic user edit\n")))
				require.NoError(t, err)
				_, replaced, err = env.Catalog.ReplaceContent(ctx, pending.ID, pending.Revision,
					written.Hash, written.Size, pending.MimeType, packageImportTestPhysical(t, written))
				require.NoError(t, err)
				if outcome == "cancelled" {
					_, err = env.Catalog.CancelPackageImportJob(ctx, env.Owner, env.OperationID)
				} else {
					job, jobErr := env.Catalog.PackageImportJob(ctx, env.Owner, env.OperationID)
					require.NoError(t, jobErr)
					_, err = env.Catalog.FinishPackageImportJob(ctx, job.ID, job.Epoch, job.Token,
						"failed", "source_changed", "", nil)
				}
				require.NoError(t, err)
				return nil
			}
			worker, err := NewPackageImportWorker(cfg)
			require.NoError(t, err)
			_, err = worker.ProcessOnce(ctx)
			require.Error(t, err)
			require.NotEmpty(t, replaced.ID)
			pkg, err := env.Catalog.Package(ctx, env.PackageID)
			require.NoError(t, err)
			require.Equal(t, outcome, pkg.State)
			kept, err := env.Catalog.NodeByPath(ctx, pendingPath)
			require.NoError(t, err)
			require.Equal(t, replaced.ID, kept.CurrentVersionID)
			require.NoError(t, env.Catalog.ValidateMetadata(ctx))
		})
	}
}
