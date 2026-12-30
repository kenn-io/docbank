package querystore_test

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestDuplicatesFindsOnlyLiveCurrentContent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	duplicateHash := storetest.FakeHash("11")
	replacementHash := storetest.FakeHash("22")
	singleHash := storetest.FakeHash("23")

	firstRun := storetest.MustIngestRun(t, s, "cli", "First synthetic import")
	first := storetest.MustIngestExact(t, s, firstRun, s.RootID(), "first.txt",
		duplicateHash, 12, "text/plain", "/synthetic/first.txt", "")
	secondRun := storetest.MustIngestRun(t, s, "cli", "Second synthetic import")
	second := storetest.MustIngestExact(t, s, secondRun, s.RootID(), "second.txt",
		duplicateHash, 12, "text/plain", "/synthetic/second.txt", "")
	storetest.MustFile(t, s, s.RootID(), "single.txt", singleHash, 7, "text/plain")

	page, err := s.Duplicates(ctx, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, duplicateHash, page.Items[0].Hash)
	assert.Equal(t, int64(12), page.Items[0].Size)
	assert.Equal(t, 2, page.Items[0].ReferenceCount)
	assert.Equal(t, 1, page.Total)
	assert.Equal(t, 2, page.TotalReferences)
	for _, ref := range page.Items[0].References {
		assert.True(t, ref.Reference.IsCurrent)
		assert.Equal(t, ref.Reference.Node.CurrentVersionID, ref.Reference.Version.ID)
		assert.NotEmpty(t, ref.Reference.Path)
		assert.NotNil(t, ref.Collections)
	}

	historicalVersion := second.CurrentVersionID
	second, _ = storetest.MustReplace(t, s, second.ID, second.Revision,
		replacementHash, 7, "text/plain")
	page, err = s.Duplicates(ctx, 10, 0)
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	assert.Zero(t, page.Total)
	assert.Zero(t, page.TotalReferences)

	refs, total, err := s.ContentReferencesByHash(ctx, duplicateHash, 10, 0, processingstore.ContentReferenceOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, total, "the historical content lookup remains unchanged")
	assert.Contains(t, duplicateReferenceVersionIDs(refs), historicalVersion)

	storetest.MustReplace(t, s, second.ID, second.Revision,
		duplicateHash, 12, "text/plain")
	page, err = s.Duplicates(ctx, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)

	storetest.MustTrash(t, s, first.ID, first.Revision)
	page, err = s.Duplicates(ctx, 10, 0)
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	assert.Zero(t, page.TotalReferences)
	refs, total, err = s.ContentReferencesByHash(ctx, duplicateHash, 10, 0, processingstore.ContentReferenceOptions{})
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	assert.Contains(t, duplicateReferenceNodeIDs(refs), first.ID)
}

