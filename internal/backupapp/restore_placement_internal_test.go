package backupapp

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func TestRecordRestoredLooseContent(t *testing.T) {
	for _, fault := range []string{"none", "encoding", "missing", "size"} {
		t.Run(fault, func(t *testing.T) {
			databasePath := filepath.Join(t.TempDir(), "docbank.db")
			metadata, err := store.Open(t.Context(), databasePath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, metadata.Close()) })
			first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
			for _, hash := range []string{first, second} {
				_, err := metadata.CreateFile(t.Context(), metadata.RootID(), hash+".txt", hash, 20, "text/plain")
				require.NoError(t, err)
			}
			receipts := []packstore.WriteResult{
				{Hash: packstore.Hash(first), Size: 20, StoredSize: 8, Encoding: packstore.LooseEncodingZstd},
				{Hash: packstore.Hash(second), Size: 20, StoredSize: 20, Encoding: packstore.LooseEncodingRaw},
			}
			switch fault {
			case "encoding":
				receipts[1].Encoding = 255
			case "missing":
				receipts[1].Hash = packstore.Hash(strings.Repeat("c", 64))
			case "size":
				receipts[1].Size = 21
				receipts[1].StoredSize = 21
			}
			err = recordRestoredLooseContent(t.Context(), databasePath, corestore.DefaultSQLiteDriver(), receipts)
			if fault == "none" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), receipts[1].Hash.String())
				switch fault {
				case "encoding":
					assert.Contains(t, err.Error(), "encoding")
				case "missing":
					require.ErrorIs(t, err, corestore.ErrNotFound)
				case "size":
					assert.Contains(t, err.Error(), "size")
				}
			}
			physical, err := metadata.PhysicalContent(t.Context(), first)
			require.NoError(t, err)
			if fault == "none" {
				assert.Equal(t, "zstd", physical.Encoding)
				assert.Equal(t, int64(8), physical.StoredBytes)
			} else {
				assert.Equal(t, "raw", physical.Encoding, "a rejected batch must leave prior authority intact")
				assert.Equal(t, int64(20), physical.StoredBytes)
			}
			physical, err = metadata.PhysicalContent(t.Context(), second)
			require.NoError(t, err)
			assert.Equal(t, "raw", physical.Encoding)
			assert.Equal(t, int64(20), physical.StoredBytes)
		})
	}
}

func TestClaimRestoreBackendFencesPostClaimPublication(t *testing.T) {
	namespace := filepath.Join(t.TempDir(), "archive")
	binding := config.StoreBindingConfig{Kind: "filesystem", Path: namespace}
	candidate := corestore.BlobStore{
		ID: "10000000-0000-4000-8000-000000000009", Name: "archive",
		OwnershipEpoch: "20000000-0000-4000-8000-000000000009",
	}
	backend, err := claimRestoreBackend(
		t.Context(), "30000000-0000-4000-8000-000000000009",
		candidate, binding, false, make(map[packstore.Ownership]string),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		if closer, ok := backend.(interface{ Close() error }); ok {
			require.NoError(t, closer.Close())
		}
	})
	inspector, err := blob.NewFilesystemBackend(namespace, nil)
	require.NoError(t, err)
	current, err := inspector.Ownership(t.Context())
	require.NoError(t, err)
	taken := current
	taken.Epoch = "20000000-0000-4000-8000-000000000010"
	require.NoError(t, inspector.ReplaceOwnership(t.Context(), taken, &current))
	require.NoError(t, inspector.Close())

	_, err = backend.PublishLoose(
		t.Context(),
		packstore.Hash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		bytes.NewReader([]byte("x")),
		packstore.PublishOptions{ExpectedSize: 1, SizeKnown: true},
	)
	require.ErrorIs(t, err, packstore.ErrStoreFenced)
}

