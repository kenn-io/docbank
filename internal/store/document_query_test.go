package store

import (
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func TestDocumentCatalogSortsCurrentLiveFilesDeterministically(t *testing.T) {
	t.Parallel()
	drivers := []struct {
		name   string
		driver docsqlite.Driver
	}{{"default", DefaultSQLiteDriver()}, {"pure Go", modernc.Driver{}}}
	for _, driver := range drivers {
		t.Run(driver.name, func(t *testing.T) {
			checkDocumentCatalogSortsCurrentLiveFilesDeterministically(t, newTestStoreWithDriver(t, driver.driver))
		})
	}
}

func checkDocumentCatalogSortsCurrentLiveFilesDeterministically(t *testing.T, s *Store) {
	t.Helper()
	seedDocumentCatalog(t, s)
	wants := map[DocumentCatalogSort][]string{
		DocumentCatalogSortPath:       {"/alpha/beta.md", "/alpha/zeta.pdf", "/beta/alpha.txt", "/gamma.bin"},
		DocumentCatalogSortName:       {"/beta/alpha.txt", "/alpha/beta.md", "/gamma.bin", "/alpha/zeta.pdf"},
		DocumentCatalogSortModifiedAt: {"/alpha/beta.md", "/gamma.bin", "/alpha/zeta.pdf", "/beta/alpha.txt"},
		DocumentCatalogSortSize:       {"/beta/alpha.txt", "/gamma.bin", "/alpha/beta.md", "/alpha/zeta.pdf"},
		DocumentCatalogSortMediaType:  {"/gamma.bin", "/alpha/zeta.pdf", "/alpha/beta.md", "/beta/alpha.txt"},
	}
	for sortBy, ascending := range wants {
		for _, direction := range []DocumentCatalogDirection{
			DocumentCatalogDirectionAscending, DocumentCatalogDirectionDescending,
		} {
			t.Run(string(sortBy)+"/"+string(direction), func(t *testing.T) {
				page, err := s.ListDocuments(t.Context(), DocumentCatalogQuery{
					PathPrefix: "/", Sort: sortBy, Direction: direction, PageSize: 10,
				}, nil, DocumentCatalogTraversalNext)
				require.NoError(t, err)
				want := append([]string(nil), ascending...)
				if direction == DocumentCatalogDirectionDescending {
					reverseStrings(want)
				}
				assert.Equal(t, want, documentCatalogPaths(page.Items))
				assert.False(t, page.HasPrevious)
				assert.False(t, page.HasNext)
			})
		}
	}
}

func TestDocumentCatalogNormalizesPathPrefixAndUsesStableTies(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogNormalizesPathPrefixAndUsesStableTies(t, newTestStore(t))
}

func checkDocumentCatalogNormalizesPathPrefixAndUsesStableTies(t *testing.T, s *Store) {
	t.Helper()
	alpha, err := s.Mkdir(t.Context(), s.RootID(), "alpha")
	require.NoError(t, err)
	beta, err := s.Mkdir(t.Context(), s.RootID(), "beta")
	require.NoError(t, err)
	for index, parent := range []int64{alpha.ID, beta.ID} {
		node, createErr := s.CreateFile(t.Context(), parent, "shared.txt", fakeHash(fmt.Sprintf("d%d", index)), 7, "text/plain")
		require.NoError(t, createErr)
		_, updateErr := s.db.ExecContext(t.Context(), `UPDATE nodes SET modified_at=$1 WHERE id=$2`,
			"2026-08-28T10:00:00.000000000Z", node.ID)
		require.NoError(t, updateErr)
	}

	page, err := s.ListDocuments(t.Context(), DocumentCatalogQuery{
		PathPrefix: "//alpha///", Sort: DocumentCatalogSortName,
		Direction: DocumentCatalogDirectionAscending, PageSize: 10,
	}, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	assert.Equal(t, "/alpha", page.Query.PathPrefix)
	assert.Equal(t, []string{"/alpha/shared.txt"}, documentCatalogPaths(page.Items))

	page, err = s.ListDocuments(t.Context(), DocumentCatalogQuery{
		PathPrefix: "/", Sort: DocumentCatalogSortSize,
		Direction: DocumentCatalogDirectionAscending, PageSize: 10,
	}, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	assert.Equal(t, []string{"/alpha/shared.txt", "/beta/shared.txt"}, documentCatalogPaths(page.Items),
		"equal primary values must break ties by canonical path then node ID")
}

func TestDocumentCatalogDefaultsAndHardPageMaximum(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for i := range 251 {
		_, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("doc-%03d.txt", i),
			fakeHash(fmt.Sprintf("%04d", i)), int64(i+1), "text/plain")
		require.NoError(t, err)
	}

	page, err := s.ListDocuments(t.Context(), DocumentCatalogQuery{}, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	assert.Equal(t, 50, page.Query.PageSize)
	assert.Len(t, page.Items, 50)
	assert.True(t, page.HasNext)

	page, err = s.ListDocuments(t.Context(), DocumentCatalogQuery{PageSize: 250}, nil,
		DocumentCatalogTraversalNext)
	require.NoError(t, err)
	assert.Len(t, page.Items, 250)
	assert.True(t, page.HasNext)

	_, err = s.ListDocuments(t.Context(), DocumentCatalogQuery{PageSize: 251}, nil,
		DocumentCatalogTraversalNext)
	require.ErrorIs(t, err, ErrInvalidDocumentQuery)
}

func TestResolveDocumentSummariesPreservesOrderAndRejectsStaleIdentity(t *testing.T) {
	t.Parallel()
	checkResolveDocumentSummariesPreservesOrderAndRejectsStaleIdentity(t, newTestStore(t))
}

func checkResolveDocumentSummariesPreservesOrderAndRejectsStaleIdentity(t *testing.T, s *Store) {
	t.Helper()
	first, err := s.CreateFile(t.Context(), s.RootID(), "first.md", fakeHash("resolve-first"), 1, "text/markdown")
	require.NoError(t, err)
	second, err := s.CreateFile(t.Context(), s.RootID(), "second.md", fakeHash("resolve-second"), 2, "text/markdown")
	require.NoError(t, err)

	items, err := s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{
		{NodeID: second.ID, ContentVersionID: second.CurrentVersionID, Path: "/second.md"},
		{NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Path: "/first.md"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"/second.md", "/first.md"}, documentCatalogPaths(items))

	_, err = s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{{
		NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Path: "/moved.md",
	}})
	require.ErrorIs(t, err, ErrProcessingSourceFenceStaleVersion)
	_, err = s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{
		{NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Path: "/first.md"},
		{NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Path: "/first.md"},
	})
	require.ErrorIs(t, err, ErrInvalidDocumentQuery)
}

func TestResolveDocumentSummariesTracksLiveAncestors(t *testing.T) {
	t.Parallel()
	checkResolveDocumentSummariesTracksLiveAncestors(t, newTestStore(t))
}

func checkResolveDocumentSummariesTracksLiveAncestors(t *testing.T, s *Store) {
	t.Helper()
	dir, err := s.MkdirAll(t.Context(), "/folder/nested")
	require.NoError(t, err)
	file, err := s.CreateFile(t.Context(), dir.ID, "report.bin", fakeHash("nested-report"), 7, "")
	require.NoError(t, err)
	identity := DocumentCatalogIdentity{
		NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/folder/nested/report.bin",
	}
	items, err := s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{identity})
	require.NoError(t, err)
	require.Equal(t, []string{"/folder/nested/report.bin"}, documentCatalogPaths(items))
	shortened := identity
	shortened.Path = "/nested/report.bin"
	_, err = s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{shortened})
	require.ErrorIs(t, err, ErrProcessingSourceFenceStaleVersion)

	folder, err := s.NodeByPath(t.Context(), "/folder")
	require.NoError(t, err)
	folder, _, err = s.Move(t.Context(), folder.ID, s.RootID(), "moved", folder.Revision)
	require.NoError(t, err)
	_, err = s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{identity})
	require.ErrorIs(t, err, ErrProcessingSourceFenceStaleVersion)
	identity.Path = "/moved/nested/report.bin"
	items, err = s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{identity})
	require.NoError(t, err)
	require.Equal(t, []string{"/moved/nested/report.bin"}, documentCatalogPaths(items))

	_, _, err = s.Trash(t.Context(), folder.ID, folder.Revision)
	require.NoError(t, err)
	_, err = s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{identity})
	require.ErrorIs(t, err, ErrProcessingSourceFenceStaleVersion)
}