func TestDuplicateGroupByHashUsesExactLiveCurrentRelation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("1234")
	first := storetest.MustFile(t, s, s.RootID(), "exact-a.txt", hash, 12, "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "exact-b.txt", hash, 12, "text/plain")

	group, err := s.DuplicateGroupByHash(ctx, hash, 12)
	require.NoError(t, err)
	require.Equal(t, 2, group.ReferenceCount)
	refs := make([]processingstore.ContentReference, 0, len(group.References))
	for _, reference := range group.References {
		refs = append(refs, reference.Reference)
	}
	require.Equal(t, []int64{first.ID, second.ID}, duplicateReferenceNodeIDs(refs))

	_, err = s.DuplicateGroupByHash(ctx, storetest.FakeHash("5678"), 12)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestDuplicateReferencesKeepCurrentVersionMetadata(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("74")
	first := storetest.MustFile(t, s, s.RootID(), "original.txt", hash, 12, "text/plain")
	original := first.CurrentVersionID
	require.NoError(t, s.RecordVerifiedBlobChecksum(ctx, corestore.BlobChecksumRecord{
		BlobSHA256: hash, MD5: "0123456789abcdef0123456789abcdef",
	}))
	first, _ = storetest.MustReplace(t, s, first.ID, first.Revision,
		storetest.FakeHash("75"), 20, "application/pdf")
	first, version, _, err := s.RevertContent(ctx, first.ID, first.Revision, original)
	require.NoError(t, err)
	parent, err := s.MkdirAll(ctx, "/nested/review")
	require.NoError(t, err)
	first = storetest.MustMove(t, s, first.ID, parent.ID, "renamed.txt", first.Revision)
	storetest.MustFile(t, s, s.RootID(), "second.txt", hash, 12, "text/plain")

	group, err := s.DuplicateGroupByHash(ctx, hash, 12)
	require.NoError(t, err)
	require.Len(t, group.References, 2)
	assert.Equal(t, processingstore.ContentReference{
		Node: first, Version: version, Path: "/nested/review/renamed.txt", IsCurrent: true,
	}, group.References[0].Reference)
	assert.NotEqual(t, first.Revision, version.NodeRevision)
	assert.Equal(t, "/second.txt", group.References[1].Reference.Path)
}

func TestDuplicateCollectionPreviewCountsAtLimit(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("34")
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", hash, 12, "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", hash, 12, "text/plain")
	all := make([]querystore.DuplicateCollection, 0)
	for _, count := range []int{0, 1, 16, 17, 33} {
		t.Run(fmt.Sprintf("memberships=%d", count), func(t *testing.T) {
			for len(all) < count {
				index := len(all)
				var label *string
				if index%2 != 0 {
					label = new(fmt.Sprintf("Collection %02d", index))
				}
				run, err := s.BeginIngestWithLabel(ctx, "cli", "Synthetic collection", label)
				require.NoError(t, err)
				storetest.AddCollectionMembership(t, s, run, first.ID,
					fmt.Sprintf("/synthetic/source-%02d.txt", index), nil)
				all = append(all, querystore.DuplicateCollection{ID: run.ID(), Label: label})
			}
			want := append([]querystore.DuplicateCollection{}, all...)
			sort.Slice(want, func(i, j int) bool { return want[i].ID < want[j].ID })
			want = want[:min(count, 16)]
			group, err := s.DuplicateGroupByHash(ctx, hash, 12)
			require.NoError(t, err)
			require.Len(t, group.References, 2)
			refs := make(map[int64]querystore.DuplicateReference)
			for _, ref := range group.References {
				refs[ref.Reference.Node.ID] = ref
			}
			ref, ok := refs[first.ID]
			require.True(t, ok)
			assert.Equal(t, count, ref.CollectionCount)
			assert.Equal(t, want, ref.Collections)
			assert.Equal(t, count > 16, ref.CollectionsTruncated)
			empty, ok := refs[second.ID]
			require.True(t, ok)
			assert.Zero(t, empty.CollectionCount)
			assert.Empty(t, empty.Collections)
			assert.NotNil(t, empty.Collections)
			assert.False(t, empty.CollectionsTruncated)
		})
	}
}

func TestDuplicateReferencesExposeActiveOperationalCollections(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("33")

	primary, err := s.BeginIngestWithLabel(ctx, "cli", "Primary import", new("Primary"))
	require.NoError(t, err)
	first := storetest.MustIngestExact(t, s, primary, s.RootID(), "first.txt",
		hash, 8, "text/plain", "/synthetic/first.txt", "")
	storetest.MustFile(t, s, s.RootID(), "second.txt", hash, 8, "text/plain")

	// Repeated facts in one run and membership in another run each remain one
	// displayed collection.
	storetest.AddCollectionMembership(t, s, primary, first.ID, "/synthetic/repeated.txt", nil)
	secondary, err := s.BeginIngestWithLabel(ctx, "cli", "Secondary import", new("Secondary"))
	require.NoError(t, err)
	storetest.AddCollectionMembership(t, s, secondary, first.ID, "/synthetic/secondary.txt", nil)

	// A superseded operational membership disappears and its active correction
	// replaces it. Caller-supplied embedded provenance never becomes a collection.
	superseded := storetest.MustIngestRun(t, s, "cli", "Superseded import")
	storetest.AddCollectionMembership(t, s, superseded, first.ID, "/synthetic/old.txt", nil)
	var prior string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT identity FROM provenance
		WHERE ingest_id=? AND node_id=?`, superseded.ID(), first.ID).Scan(&prior))
	correction, err := s.BeginIngestWithLabel(ctx, "cli", "Corrected import", new("Corrected"))
	require.NoError(t, err)
	storetest.AddCollectionMembership(t, s, correction, first.ID, "/synthetic/new.txt", &prior)
	embedded, err := s.BeginCallerSuppliedIngest(ctx, "application", "Embedded assertion")
	require.NoError(t, err)
	storetest.AddCollectionMembership(t, s, embedded, first.ID, "opaque/item", nil)

	page, err := s.Duplicates(ctx, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	var got querystore.DuplicateReference
	for _, ref := range page.Items[0].References {
		if ref.Reference.Node.ID == first.ID {
			got = ref
		}
	}
	require.Equal(t, first.ID, got.Reference.Node.ID)
	assert.Equal(t, 3, got.CollectionCount)
	assert.False(t, got.CollectionsTruncated)
	wantIDs := []string{primary.ID(), secondary.ID(), correction.ID()}
	sort.Strings(wantIDs)
	assert.Equal(t, wantIDs, duplicateCollectionIDs(got.Collections))
	wantLabels := map[string]string{
		primary.ID(): "Primary", secondary.ID(): "Secondary", correction.ID(): "Corrected",
	}
	for _, collection := range got.Collections {
		require.NotNil(t, collection.Label)
		assert.Equal(t, wantLabels[collection.ID], *collection.Label)
	}
}

func TestDuplicateReferencesAndCollectionsAreBounded(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("44")
	nodes := make([]corestore.Node, 17)
	otherNodes := make([]corestore.Node, 17)
	for index := range nodes {
		nodes[index] = storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("copy-%02d.txt", index),
			hash, 5, "text/plain")
		otherNodes[index] = storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("other-%02d.bin", index),
			storetest.FakeHash("55"), 9, "application/octet-stream")
	}

	base := time.Date(2026, time.September, 11, 12, 0, 0, 0, time.UTC)
	early := base.Add(time.Nanosecond).Format(corestore.TimestampLayout)
	tied := base.Add(2 * time.Nanosecond).Format(corestore.TimestampLayout)
	later := base.Add(3 * time.Nanosecond).Format(corestore.TimestampLayout)
	for _, node := range nodes {
		storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=? WHERE id=?`, later, node.ID)
	}
	storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=? WHERE id=?`, early, nodes[2].ID)
	storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=? WHERE id IN (?,?)`,
		tied, nodes[1].ID, nodes[3].ID)

	collectionIDs := make([]string, 17)
	for index := range collectionIDs {
		run := storetest.MustIngestRun(t, s, "cli", fmt.Sprintf("Synthetic collection %02d", index))
		storetest.AddCollectionMembership(t, s, run, nodes[2].ID,
			fmt.Sprintf("/synthetic/source-%02d.txt", index), nil)
		collectionIDs[index] = run.ID()
	}
	sort.Strings(collectionIDs)

	page, err := s.Duplicates(ctx, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	group := page.Items[0]
	assert.Equal(t, 17, group.ReferenceCount)
	assert.Len(t, group.References, 16)
	assert.True(t, group.ReferencesTruncated)
	assert.Equal(t, nodes[2].ID, group.RepresentativeNodeID)
	assert.Equal(t, nodes[2].ID, group.References[0].Reference.Node.ID)
	assert.Equal(t, nodes[1].ID, group.References[1].Reference.Node.ID)
	assert.Equal(t, nodes[3].ID, group.References[2].Reference.Node.ID,
		"equal timestamps use node ID as the deterministic tie break")

	other := page.Items[1]
	assert.Equal(t, 17, other.ReferenceCount)
	require.Len(t, other.References, 16)
	assert.True(t, other.ReferencesTruncated)
	assert.Equal(t, otherNodes[0].ID, other.RepresentativeNodeID)
	for i, ref := range other.References {
		assert.Equal(t, otherNodes[i], ref.Reference.Node)
		assert.Equal(t, otherNodes[i].CurrentVersionID, ref.Reference.Version.ID)
		assert.Equal(t, storetest.FakeHash("55"), ref.Reference.Version.BlobHash)
		assert.Equal(t, int64(9), ref.Reference.Version.Size)
		assert.Equal(t, "application/octet-stream", ref.Reference.Version.MimeType)
	}

	representative := group.References[0]
	assert.Equal(t, 17, representative.CollectionCount)
	assert.Len(t, representative.Collections, 16)
	assert.True(t, representative.CollectionsTruncated)
	assert.Equal(t, collectionIDs[:16], duplicateCollectionIDs(representative.Collections))
}