func TestRestoredRenditionVerificationPreservesPreparedHandoff(t *testing.T) {
	target := t.TempDir()
	databasePath := filepath.Join(target, "docbank.db")
	metadata, err := store.Open(t.Context(), databasePath)
	require.NoError(t, err)
	file, err := metadata.CreateFile(t.Context(), metadata.RootID(), "people.txt", strings.Repeat("a", 64), 1, "text/plain")
	require.NoError(t, err)
	next := store.NewPackCatalog(metadata).PrimaryOwnership()
	require.NoError(t, metadata.Close())

	priorDatabaseDigest := ""
	handoff, err := blob.NewPrimaryRestoreHandoff(
		filepath.Join(target, "blobs"), next, &priorDatabaseDigest,
	)
	require.NoError(t, err)
	require.NoError(t, handoff.Prepare(t.Context()))
	require.NoError(t, verifyRestoredRenditionHeads(
		t.Context(), target, databasePath, corestore.DefaultSQLiteDriver(), true,
	))
	metadata, err = store.Open(t.Context(), databasePath)
	require.NoError(t, err)
	_, head, err := metadata.DocumentPeopleForVersion(t.Context(), file.CurrentVersionID)
	require.NoError(t, err)
	require.Equal(t, "published", head.State)
	require.NoError(t, metadata.Close())

	pending, err := blob.PrimaryRestoreHandoffPending(filepath.Join(target, "blobs"))
	require.NoError(t, err)
	require.True(t, pending, "verification must leave crash recovery authority intact")
	require.NoError(t, RecoverInterruptedPrimaryHandoff(t.Context(), target, corestore.DefaultSQLiteDriver()))
}

func TestInterruptedRestoreResetsControlsOnlyAfterPublication(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprintf("published=%t", published), func(t *testing.T) {
			target := t.TempDir()
			path := filepath.Join(target, "docbank.db")
			metadata, err := store.Open(t.Context(), path)
			require.NoError(t, err)
			paused, err := metadata.SetLaneControl(t.Context(), processingstore.LaneControl{Lane: processingstore.VisualPreviewLane, Paused: true, Concurrency: 3}, 1)
			require.NoError(t, err)
			physical, err := blob.New(store.NewPackCatalog(metadata), filepath.Join(target, "blobs"))
			require.NoError(t, err)
			require.NoError(t, physical.Close())
			require.NoError(t, metadata.Close())
			controlsPath := filepath.Join(target, "lane-controls.json")
			controls, err := os.ReadFile(controlsPath)
			require.NoError(t, err)
			priorDigest, err := restoreDatabaseDigest(path)
			require.NoError(t, err)
			staged := filepath.Join(target, "replacement.db")
			nextMetadata, err := store.Open(t.Context(), staged)
			require.NoError(t, err)
			next := store.NewPackCatalog(nextMetadata).PrimaryOwnership()
			require.NoError(t, nextMetadata.Close())
			handoff, err := blob.NewPrimaryRestoreHandoff(filepath.Join(target, "blobs"), next, &priorDigest)
			require.NoError(t, err)
			require.NoError(t, handoff.Prepare(t.Context()))
			if published {
				require.NoError(t, atomicfile.Replace(staged, path))
			}
			require.NoError(t, RecoverInterruptedPrimaryHandoff(t.Context(), target, corestore.DefaultSQLiteDriver()))
			pending, err := blob.PrimaryRestoreHandoffPending(filepath.Join(target, "blobs"))
			require.NoError(t, err)
			require.False(t, pending)
			if !published {
				retained, err := os.ReadFile(controlsPath)
				require.NoError(t, err)
				require.Equal(t, controls, retained)
			}
			metadata, err = store.Open(t.Context(), path)
			require.NoError(t, err)
			defer func() { require.NoError(t, metadata.Close()) }()
			current, err := metadata.LaneControl(t.Context(), processingstore.VisualPreviewLane)
			require.NoError(t, err)
			if published {
				require.Equal(t, processingstore.LaneControl{Lane: processingstore.VisualPreviewLane, Concurrency: 1, Revision: 1}, current)
			} else {
				require.Equal(t, paused, current)
			}
		})
	}
}

func TestPrepareRestoreMappingsRejectsOverlappingFilesystemNamespaces(t *testing.T) {
	root := t.TempDir()
	manifest := placementManifest{Stores: []placementStore{
		{ID: "10000000-0000-4000-8000-000000000001"},
		{ID: "10000000-0000-4000-8000-000000000002"},
	}}
	mapping := RestoreStoreMap{
		Version: RestoreStoreMapVersion,
		Stores: []RestoreStoreMapping{
			{
				SourceID: manifest.Stores[0].ID, Name: "first", Binding: "first",
			},
			{
				SourceID: manifest.Stores[1].ID, Name: "second", Binding: "second",
			},
		},
	}
	bindings := map[string]config.StoreBindingConfig{
		"first": {
			Kind: "filesystem", Path: filepath.Join(root, "archive"),
		},
		"second": {
			Kind: "filesystem", Path: filepath.Join(root, "archive", "nested"),
		},
	}

	_, err := prepareRestoreMappings(
		t.Context(), filepath.Join(root, "restore"), mapping, manifest, bindings, nil,
	)
	require.ErrorContains(t, err, "overlaps")
}