func TestResolveDocumentSummariesRejectsEntireStaleBatch(t *testing.T) {
	t.Parallel()
	checkResolveDocumentSummariesRejectsEntireStaleBatch(t, newTestStore(t))
}

func checkResolveDocumentSummariesRejectsEntireStaleBatch(t *testing.T, s *Store) {
	t.Helper()
	file, err := s.CreateFile(t.Context(), s.RootID(), "report.bin", fakeHash("old-report"), 7, "")
	require.NoError(t, err)
	old := DocumentCatalogIdentity{NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/report.bin"}
	file, _, err = s.ReplaceContent(t.Context(), file.ID, file.Revision, fakeHash("new-report"), 8, "")
	require.NoError(t, err)
	current := DocumentCatalogIdentity{NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/report.bin"}
	missing := current
	missing.NodeID += 1000
	for _, stale := range []DocumentCatalogIdentity{old, missing} {
		for _, identities := range [][]DocumentCatalogIdentity{{current, stale}, {stale, current}} {
			items, err := s.ResolveDocumentSummaries(t.Context(), identities)
			require.ErrorIs(t, err, ErrProcessingSourceFenceStaleVersion)
			require.Nil(t, items)
		}
	}
	items, err := s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{current})
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, int64(8), items[0].Size)
	_, _, err = s.Trash(t.Context(), file.ID, file.Revision)
	require.NoError(t, err)
	_, err = s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{current})
	require.ErrorIs(t, err, ErrProcessingSourceFenceStaleVersion)
}