func TestDuplicatesPagesGroupsByHashWithExactTotals(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hashes := []string{storetest.FakeHash("c3"), storetest.FakeHash("a1"), storetest.FakeHash("b2")}
	memberships := make(map[int64]querystore.DuplicateCollection)
	for index, hash := range hashes {
		label := new(fmt.Sprintf("Collection %d", index))
		run, err := s.BeginIngestWithLabel(ctx, "cli", "Synthetic group", label)
		require.NoError(t, err)
		for replica := range index + 2 {
			node := storetest.MustFile(t, s, s.RootID(),
				fmt.Sprintf("group-%d-copy-%d.txt", index, replica), hash, int64(index+1), "text/plain")
			if replica == 0 {
				storetest.AddCollectionMembership(t, s, run, node.ID, "/synthetic/source.txt", nil)
				memberships[node.ID] = querystore.DuplicateCollection{ID: run.ID(), Label: label}
			}
		}
	}
	sort.Strings(hashes)
	counts := []int{3, 4, 2} // The a1, b2, and c3 groups have different sizes.

	all, err := s.Duplicates(ctx, 3, 0)
	require.NoError(t, err)
	assert.Equal(t, 3, all.Total)
	assert.Equal(t, 9, all.TotalReferences)
	require.Len(t, all.Items, 3)
	for index, group := range all.Items {
		assert.Equal(t, hashes[index], group.Hash)
		assert.Equal(t, counts[index], group.ReferenceCount)
		require.Len(t, group.References, counts[index])
		for _, ref := range group.References {
			if want, ok := memberships[ref.Reference.Node.ID]; ok {
				assert.Equal(t, []querystore.DuplicateCollection{want}, ref.Collections)
				assert.Equal(t, 1, ref.CollectionCount)
			} else {
				assert.Empty(t, ref.Collections)
				assert.Zero(t, ref.CollectionCount)
			}
		}
	}

	for offset, wantHash := range hashes {
		page, err := s.Duplicates(ctx, 1, offset)
		require.NoError(t, err)
		assert.Equal(t, 3, page.Total)
		assert.Equal(t, 9, page.TotalReferences)
		assert.Equal(t, 1, page.Limit)
		assert.Equal(t, offset, page.Offset)
		require.Len(t, page.Items, 1)
		assert.Equal(t, wantHash, page.Items[0].Hash)
		assert.Equal(t, counts[offset], page.Items[0].ReferenceCount)
	}
	exhausted, err := s.Duplicates(ctx, 1, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, exhausted.Total)
	assert.Equal(t, 9, exhausted.TotalReferences)
	assert.Equal(t, 1, exhausted.Limit)
	assert.Equal(t, 3, exhausted.Offset)
	assert.NotNil(t, exhausted.Items)
	assert.Empty(t, exhausted.Items)
}