func TestPrepareRestoreMappingsRejectsInvalidAndPrimaryStoreNames(t *testing.T) {
	manifest := placementManifest{Stores: []placementStore{{
		ID: "10000000-0000-4000-8000-000000000001",
	}}}
	for _, name := range []string{"bad\nname", "primary"} {
		t.Run(name, func(t *testing.T) {
			mapping := RestoreStoreMap{
				Version: RestoreStoreMapVersion,
				Stores: []RestoreStoreMapping{{
					SourceID: manifest.Stores[0].ID,
					Name:     name, Binding: "archive",
				}},
			}
			_, err := prepareRestoreMappings(
				t.Context(), t.TempDir(), mapping, manifest,
				map[string]config.StoreBindingConfig{
					"archive": {Kind: "filesystem", Path: t.TempDir()},
				}, nil,
			)
			require.Error(t, err)
		})
	}
}

func TestPrepareRestoreMappingsRejectsOverlappingS3Prefixes(t *testing.T) {
	manifest := placementManifest{Stores: []placementStore{
		{ID: "10000000-0000-4000-8000-000000000001"},
		{ID: "10000000-0000-4000-8000-000000000002"},
	}}
	mapping := RestoreStoreMap{
		Version: RestoreStoreMapVersion,
		Stores: []RestoreStoreMapping{
			{
				SourceID: manifest.Stores[0].ID, Name: "first", Binding: "first",
			},
			{
				SourceID: manifest.Stores[1].ID, Name: "second", Binding: "second",
			},
		},
	}
	bindings := map[string]config.StoreBindingConfig{
		"first": {
			Kind: "s3", Endpoint: "https://objects.example",
			Bucket: "archive", Prefix: "docbank",
		},
		"second": {
			Kind: "s3", Endpoint: "https://OBJECTS.EXAMPLE/",
			Bucket: "archive", Prefix: "docbank/nested",
		},
	}

	_, err := prepareRestoreMappings(t.Context(), t.TempDir(), mapping, manifest, bindings, nil)
	require.ErrorContains(t, err, "overlaps")
}

func TestPrepareRestoreMappingsRejectsImplicitAndExplicitAWSEndpoints(t *testing.T) {
	manifest := placementManifest{Stores: []placementStore{
		{ID: "10000000-0000-4000-8000-000000000001"},
		{ID: "10000000-0000-4000-8000-000000000002"},
	}}
	mapping := RestoreStoreMap{
		Version: RestoreStoreMapVersion,
		Stores: []RestoreStoreMapping{
			{
				SourceID: manifest.Stores[0].ID, Name: "first", Binding: "first",
			},
			{
				SourceID: manifest.Stores[1].ID, Name: "second", Binding: "second",
			},
		},
	}
	bindings := map[string]config.StoreBindingConfig{
		"first": {
			Kind: "s3", Region: "us-east-1", Bucket: "archive",
			Prefix: "docbank",
		},
		"second": {
			Kind: "s3", Endpoint: "https://s3.us-east-1.amazonaws.com",
			Region: "us-east-1", Bucket: "archive", Prefix: "docbank/nested",
		},
	}

	_, err := prepareRestoreMappings(t.Context(), t.TempDir(), mapping, manifest, bindings, nil)
	require.ErrorContains(t, err, "overlaps")
}

func TestPrepareRestoreMappingsRejectsProtectedFilesystemNamespaces(t *testing.T) {
	root := t.TempDir()
	manifest := placementManifest{Stores: []placementStore{{
		ID: "10000000-0000-4000-8000-000000000001",
	}}}
	mapping := RestoreStoreMap{
		Version: RestoreStoreMapVersion,
		Stores: []RestoreStoreMapping{{
			SourceID: manifest.Stores[0].ID, Name: "archive", Binding: "archive",
		}},
	}
	for _, protected := range []string{
		filepath.Join(root, "live-vault"), filepath.Join(root, "backup-repository"),
	} {
		t.Run(filepath.Base(protected), func(t *testing.T) {
			bindings := map[string]config.StoreBindingConfig{
				"archive": {Kind: "filesystem", Path: filepath.Join(protected, "secondary")},
			}
			_, err := prepareRestoreMappings(
				t.Context(), filepath.Join(root, "restore"), mapping, manifest, bindings,
				[]string{
					filepath.Join(root, "live-vault"),
					filepath.Join(root, "backup-repository"),
				},
			)
			require.ErrorContains(t, err, "protected storage")
		})
	}
}