func TestDocumentCatalogTraversesNextAndPreviousExactly(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for i := range 5 {
		_, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("doc-%d.txt", i),
			fakeHash(fmt.Sprintf("p%d", i)), 1, "text/plain")
		require.NoError(t, err)
	}
	query := DocumentCatalogQuery{PageSize: 2}
	first, err := s.ListDocuments(t.Context(), query, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	second, err := s.ListDocuments(t.Context(), query, &first.LastPosition, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	third, err := s.ListDocuments(t.Context(), query, &second.LastPosition, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	back, err := s.ListDocuments(t.Context(), query, &third.FirstPosition, DocumentCatalogTraversalPrevious)
	require.NoError(t, err)
	start, err := s.ListDocuments(t.Context(), query, &back.FirstPosition, DocumentCatalogTraversalPrevious)
	require.NoError(t, err)

	assert.Equal(t, []string{"/doc-0.txt", "/doc-1.txt"}, documentCatalogPaths(first.Items))
	assert.Equal(t, []string{"/doc-2.txt", "/doc-3.txt"}, documentCatalogPaths(second.Items))
	assert.Equal(t, []string{"/doc-4.txt"}, documentCatalogPaths(third.Items))
	assert.Equal(t, documentCatalogPaths(second.Items), documentCatalogPaths(back.Items))
	assert.Equal(t, documentCatalogPaths(first.Items), documentCatalogPaths(start.Items))
	assert.False(t, first.HasPrevious)
	assert.True(t, first.HasNext)
	assert.True(t, second.HasPrevious)
	assert.True(t, second.HasNext)
	assert.True(t, third.HasPrevious)
	assert.False(t, third.HasNext)
}

func TestDocumentCatalogPaginationMatrix(t *testing.T) {
	t.Parallel()
	drivers := []struct {
		name   string
		driver docsqlite.Driver
	}{{"default", DefaultSQLiteDriver()}, {"pure Go", modernc.Driver{}}}
	for _, driver := range drivers {
		t.Run(driver.name, func(t *testing.T) {
			checkDocumentCatalogPaginationMatrix(t, func(t *testing.T) *Store {
				t.Helper()
				return newTestStoreWithDriver(t, driver.driver)
			})
		})
	}
}

func checkDocumentCatalogPaginationMatrix(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	sorts := []DocumentCatalogSort{
		DocumentCatalogSortPath, DocumentCatalogSortName, DocumentCatalogSortModifiedAt,
		DocumentCatalogSortSize, DocumentCatalogSortMediaType,
	}
	for _, sortBy := range sorts {
		for _, direction := range []DocumentCatalogDirection{
			DocumentCatalogDirectionAscending, DocumentCatalogDirectionDescending,
		} {
			t.Run(string(sortBy)+"/"+string(direction), func(t *testing.T) {
				s := open(t)
				nodes := seedTiedDocumentCatalog(t, s)
				want := []string{"/a/shared.txt", "/b/shared.txt", "/c/shared.txt",
					"/d/shared.txt", "/e/shared.txt", "/f/shared.txt"}
				if direction == DocumentCatalogDirectionDescending {
					reverseStrings(want)
				}
				query := DocumentCatalogQuery{Sort: sortBy, Direction: direction, PageSize: 2}
				first, err := s.ListDocuments(t.Context(), query, nil, DocumentCatalogTraversalNext)
				require.NoError(t, err)
				second, err := s.ListDocuments(t.Context(), query, &first.LastPosition,
					DocumentCatalogTraversalNext)
				require.NoError(t, err)
				third, err := s.ListDocuments(t.Context(), query, &second.LastPosition,
					DocumentCatalogTraversalNext)
				require.NoError(t, err)
				assert.Equal(t, want[:2], documentCatalogPaths(first.Items))
				assert.Equal(t, want[2:4], documentCatalogPaths(second.Items))
				assert.Equal(t, want[4:], documentCatalogPaths(third.Items))
				assert.False(t, first.HasPrevious)
				assert.True(t, first.HasNext)
				assert.True(t, second.HasPrevious)
				assert.True(t, second.HasNext)
				assert.True(t, third.HasPrevious)
				assert.False(t, third.HasNext)

				backSecond, err := s.ListDocuments(t.Context(), query, &third.FirstPosition,
					DocumentCatalogTraversalPrevious)
				require.NoError(t, err)
				backFirst, err := s.ListDocuments(t.Context(), query, &backSecond.FirstPosition,
					DocumentCatalogTraversalPrevious)
				require.NoError(t, err)
				assert.Equal(t, want[2:4], documentCatalogPaths(backSecond.Items))
				assert.Equal(t, want[:2], documentCatalogPaths(backFirst.Items))
				assert.True(t, backSecond.HasPrevious)
				assert.True(t, backSecond.HasNext)
				assert.False(t, backFirst.HasPrevious)
				assert.True(t, backFirst.HasNext)

				previousBoundary := third.FirstPosition
				deletedPrevious := nodes[want[4]]
				_, _, err = s.Trash(t.Context(), deletedPrevious.ID, deletedPrevious.Revision)
				require.NoError(t, err)
				afterPreviousDeletion, err := s.ListDocuments(t.Context(), query, &previousBoundary,
					DocumentCatalogTraversalPrevious)
				require.NoError(t, err)
				assert.Equal(t, want[2:4], documentCatalogPaths(afterPreviousDeletion.Items),
					"deleting a previous boundary must not restart or skip the prior live key")

				boundary := first.LastPosition
				deleted := nodes[want[1]]
				_, _, err = s.Trash(t.Context(), deleted.ID, deleted.Revision)
				require.NoError(t, err)
				afterDeletion, err := s.ListDocuments(t.Context(), query, &boundary,
					DocumentCatalogTraversalNext)
				require.NoError(t, err)
				assert.Equal(t, want[2:4], documentCatalogPaths(afterDeletion.Items),
					"deleting the exact boundary must not restart or skip the next live key")
				assert.True(t, afterDeletion.HasPrevious)
				assert.True(t, afterDeletion.HasNext)
			})
		}
	}
}

func TestDocumentCatalogEmptyPagesHaveNoContinuations(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogEmptyPagesHaveNoContinuations(t, newTestStore(t))
}

func checkDocumentCatalogEmptyPagesHaveNoContinuations(t *testing.T, s *Store) {
	t.Helper()
	_, err := s.CreateFile(t.Context(), s.RootID(), "only.bin", fakeHash("only"), 1, "")
	require.NoError(t, err)
	for _, sortBy := range []DocumentCatalogSort{DocumentCatalogSortPath, DocumentCatalogSortMediaType} {
		for _, direction := range []DocumentCatalogDirection{
			DocumentCatalogDirectionAscending, DocumentCatalogDirectionDescending,
		} {
			query := DocumentCatalogQuery{Sort: sortBy, Direction: direction, PageSize: 1}
			page, err := s.ListDocuments(t.Context(), query, nil, DocumentCatalogTraversalNext)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			assert.False(t, page.HasPrevious)
			assert.False(t, page.HasNext)
			for _, traversal := range []DocumentCatalogTraversal{
				DocumentCatalogTraversalNext, DocumentCatalogTraversalPrevious,
			} {
				empty, err := s.ListDocuments(t.Context(), query, &page.FirstPosition, traversal)
				require.NoError(t, err)
				assert.Empty(t, empty.Items)
				assert.False(t, empty.HasPrevious)
				assert.False(t, empty.HasNext)
				assert.Zero(t, empty.FirstPosition)
				assert.Zero(t, empty.LastPosition)
			}
		}
	}
}

func TestDocumentCatalogMaximumPathPositionTraversesBothDirections(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogMaximumPathPositionTraversesBothDirections(t, newTestStore(t))
}

func checkDocumentCatalogMaximumPathPositionTraversesBothDirections(t *testing.T, s *Store) {
	t.Helper()
	_, err := s.CreateFile(t.Context(), s.RootID(), "a.txt", fakeHash("path-a"), 1, "text/plain")
	require.NoError(t, err)
	parentID := s.RootID()
	segments := make([]string, 0, MaxWalkDepth)
	for depth := range MaxWalkDepth - 1 {
		name := strings.Repeat("x", 63)
		if depth == 0 {
			name = "m" + name[1:]
		}
		dir, mkdirErr := s.Mkdir(t.Context(), parentID, name)
		require.NoError(t, mkdirErr)
		parentID = dir.ID
		segments = append(segments, name)
	}
	fileName := strings.Repeat("y", 63)
	file, err := s.CreateFile(t.Context(), parentID, fileName, fakeHash("max-path"), 1, "text/plain")
	require.NoError(t, err)
	segments = append(segments, fileName)
	maxPath := "/" + strings.Join(segments, "/")
	require.Len(t, maxPath, MaxWalkPathBytes)
	_, err = s.CreateFile(t.Context(), s.RootID(), "z.txt", fakeHash("path-z"), 1, "text/plain")
	require.NoError(t, err)

	query := DocumentCatalogQuery{PageSize: 1}
	first, err := s.ListDocuments(t.Context(), query, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	middle, err := s.ListDocuments(t.Context(), query, &first.LastPosition, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	last, err := s.ListDocuments(t.Context(), query, &middle.LastPosition, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	back, err := s.ListDocuments(t.Context(), query, &middle.FirstPosition,
		DocumentCatalogTraversalPrevious)
	require.NoError(t, err)
	assert.Equal(t, maxPath, middle.Items[0].Path)
	assert.Equal(t, "/z.txt", last.Items[0].Path)
	assert.Equal(t, "/a.txt", back.Items[0].Path)
	items, err := s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{{
		NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: maxPath,
	}})
	require.NoError(t, err)
	assert.Equal(t, []string{maxPath}, documentCatalogPaths(items))
}

func TestDocumentCatalogReturnsOnlySummaryProcessingAndActiveRenditionIdentity(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogReturnsOnlySummaryProcessingAndActiveRenditionIdentity(t, newTestStore(t))
}

func checkDocumentCatalogReturnsOnlySummaryProcessingAndActiveRenditionIdentity(t *testing.T, s *Store) {
	t.Helper()
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	_, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	build := catalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := RenditionAttachmentRecord{
		ID: waiter.AttachmentID, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-28T10:00:00.000000000Z",
	}
	require.NoError(t, publishRenditionForTest(t, s, attachment,
		"2026-08-28T10:01:00.000000000Z", fakeHash("a8")))

	page, err := s.ListDocuments(t.Context(), DocumentCatalogQuery{
		PathPrefix: "/", PageSize: 10,
	}, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	item := page.Items[0]
	assert.Equal(t, versions[0], item.ContentVersionID)
	assert.Equal(t, "queued", item.LatestProcessingState)
	require.Len(t, item.ActiveRenditions, 1)
	assert.Equal(t, DocumentRenditionIdentity{
		ProfileFingerprint: profile.Fingerprint,
		AttachmentID:       attachment.ID,
		BuildID:            build.ID,
	}, item.ActiveRenditions[0])
	resolved, err := s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{
		{NodeID: page.Items[1].NodeID, ContentVersionID: versions[1], Path: page.Items[1].Path},
		{NodeID: item.NodeID, ContentVersionID: versions[0], Path: item.Path},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"/synthetic-source-b.pdf", "/synthetic-source-a.pdf"}, documentCatalogPaths(resolved))
	assert.Equal(t, "queued", resolved[1].LatestProcessingState)
	assert.Equal(t, []DocumentRenditionIdentity{{
		ProfileFingerprint: profile.Fingerprint,
		AttachmentID:       attachment.ID,
		BuildID:            build.ID,
	}}, resolved[1].ActiveRenditions)
	assert.Empty(t, resolved[0].ActiveRenditions)
}

func TestDocumentCatalogLatestProcessingStateUsesJobTransitionRecency(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogLatestProcessingStateUsesJobTransitionRecency(t, newTestStore(t))
}

func checkDocumentCatalogLatestProcessingStateUsesJobTransitionRecency(t *testing.T, s *Store) {
	t.Helper()
	versions := seedRenditionCatalogVersions(t, s)
	firstRequest := renditionJobTestRequest(versions[0], catalogProcessingProfile(t, false))
	grantRenditionJobConsent(t, s, firstRequest)
	first, _, err := s.EnqueueRenditionJob(t.Context(), firstRequest)
	require.NoError(t, err)

	secondProfile := catalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.Rendition.MaxUnits++
	})
	secondRequest := renditionJobTestRequest(versions[0], secondProfile)
	grantRenditionJobConsent(t, s, secondRequest)
	second, _, err := s.EnqueueRenditionJob(t.Context(), secondRequest)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)

	transitionedAt := time.Now().UTC().Add(time.Second)
	_, err = s.ClaimRenditionJob(t.Context(), first.ID, "worker:catalog", transitionedAt, time.Minute)
	require.NoError(t, err)

	page, err := s.ListDocuments(t.Context(), DocumentCatalogQuery{}, nil,
		DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.NotEmpty(t, page.Items)
	assert.Equal(t, "running", page.Items[0].LatestProcessingState)
}

func TestDocumentCatalogReturnsOnlyTheCurrentContentVersion(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogReturnsOnlyTheCurrentContentVersion(t, newTestStore(t))
}

func checkDocumentCatalogReturnsOnlyTheCurrentContentVersion(t *testing.T, s *Store) {
	t.Helper()
	created, err := s.CreateFile(t.Context(), s.RootID(), "versioned.txt", fakeHash("old"), 3, "text/plain")
	require.NoError(t, err)
	current, _, err := s.ReplaceContent(t.Context(), created.ID, created.Revision,
		fakeHash("current"), 7, "text/markdown")
	require.NoError(t, err)

	page, err := s.ListDocuments(t.Context(), DocumentCatalogQuery{}, nil,
		DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, current.CurrentVersionID, page.Items[0].ContentVersionID)
	assert.Equal(t, int64(7), page.Items[0].Size)
	assert.Equal(t, "text/markdown", page.Items[0].MediaType)
}

func seedDocumentCatalog(t *testing.T, s *Store) {
	t.Helper()
	alpha, err := s.Mkdir(t.Context(), s.RootID(), "alpha")
	require.NoError(t, err)
	beta, err := s.Mkdir(t.Context(), s.RootID(), "beta")
	require.NoError(t, err)
	fixtures := []struct {
		parent   int64
		name     string
		size     int64
		media    string
		modified string
	}{
		{alpha.ID, "zeta.pdf", 40, "application/pdf", "2026-08-28T10:00:03.000000000Z"},
		{beta.ID, "alpha.txt", 10, "text/plain", "2026-08-28T10:00:04.000000000Z"},
		{alpha.ID, "beta.md", 30, "text/markdown", "2026-08-28T10:00:01.000000000Z"},
		{s.RootID(), "gamma.bin", 20, "application/octet-stream", "2026-08-28T10:00:02.000000000Z"},
	}
	for index, fixture := range fixtures {
		node, createErr := s.CreateFile(t.Context(), fixture.parent, fixture.name,
			fakeHash(fmt.Sprintf("catalog-%d", index)), fixture.size, fixture.media)
		require.NoError(t, createErr)
		_, updateErr := s.db.ExecContext(t.Context(), `UPDATE nodes SET modified_at=$1 WHERE id=$2`, fixture.modified, node.ID)
		require.NoError(t, updateErr)
	}
	hidden, err := s.CreateFile(t.Context(), alpha.ID, "hidden.txt", fakeHash("hidden"), 5, "text/plain")
	require.NoError(t, err)
	_, _, err = s.Trash(t.Context(), hidden.ID, hidden.Revision)
	require.NoError(t, err)
}

func seedTiedDocumentCatalog(t *testing.T, s *Store) map[string]Node {
	t.Helper()
	nodes := make(map[string]Node, 6)
	for index, directoryName := range []string{"a", "b", "c", "d", "e", "f"} {
		dir, err := s.Mkdir(t.Context(), s.RootID(), directoryName)
		require.NoError(t, err)
		node, err := s.CreateFile(t.Context(), dir.ID, "shared.txt",
			fakeHash(fmt.Sprintf("matrix-%d", index)), 7, `text/plain; charset="a\\b"`)
		require.NoError(t, err)
		_, err = s.db.ExecContext(t.Context(), `UPDATE nodes SET modified_at=$1 WHERE id=$2`,
			"2026-08-28T10:00:00.000000000Z", node.ID)
		require.NoError(t, err)
		nodes["/"+directoryName+"/shared.txt"] = node
	}
	return nodes
}

func documentCatalogPaths(items []DocumentSummary) []string {
	paths := make([]string, len(items))
	for index, item := range items {
		paths[index] = item.Path
	}
	return paths
}

func reverseStrings(items []string) {
	for left, right := 0, len(items)-1; left < right; left, right = left+1, right-1 {
		items[left], items[right] = items[right], items[left]
	}
}

func TestDocumentCatalogRejectsUnboundedTraversal(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogRejectsUnboundedTraversal(t, newTestStore)
}

func checkDocumentCatalogRejectsUnboundedTraversal(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	for _, fixture := range []struct {
		name    string
		depth   int
		segment string
	}{
		{"depth", MaxWalkDepth, "dir"},
		{"path bytes", 128, strings.Repeat("界", 85)},
		{"name", 1, strings.Repeat("x", 256)},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			s := open(t)
			parent := s.RootID()
			for range fixture.depth {
				dir, err := s.Mkdir(t.Context(), parent, fixture.segment)
				require.NoError(t, err)
				parent = dir.ID
			}
			fileName := "file.txt"
			if fixture.name == "name" {
				fileName = strings.Repeat("x", 256)
			}
			_, err := s.CreateFile(t.Context(), parent, fileName, fakeHash("bounded-catalog"), 1, "text/plain")
			require.NoError(t, err)
			_, err = s.ListDocuments(t.Context(), DocumentCatalogQuery{}, nil, DocumentCatalogTraversalNext)
			require.ErrorIs(t, err, ErrInvalidDocumentQuery)
			scoped, err := s.Mkdir(t.Context(), s.RootID(), "scoped")
			require.NoError(t, err)
			_, err = s.CreateFile(t.Context(), scoped.ID, "valid.txt", fakeHash("bounded-scoped"), 1, "text/plain")
			require.NoError(t, err)
			page, err := s.ListDocuments(t.Context(), DocumentCatalogQuery{PathPrefix: "/scoped"}, nil, DocumentCatalogTraversalNext)
			require.NoError(t, err)
			require.Equal(t, []string{"/scoped/valid.txt"}, documentCatalogPaths(page.Items))
		})
	}
}

