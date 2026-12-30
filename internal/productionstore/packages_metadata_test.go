package productionstore_test

import (
	"bytes"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPackageSnapshotAndManifestSurviveMetadataRestore(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	request := storetest.ValidPackageRequest(t, s)
	packageBefore, err := s.CreatePackage(t.Context(), request)
	require.NoError(t, err)
	snapshotBefore, err := s.CollectionSnapshot(t.Context(), request.SnapshotID)
	require.NoError(t, err)
	membersBefore, err := s.SnapshotMembers(t.Context(), request.SnapshotID, 0, 100)
	require.NoError(t, err)

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	packageAfter, err := restored.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, packageBefore, packageAfter)
	snapshotAfter, err := restored.CollectionSnapshot(t.Context(), request.SnapshotID)
	require.NoError(t, err)
	require.Equal(t, snapshotBefore, snapshotAfter)
	membersAfter, err := restored.SnapshotMembers(t.Context(), request.SnapshotID, 0, 100)
	require.NoError(t, err)
	require.Equal(t, membersBefore, membersAfter)
	again := storetest.ExportMetadata(t, restored)
	require.Equal(t, exported, again)
}

func TestPackageMetadataRejectsVolumeOwnerSwap(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	request := storetest.ValidPackageRequest(t, source)
	request.PackageID = "00000000-0000-4000-8000-000000000001"
	first, err := source.CreatePackage(t.Context(), request)
	require.NoError(t, err)
	request.PackageID = "00000000-0000-4000-8000-000000000002"
	request.Volumes = []productionstore.PackageVolume{{Ordinal: 1, VolumeName: "VOL001", DeclaredRoot: "VOL001",
		MappedRoot: "other-source", ResolvedRootSHA256: storetest.FakeHash("c3")}}
	second, err := source.CreatePackage(t.Context(), request)
	require.NoError(t, err)
	exported := storetest.ExportMetadata(t, source)
	control := storetest.RestoreMetadata(t, exported)
	for _, expected := range []productionstore.Package{first, second} {
		got, err := control.Package(t.Context(), expected.PackageID)
		require.NoError(t, err)
		require.Equal(t, expected, got)
	}

	lines := bytes.Split(bytes.TrimSuffix(exported, []byte("\n")), []byte("\n"))
	changed := 0
	for index, line := range lines {
		var kind struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &kind))
		if kind.Type != productionstore.MetadataPackageVolumeType {
			continue
		}
		var record productionstore.MetadataPackageVolume
		require.NoError(t, json.Unmarshal(line, &record))
		// Keep the original canonical bytes and checksum; only swap ownership.
		if record.PackageID == first.PackageID {
			record.PackageID = second.PackageID
		} else {
			require.Equal(t, second.PackageID, record.PackageID)
			record.PackageID = first.PackageID
		}
		lines[index], err = json.Marshal(record)
		require.NoError(t, err)
		changed++
	}
	require.Equal(t, 2, changed)
	target := storetest.New(t)
	pristine := storetest.ExportMetadata(t, target)
	corrupt := append(bytes.Join(lines, []byte("\n")), '\n')
	require.ErrorIs(t, target.ImportMetadata(t.Context(), bytes.NewReader(corrupt)), querystore.ErrPackageConflict)
	after := storetest.ExportMetadata(t, target)
	require.Equal(t, pristine, after, "rejected import must roll back every logical change")
}

func TestPackageMetadataRejectsMemberTamperWithRecomputedRowChecksum(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	request := storetest.ValidPackageRequest(t, s)
	_, err := s.CreatePackage(t.Context(), request)
	require.NoError(t, err)
	out := storetest.ExportMetadata(t, s)
	lines := bytes.Split(bytes.TrimSuffix(out, []byte("\n")), []byte("\n"))
	changed := false
	for index, line := range lines {
		var kind struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &kind))
		if kind.Type != productionstore.MetadataCollectionSnapshotMemberType {
			continue
		}
		var record productionstore.MetadataCollectionSnapshotMember
		require.NoError(t, json.Unmarshal(line, &record))
		member, err := canonical.Decode[querystore.CollectionSnapshotMember](record.CanonicalJSON)
		require.NoError(t, err)
		member.FrozenFieldsJSON = `{"altered":true}`
		encoded, checksum, err := productionstore.SnapshotRowBytes(member)
		require.NoError(t, err)
		record.CanonicalJSON, record.Checksum = encoded, checksum
		lines[index], err = json.Marshal(record)
		require.NoError(t, err)
		changed = true
	}
	require.True(t, changed)
	fresh := storetest.New(t)
	corrupt := append(bytes.Join(lines, []byte("\n")), '\n')
	err = fresh.ImportMetadata(t.Context(), bytes.NewReader(corrupt))
	require.Error(t, err)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}