func TestCanonicalS3EndpointUsesAWSSDKPartitions(t *testing.T) {
	tests := []struct {
		name      string
		region    string
		endpoint  string
		partition string
	}{
		{
			name: "commercial", region: "us-east-1",
			endpoint: "https://s3.us-east-1.amazonaws.com", partition: "aws",
		},
		{
			name: "default region", endpoint: "https://s3.us-east-1.amazonaws.com",
			partition: "aws",
		},
		{
			name: "china", region: "cn-north-1",
			endpoint: "https://s3.cn-north-1.amazonaws.com.cn", partition: "aws-cn",
		},
		{
			name: "govcloud", region: "us-gov-west-1",
			endpoint: "https://s3.us-gov-west-1.amazonaws.com", partition: "aws-us-gov",
		},
		{
			name: "european sovereign", region: "eusc-de-east-1",
			endpoint: "https://s3.eusc-de-east-1.amazonaws.eu", partition: "aws-eusc",
		},
		{
			name: "iso", region: "us-iso-east-1",
			endpoint: "https://s3.us-iso-east-1.c2s.ic.gov", partition: "aws-iso",
		},
		{
			name: "iso b", region: "us-isob-east-1",
			endpoint: "https://s3.us-isob-east-1.sc2s.sgov.gov", partition: "aws-iso-b",
		},
		{
			name: "iso e", region: "eu-isoe-west-1",
			endpoint: "https://s3.eu-isoe-west-1.cloud.adc-e.uk", partition: "aws-iso-e",
		},
		{
			name: "iso f", region: "us-isof-south-1",
			endpoint: "https://s3.us-isof-south-1.csp.hci.ic.gov", partition: "aws-iso-f",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			implicit, err := canonicalS3Endpoint("", test.region)
			require.NoError(t, err)
			require.Equal(t, test.partition, implicit)
			explicit, err := canonicalS3Endpoint(test.endpoint, test.region)
			require.NoError(t, err)
			require.Equal(t, test.partition, explicit)
		})
	}

	commercial, err := canonicalS3Endpoint("", "us-east-1")
	require.NoError(t, err)
	govCloud, err := canonicalS3Endpoint(
		"https://s3.us-gov-west-1.amazonaws.com", "us-gov-west-1",
	)
	require.NoError(t, err)
	require.NotEqual(t, commercial, govCloud)
}

func TestApplyRestorePlacementRejectsCaseInsensitiveFilesystemAliasClaim(t *testing.T) {
	root := t.TempDir()
	probe := filepath.Join(root, "CaseProbe")
	require.NoError(t, os.WriteFile(probe, []byte("probe"), 0o600))
	if _, err := os.Stat(filepath.Join(root, "caseprobe")); errors.Is(err, fs.ErrNotExist) {
		t.Skip("test requires a case-insensitive filesystem")
	} else {
		require.NoError(t, err)
	}

	first := corestore.BlobStore{
		ID:             "10000000-0000-4000-8000-000000000001",
		Name:           "first",
		OwnershipEpoch: "20000000-0000-4000-8000-000000000001",
	}
	second := corestore.BlobStore{
		ID:             "10000000-0000-4000-8000-000000000002",
		Name:           "second",
		OwnershipEpoch: "20000000-0000-4000-8000-000000000002",
	}
	claims := make(map[packstore.Ownership]string)
	firstBackend, err := claimRestoreBackend(
		t.Context(), "30000000-0000-4000-8000-000000000001", first,
		config.StoreBindingConfig{
			Kind: "filesystem", Path: filepath.Join(root, "Archive"),
		},
		false, claims,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		if closer, ok := firstBackend.(interface{ Close() error }); ok {
			require.NoError(t, closer.Close())
		}
	})

	_, err = claimRestoreBackend(
		t.Context(), "30000000-0000-4000-8000-000000000001", second,
		config.StoreBindingConfig{
			Kind: "filesystem", Path: filepath.Join(root, "archive"),
		},
		true, claims,
	)
	require.ErrorContains(t, err, "already claimed by target store")

	claimed, err := blob.NewFilesystemBackend(
		filepath.Join(root, "Archive"), nil,
	)
	require.NoError(t, err)
	actual, err := claimed.Ownership(t.Context())
	require.NoError(t, err)
	asserted := packstore.Ownership{
		Format: packstore.OwnershipFormatV1,
		Vault:  "30000000-0000-4000-8000-000000000001",
		Store:  packstore.StoreID(first.ID),
		Epoch:  first.OwnershipEpoch,
	}
	require.Equal(t, asserted, actual)
	require.NoError(t, claimed.Close())
}