func TestDocumentCatalogPreservesLongDirectoryNames(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogPreservesLongDirectoryNames(t, newTestStore(t))
}

func checkDocumentCatalogPreservesLongDirectoryNames(t *testing.T, s *Store) {
	t.Helper()
	name := strings.Repeat("x", 256)
	dir, err := s.Mkdir(t.Context(), s.RootID(), name)
	require.NoError(t, err)
	file, err := s.CreateFile(t.Context(), dir.ID, "file.txt", fakeHash("long-directory"), 1, "text/plain")
	require.NoError(t, err)
	for _, prefix := range []string{"/", "/" + name} {
		page, err := s.ListDocuments(t.Context(), DocumentCatalogQuery{PathPrefix: prefix}, nil, DocumentCatalogTraversalNext)
		require.NoError(t, err)
		require.Equal(t, []string{"/" + name + "/file.txt"}, documentCatalogPaths(page.Items))
	}
	items, err := s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{{
		NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/" + name + "/file.txt",
	}})
	require.NoError(t, err)
	assert.Equal(t, []string{"/" + name + "/file.txt"}, documentCatalogPaths(items))
	file, err = s.CreateFile(t.Context(), s.RootID(), name+".txt", fakeHash("long-file"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.ListDocuments(t.Context(), DocumentCatalogQuery{PathPrefix: "/" + name + ".txt"}, nil, DocumentCatalogTraversalNext)
	require.ErrorIs(t, err, ErrInvalidDocumentQuery)
	_, err = s.ResolveDocumentSummaries(t.Context(), []DocumentCatalogIdentity{{
		NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/" + name + ".txt",
	}})
	require.ErrorIs(t, err, ErrProcessingSourceFenceStaleVersion)
}

func TestDocumentCatalogFlatRootPage(t *testing.T) {
	t.Parallel()
	for _, driver := range walkTestDrivers() {
		t.Run(driver.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driver.driver)
			checkDocumentCatalogFlatRootPage(t, s)
			plan := explainQueryPlan(t, s, flatDocumentCatalogRootSQL(false), s.RootID())
			assert.Contains(t, plan, "nodes_live_oversized_file_names")
			assert.Contains(t, plan, "nodes_live_children")
			assert.Contains(t, explainQueryPlan(t, s, flatRootPageSQL(false), s.RootID(), 251, 0), "nodes_live_children")
		})
	}
}