func TestDuplicatesRejectsMalformedBounds(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for _, test := range []struct {
		limit, offset int
	}{{0, 0}, {101, 0}, {1, -1}} {
		page, err := s.Duplicates(t.Context(), test.limit, test.offset)
		require.ErrorIs(t, err, querystore.ErrInvalidDuplicatePage)
		assert.Empty(t, page)
	}
}

func TestDuplicatesPropagatesCancellationAndBackendErrors(t *testing.T) {
	t.Parallel()
	t.Run("canceled context", func(t *testing.T) {
		s := storetest.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := s.Duplicates(ctx, 10, 0)
		assert.ErrorIs(t, err, context.Canceled)
	})
	t.Run("closed backend", func(t *testing.T) {
		s := storetest.New(t)
		require.NoError(t, s.Close())
		_, err := s.Duplicates(t.Context(), 10, 0)
		require.Error(t, err)
		assert.NotErrorIs(t, err, querystore.ErrInvalidDuplicatePage)
	})
}

func duplicateReferenceVersionIDs(refs []processingstore.ContentReference) []string {
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.Version.ID)
	}
	return ids
}

func duplicateReferenceNodeIDs(refs []processingstore.ContentReference) []int64 {
	ids := make([]int64, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.Node.ID)
	}
	return ids
}

func duplicateCollectionIDs(collections []querystore.DuplicateCollection) []string {
	ids := make([]string, 0, len(collections))
	for _, collection := range collections {
		ids = append(ids, collection.ID)
	}
	return ids
}