func TestDocumentCatalogNameIndexBound(t *testing.T) {
	t.Parallel()
	index := regexp.MustCompile(`(?is)CREATE\s+INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?nodes_live_oversized_file_names\s+ON\s+[^;]*?length\s*\(\s*name\s*\)\s*>\s*([0-9]+)[^;]*;`)
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"sqlite", "schema.sql"},
		{"postgres", "pgschema/schema.sql"},
		{"postgres migration", "pgschema/migrations/000004_document_catalog_name_index.up.sql"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := os.ReadFile(tc.sql)
			require.NoError(t, err)
			match := index.FindStringSubmatch(string(data))
			require.Len(t, match, 2)
			require.Equal(t, strconv.Itoa(MaxDocumentCatalogNameCharacters), match[1])
		})
	}
}

func checkDocumentCatalogFlatRootPage(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	requireFlatRootPageMatches(t, s, 50, true)
	for i, name := range []string{"B", "é", strings.Repeat("界", 255)} {
		_, err := s.CreateFile(ctx, s.RootID(), name, fakeHash(strconv.Itoa(i)), 1, "text/plain")
		require.NoError(t, err)
	}
	for i := range 252 {
		name := fmt.Sprintf("file-%03d", i)
		_, err := s.CreateFile(ctx, s.RootID(), name, fakeHash(name), 1, "text/plain")
		require.NoError(t, err)
	}
	for _, size := range []int{50, 127, 250} {
		requireFlatRootPageMatches(t, s, size, true)
	}
	first, err := s.ListDocuments(ctx, DocumentCatalogQuery{}, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	next, err := s.ListDocuments(ctx, DocumentCatalogQuery{}, &first.LastPosition, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	back, err := s.ListDocuments(ctx, DocumentCatalogQuery{}, &next.FirstPosition, DocumentCatalogTraversalPrevious)
	require.NoError(t, err)
	require.Equal(t, first.Items, back.Items)
	require.Equal(t, first.LastPosition, back.LastPosition)

	// A name past the bound, even after the first page, keeps the existing error.
	long, err := s.CreateFile(ctx, s.RootID(), strings.Repeat("界", 256), fakeHash("long"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.ListDocuments(ctx, DocumentCatalogQuery{}, nil, DocumentCatalogTraversalNext)
	require.ErrorIs(t, err, ErrInvalidDocumentQuery)
	long, _, err = s.Trash(ctx, long.ID, long.Revision)
	require.NoError(t, err)
	requireFlatRootPageMatches(t, s, 50, true)
	_, _, err = s.Restore(ctx, long.ID, long.Revision)
	require.NoError(t, err)
	_, err = s.ListDocuments(ctx, DocumentCatalogQuery{PageSize: 250}, nil, DocumentCatalogTraversalNext)
	require.ErrorIs(t, err, ErrInvalidDocumentQuery)
	_, _, err = s.TrashPath(ctx, "/"+long.Name)
	require.NoError(t, err)

	// A directory before or after the files selects the subtree query.
	for _, name := range []string{"0-dir", "zz-dir"} {
		dir, err := s.Mkdir(ctx, s.RootID(), name)
		require.NoError(t, err)
		_, err = s.CreateFile(ctx, dir.ID, "inner", fakeHash("inner"), 1, "text/plain")
		require.NoError(t, err)
		requireFlatRootPageMatches(t, s, 50, false)
		_, _, err = s.TrashPath(ctx, "/"+name)
		require.NoError(t, err)
	}
}

// requireFlatRootPageMatches compares the flat page with the subtree query's
// first page in one snapshot.
func requireFlatRootPageMatches(t *testing.T, s *Store, size int, flat bool) {
	t.Helper()
	ctx := t.Context()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	query, err := NormalizeDocumentCatalogQuery(DocumentCatalogQuery{PageSize: size})
	require.NoError(t, err)
	root, eligible, _, err := flatDocumentCatalogRoot(ctx, tx, s.RootID(), s.postgresSchema != "")
	require.NoError(t, err)
	require.Equal(t, flat, eligible)
	want, err := s.queryDocumentCatalogPage(ctx, tx, query, nil, DocumentCatalogTraversalNext,
		append(documentCatalogArgs(root.ID, "/"), false))
	require.NoError(t, err)
	if !flat {
		page, err := s.ListDocuments(ctx, query, nil, DocumentCatalogTraversalNext)
		require.NoError(t, err)
		require.Equal(t, want.Items, page.Items)
		return
	}
	got, served, err := s.queryFlatRootPage(ctx, tx, query, root.ID)
	require.NoError(t, err)
	require.True(t, served)
	require.Equal(t, want, got)
}

func checkDocumentCatalogFlatRootSkipsFilesWithoutCurrentVersion(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	var first Node
	for _, name := range []string{"a", "b", "c"} {
		node, err := s.CreateFile(ctx, s.RootID(), name, fakeHash(name), 1, "text/plain")
		require.NoError(t, err)
		if name == "a" {
			first = node
		}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET current_version_id=NULL WHERE name=$1`, "a")
	require.NoError(t, err)
	page, err := s.ListDocuments(ctx, DocumentCatalogQuery{PageSize: 1}, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Equal(t, []string{"/b"}, documentCatalogPaths(page.Items))
	require.True(t, page.HasNext)
	_, err = s.db.ExecContext(ctx, `UPDATE nodes SET current_version_id=$1 WHERE id=$2`, first.CurrentVersionID, first.ID)
	require.NoError(t, err)
	dir, err := s.Mkdir(ctx, s.RootID(), "0-folder")
	require.NoError(t, err)
	missing, err := s.CreateFile(ctx, dir.ID, "file", fakeHash("missing"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `UPDATE nodes SET current_version_id=NULL WHERE id=$1`, missing.ID)
	require.NoError(t, err)
	page, err = s.ListDocuments(ctx, DocumentCatalogQuery{PageSize: 1}, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Equal(t, []string{"/a"}, documentCatalogPaths(page.Items))
	require.True(t, page.HasNext)
}

func checkDocumentCatalogFlatRootPlanPostgres(t *testing.T) {
	t.Helper()
	s := newPostgresQueryStore(t)
	checkDocumentCatalogFlatRootPage(t, s)
	tx, err := s.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(t.Context(), "SET LOCAL enable_seqscan=off")
	require.NoError(t, err)
	for _, tc := range []struct {
		query   string
		args    []any
		indexes []string
	}{
		{flatDocumentCatalogRootSQL(true), []any{s.RootID()}, []string{"nodes_live_oversized_file_names"}},
		{flatRootPageSQL(true), []any{s.RootID(), 251, 0}, []string{"nodes_live_children", "nodes_parent"}},
	} {
		rows, err := tx.QueryContext(t.Context(), "EXPLAIN "+tc.query, tc.args...)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var plan []string
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			plan = append(plan, line)
		}
		require.NoError(t, rows.Err())
		planText := strings.Join(plan, "\n")
		require.True(t, slices.ContainsFunc(tc.indexes, func(index string) bool { return strings.Contains(planText, index) }), planText)
	}
}

func TestDocumentCatalogBoundedTreePage(t *testing.T) {
	t.Parallel()
	for _, driver := range walkTestDrivers() {
		t.Run(driver.name, func(t *testing.T) {
			checkDocumentCatalogBoundedTreePage(t, newTestStoreWithDriver(t, driver.driver))
		})
	}
}

func checkDocumentCatalogBoundedTreePage(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	for _, name := range []string{"0-empty", "1-empty"} {
		_, err := s.Mkdir(ctx, s.RootID(), name)
		require.NoError(t, err)
	}
	firstDir, err := s.Mkdir(ctx, s.RootID(), "a")
	require.NoError(t, err)
	lastDir, err := s.Mkdir(ctx, s.RootID(), "z")
	require.NoError(t, err)
	{
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		require.NoError(t, err)
		budget := &catalogChildBudget{remaining: maxDocumentCatalogChildQueries}
		dirs, safe, err := catalogTreeDirectories(ctx, tx, s.RootID(), s.postgresSchema != "", budget)
		require.NoError(t, err)
		require.True(t, safe)
		_, reads, safe, err := catalogTreeCandidates(ctx, tx, dirs, 251, budget)
		require.NoError(t, err)
		require.True(t, safe)
		require.Equal(t, 5, reads)
		require.Zero(t, budget.remaining)
		_, reads, safe, err = catalogTreeCandidates(ctx, tx, dirs, 251, budget)
		require.NoError(t, err)
		require.False(t, safe)
		require.Zero(t, reads)
		require.NoError(t, tx.Rollback())
	}
	for i := range 255 {
		name := fmt.Sprintf("file-%03d", i)
		_, err = s.CreateFile(ctx, firstDir.ID, name, fakeHash(name), 1, "text/plain")
		require.NoError(t, err)
	}
	_, err = s.CreateFile(ctx, lastDir.ID, "last", fakeHash("last"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "middle", fakeHash("middle"), 1, "text/plain")
	require.NoError(t, err)

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, err)
	budget := &catalogChildBudget{remaining: maxDocumentCatalogChildQueries}
	dirs, safe, err := catalogTreeDirectories(ctx, tx, s.RootID(), s.postgresSchema != "", budget)
	require.NoError(t, err)
	require.True(t, safe)
	require.Len(t, dirs, maxDocumentCatalogDirectories+1)
	candidates, reads, safe, err := catalogTreeCandidates(ctx, tx, dirs, 51, budget)
	require.NoError(t, err)
	require.True(t, safe)
	require.Len(t, candidates, 51)
	require.Equal(t, 4, reads, "the folder after the page needs no file read")
	require.Equal(t, 1, budget.remaining)
	_, reads, safe, err = catalogTreeCandidates(ctx, tx, dirs, 51, &catalogChildBudget{})
	require.NoError(t, err)
	require.False(t, safe)
	require.Zero(t, reads)
	_, safe, err = catalogTreeDirectories(ctx, tx, s.RootID(), s.postgresSchema != "", &catalogChildBudget{remaining: 1})
	require.NoError(t, err)
	require.False(t, safe)
	query, err := NormalizeDocumentCatalogQuery(DocumentCatalogQuery{PageSize: 50})
	require.NoError(t, err)
	want, err := s.queryDocumentCatalogPage(ctx, tx, query, nil, DocumentCatalogTraversalNext,
		append(documentCatalogArgs(s.RootID(), "/"), false))
	require.NoError(t, err)
	got, served, err := s.queryBoundedTreePage(ctx, tx, query, s.RootID())
	require.NoError(t, err)
	require.True(t, served)
	require.Equal(t, want, got)
	for _, size := range []int{127, 250} {
		larger := query
		larger.PageSize = size
		want, err = s.queryDocumentCatalogPage(ctx, tx, larger, nil, DocumentCatalogTraversalNext,
			append(documentCatalogArgs(s.RootID(), "/"), false))
		require.NoError(t, err)
		got, served, err = s.queryBoundedTreePage(ctx, tx, larger, s.RootID())
		require.NoError(t, err)
		require.True(t, served)
		require.Equal(t, want, got)
	}
	require.NoError(t, tx.Rollback())

	first, err := s.ListDocuments(ctx, query, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	second, err := s.ListDocuments(ctx, query, &first.LastPosition, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	back, err := s.ListDocuments(ctx, query, &second.FirstPosition, DocumentCatalogTraversalPrevious)
	require.NoError(t, err)
	require.Equal(t, first.Items, back.Items)
	require.Equal(t, first.FirstPosition, back.FirstPosition)
	require.Equal(t, first.LastPosition, back.LastPosition)

	// An invalid file outside the page still makes the first request fail.
	long, err := s.CreateFile(ctx, lastDir.ID, strings.Repeat("界", 256), fakeHash("long-tree"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.ListDocuments(ctx, query, nil, DocumentCatalogTraversalNext)
	require.ErrorIs(t, err, ErrInvalidDocumentQuery)
	_, _, err = s.Trash(ctx, long.ID, long.Revision)
	require.NoError(t, err)

	// A fifth directory exhausts the fixed budget and uses the subtree query.
	_, err = s.Mkdir(ctx, s.RootID(), "overflow")
	require.NoError(t, err)
	tx, err = s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, err)
	_, safe, err = catalogTreeDirectories(ctx, tx, s.RootID(), s.postgresSchema != "", &catalogChildBudget{remaining: maxDocumentCatalogChildQueries})
	require.NoError(t, err)
	require.False(t, safe)
	require.NoError(t, tx.Rollback())
	fallback, err := s.ListDocuments(ctx, query, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Equal(t, first.Items, fallback.Items)
	require.Equal(t, first.LastPosition, fallback.LastPosition)

	for _, path := range []string{"/0-empty", "/1-empty", "/overflow"} {
		_, _, err = s.TrashPath(ctx, path)
		require.NoError(t, err)
	}
	sub, err := s.Mkdir(ctx, firstDir.ID, "sub")
	require.NoError(t, err)
	deep, err := s.Mkdir(ctx, sub.ID, "deep")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, deep.ID, "file", fakeHash("deep"), 1, "text/plain")
	require.NoError(t, err)
	tx, err = s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, err)
	want, err = s.queryDocumentCatalogPage(ctx, tx, query, nil, DocumentCatalogTraversalNext,
		append(documentCatalogArgs(s.RootID(), "/"), false))
	require.NoError(t, err)
	got, served, err = s.queryBoundedTreePage(ctx, tx, query, s.RootID())
	require.NoError(t, err)
	require.True(t, served)
	require.Equal(t, want, got)
	require.NoError(t, tx.Rollback())
	_, err = s.CreateFile(ctx, deep.ID, strings.Repeat("x", 256), fakeHash("deep-long"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.ListDocuments(ctx, query, nil, DocumentCatalogTraversalNext)
	require.ErrorIs(t, err, ErrInvalidDocumentQuery)
}
