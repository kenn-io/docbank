package querystore_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func TestDocumentCatalogSortsCurrentLiveFilesDeterministically(t *testing.T) {
	t.Parallel()
	drivers := []struct {
		name   string
		driver docsqlite.Driver
	}{{"default", corestore.DefaultSQLiteDriver()}, {"pure Go", modernc.Driver{}}}
	for _, driver := range drivers {
		t.Run(driver.name, func(t *testing.T) {
			checkDocumentCatalogSortsCurrentLiveFilesDeterministically(t, storetest.NewTestStoreWithDriver(t, driver.driver))
		})
	}
}

func checkDocumentCatalogSortsCurrentLiveFilesDeterministically(t *testing.T, s *store.Store) {
	t.Helper()
	seedDocumentCatalog(t, s)
	wants := map[querystore.DocumentCatalogSort][]string{
		querystore.DocumentCatalogSortPath:       {"/alpha/beta.md", "/alpha/zeta.pdf", "/beta/alpha.txt", "/gamma.bin"},
		querystore.DocumentCatalogSortName:       {"/beta/alpha.txt", "/alpha/beta.md", "/gamma.bin", "/alpha/zeta.pdf"},
		querystore.DocumentCatalogSortModifiedAt: {"/alpha/beta.md", "/gamma.bin", "/alpha/zeta.pdf", "/beta/alpha.txt"},
		querystore.DocumentCatalogSortSize:       {"/beta/alpha.txt", "/gamma.bin", "/alpha/beta.md", "/alpha/zeta.pdf"},
		querystore.DocumentCatalogSortMediaType:  {"/gamma.bin", "/alpha/zeta.pdf", "/alpha/beta.md", "/beta/alpha.txt"},
	}
	for sortBy, ascending := range wants {
		for _, direction := range []querystore.DocumentCatalogDirection{
			querystore.DocumentCatalogDirectionAscending, querystore.DocumentCatalogDirectionDescending,
		} {
			t.Run(string(sortBy)+"/"+string(direction), func(t *testing.T) {
				page, err := s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{
					PathPrefix: "/", Sort: sortBy, Direction: direction, PageSize: 10,
				}, nil, querystore.DocumentCatalogTraversalNext)
				require.NoError(t, err)
				want := append([]string(nil), ascending...)
				if direction == querystore.DocumentCatalogDirectionDescending {
					reverseStrings(want)
				}
				assert.Equal(t, want, storetest.DocumentCatalogPaths(page.Items))
				assert.False(t, page.HasPrevious)
				assert.False(t, page.HasNext)
			})
		}
	}
}

func TestDocumentCatalogNormalizesPathPrefixAndUsesStableTies(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogNormalizesPathPrefixAndUsesStableTies(t, storetest.New(t))
}

func checkDocumentCatalogNormalizesPathPrefixAndUsesStableTies(t *testing.T, s *store.Store) {
	t.Helper()
	alpha := storetest.MustDir(t, s, s.RootID(), "alpha")
	beta := storetest.MustDir(t, s, s.RootID(), "beta")
	for index, parent := range []int64{alpha.ID, beta.ID} {
		node, createErr := s.CreateFile(t.Context(), parent, "shared.txt", storetest.FakeHash(fmt.Sprintf("d%d", index)), 7, "text/plain")
		require.NoError(t, createErr)
		_, updateErr := s.DB.ExecContext(t.Context(), `UPDATE nodes SET modified_at=$1 WHERE id=$2`,
			"2026-08-28T10:00:00.000000000Z", node.ID)
		require.NoError(t, updateErr)
	}

	page, err := s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{
		PathPrefix: "//alpha///", Sort: querystore.DocumentCatalogSortName,
		Direction: querystore.DocumentCatalogDirectionAscending, PageSize: 10,
	}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	assert.Equal(t, "/alpha", page.Query.PathPrefix)
	assert.Equal(t, []string{"/alpha/shared.txt"}, storetest.DocumentCatalogPaths(page.Items))

	page, err = s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{
		PathPrefix: "/", Sort: querystore.DocumentCatalogSortSize,
		Direction: querystore.DocumentCatalogDirectionAscending, PageSize: 10,
	}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	assert.Equal(t, []string{"/alpha/shared.txt", "/beta/shared.txt"}, storetest.DocumentCatalogPaths(page.Items),
		"equal primary values must break ties by canonical path then node ID")
}

func TestDocumentCatalogDefaultsAndHardPageMaximum(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for i := range 251 {
		storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("doc-%03d.txt", i),
			storetest.FakeHash(fmt.Sprintf("%04d", i)), int64(i+1), "text/plain")
	}

	page, err := s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	assert.Equal(t, 50, page.Query.PageSize)
	assert.Len(t, page.Items, 50)
	assert.True(t, page.HasNext)

	page, err = s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{PageSize: 250}, nil,
		querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	assert.Len(t, page.Items, 250)
	assert.True(t, page.HasNext)

	_, err = s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{PageSize: 251}, nil,
		querystore.DocumentCatalogTraversalNext)
	require.ErrorIs(t, err, corestore.ErrInvalidDocumentQuery)
}

func TestResolveDocumentSummariesPreservesOrderAndRejectsStaleIdentity(t *testing.T) {
	t.Parallel()
	checkResolveDocumentSummariesPreservesOrderAndRejectsStaleIdentity(t, storetest.New(t))
}

func checkResolveDocumentSummariesPreservesOrderAndRejectsStaleIdentity(t *testing.T, s *store.Store) {
	t.Helper()
	first := storetest.MustFile(t, s, s.RootID(), "first.md", storetest.FakeHash("resolve-first"), 1, "text/markdown")
	second := storetest.MustFile(t, s, s.RootID(), "second.md", storetest.FakeHash("resolve-second"), 2, "text/markdown")

	items, err := s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{
		{NodeID: second.ID, ContentVersionID: second.CurrentVersionID, Path: "/second.md"},
		{NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Path: "/first.md"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"/second.md", "/first.md"}, storetest.DocumentCatalogPaths(items))

	_, err = s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{{
		NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Path: "/moved.md",
	}})
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)
	_, err = s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{
		{NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Path: "/first.md"},
		{NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Path: "/first.md"},
	})
	require.ErrorIs(t, err, corestore.ErrInvalidDocumentQuery)
}

func TestResolveDocumentSummariesTracksLiveAncestors(t *testing.T) {
	t.Parallel()
	checkResolveDocumentSummariesTracksLiveAncestors(t, storetest.New(t))
}

func checkResolveDocumentSummariesTracksLiveAncestors(t *testing.T, s *store.Store) {
	t.Helper()
	dir, err := s.MkdirAll(t.Context(), "/folder/nested")
	require.NoError(t, err)
	file := storetest.MustFile(t, s, dir.ID, "report.bin", storetest.FakeHash("nested-report"), 7, "")
	identity := querystore.DocumentCatalogIdentity{
		NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/folder/nested/report.bin",
	}
	items, err := s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{identity})
	require.NoError(t, err)
	require.Equal(t, []string{"/folder/nested/report.bin"}, storetest.DocumentCatalogPaths(items))
	shortened := identity
	shortened.Path = "/nested/report.bin"
	_, err = s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{shortened})
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)

	folder := storetest.MustNodeAt(t, s, "/folder")
	folder = storetest.MustMove(t, s, folder.ID, s.RootID(), "moved", folder.Revision)
	_, err = s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{identity})
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)
	identity.Path = "/moved/nested/report.bin"
	items, err = s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{identity})
	require.NoError(t, err)
	require.Equal(t, []string{"/moved/nested/report.bin"}, storetest.DocumentCatalogPaths(items))

	storetest.MustTrash(t, s, folder.ID, folder.Revision)
	_, err = s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{identity})
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)
}

func TestResolveDocumentSummariesRejectsEntireStaleBatch(t *testing.T) {
	t.Parallel()
	checkResolveDocumentSummariesRejectsEntireStaleBatch(t, storetest.New(t))
}

func checkResolveDocumentSummariesRejectsEntireStaleBatch(t *testing.T, s *store.Store) {
	t.Helper()
	file := storetest.MustFile(t, s, s.RootID(), "report.bin", storetest.FakeHash("old-report"), 7, "")
	old := querystore.DocumentCatalogIdentity{NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/report.bin"}
	file, _ = storetest.MustReplace(t, s, file.ID, file.Revision, storetest.FakeHash("new-report"), 8, "")
	current := querystore.DocumentCatalogIdentity{NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/report.bin"}
	missing := current
	missing.NodeID += 1000
	for _, stale := range []querystore.DocumentCatalogIdentity{old, missing} {
		for _, identities := range [][]querystore.DocumentCatalogIdentity{{current, stale}, {stale, current}} {
			items, err := s.ResolveDocumentSummaries(t.Context(), identities)
			require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)
			require.Nil(t, items)
		}
	}
	items, err := s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{current})
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, int64(8), items[0].Size)
	storetest.MustTrash(t, s, file.ID, file.Revision)
	_, err = s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{current})
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)
}

func TestDocumentCatalogPaginationMatrix(t *testing.T) {
	t.Parallel()
	drivers := []struct {
		name   string
		driver docsqlite.Driver
	}{{"default", corestore.DefaultSQLiteDriver()}, {"pure Go", modernc.Driver{}}}
	for _, driver := range drivers {
		t.Run(driver.name, func(t *testing.T) {
			checkDocumentCatalogPaginationMatrix(t, func(t *testing.T) *store.Store {
				t.Helper()
				return storetest.NewTestStoreWithDriver(t, driver.driver)
			})
		})
	}
}

func checkDocumentCatalogPaginationMatrix(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	sorts := []querystore.DocumentCatalogSort{
		querystore.DocumentCatalogSortPath, querystore.DocumentCatalogSortName, querystore.DocumentCatalogSortModifiedAt,
		querystore.DocumentCatalogSortSize, querystore.DocumentCatalogSortMediaType,
	}
	for _, sortBy := range sorts {
		for _, direction := range []querystore.DocumentCatalogDirection{
			querystore.DocumentCatalogDirectionAscending, querystore.DocumentCatalogDirectionDescending,
		} {
			t.Run(string(sortBy)+"/"+string(direction), func(t *testing.T) {
				s := open(t)
				nodes := seedTiedDocumentCatalog(t, s)
				want := []string{"/a/shared.txt", "/b/shared.txt", "/c/shared.txt",
					"/d/shared.txt", "/e/shared.txt", "/f/shared.txt"}
				if direction == querystore.DocumentCatalogDirectionDescending {
					reverseStrings(want)
				}
				query := querystore.DocumentCatalogQuery{Sort: sortBy, Direction: direction, PageSize: 2}
				first, err := s.ListDocuments(t.Context(), query, nil, querystore.DocumentCatalogTraversalNext)
				require.NoError(t, err)
				second, err := s.ListDocuments(t.Context(), query, &first.LastPosition,
					querystore.DocumentCatalogTraversalNext)
				require.NoError(t, err)
				third, err := s.ListDocuments(t.Context(), query, &second.LastPosition,
					querystore.DocumentCatalogTraversalNext)
				require.NoError(t, err)
				assert.Equal(t, want[:2], storetest.DocumentCatalogPaths(first.Items))
				assert.Equal(t, want[2:4], storetest.DocumentCatalogPaths(second.Items))
				assert.Equal(t, want[4:], storetest.DocumentCatalogPaths(third.Items))
				assert.False(t, first.HasPrevious)
				assert.True(t, first.HasNext)
				assert.True(t, second.HasPrevious)
				assert.True(t, second.HasNext)
				assert.True(t, third.HasPrevious)
				assert.False(t, third.HasNext)

				backSecond, err := s.ListDocuments(t.Context(), query, &third.FirstPosition,
					querystore.DocumentCatalogTraversalPrevious)
				require.NoError(t, err)
				backFirst, err := s.ListDocuments(t.Context(), query, &backSecond.FirstPosition,
					querystore.DocumentCatalogTraversalPrevious)
				require.NoError(t, err)
				assert.Equal(t, want[2:4], storetest.DocumentCatalogPaths(backSecond.Items))
				assert.Equal(t, want[:2], storetest.DocumentCatalogPaths(backFirst.Items))
				assert.True(t, backSecond.HasPrevious)
				assert.True(t, backSecond.HasNext)
				assert.False(t, backFirst.HasPrevious)
				assert.True(t, backFirst.HasNext)

				previousBoundary := third.FirstPosition
				deletedPrevious := nodes[want[4]]
				storetest.MustTrash(t, s, deletedPrevious.ID, deletedPrevious.Revision)
				afterPreviousDeletion, err := s.ListDocuments(t.Context(), query, &previousBoundary,
					querystore.DocumentCatalogTraversalPrevious)
				require.NoError(t, err)
				assert.Equal(t, want[2:4], storetest.DocumentCatalogPaths(afterPreviousDeletion.Items),
					"deleting a previous boundary must not restart or skip the prior live key")

				boundary := first.LastPosition
				deleted := nodes[want[1]]
				storetest.MustTrash(t, s, deleted.ID, deleted.Revision)
				afterDeletion, err := s.ListDocuments(t.Context(), query, &boundary,
					querystore.DocumentCatalogTraversalNext)
				require.NoError(t, err)
				assert.Equal(t, want[2:4], storetest.DocumentCatalogPaths(afterDeletion.Items),
					"deleting the exact boundary must not restart or skip the next live key")
				assert.True(t, afterDeletion.HasPrevious)
				assert.True(t, afterDeletion.HasNext)
			})
		}
	}
}

func TestDocumentCatalogEmptyPagesHaveNoContinuations(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogEmptyPagesHaveNoContinuations(t, storetest.New(t))
}

func checkDocumentCatalogEmptyPagesHaveNoContinuations(t *testing.T, s *store.Store) {
	t.Helper()
	storetest.MustFile(t, s, s.RootID(), "only.bin", storetest.FakeHash("only"), 1, "")
	for _, sortBy := range []querystore.DocumentCatalogSort{querystore.DocumentCatalogSortPath, querystore.DocumentCatalogSortMediaType} {
		for _, direction := range []querystore.DocumentCatalogDirection{
			querystore.DocumentCatalogDirectionAscending, querystore.DocumentCatalogDirectionDescending,
		} {
			query := querystore.DocumentCatalogQuery{Sort: sortBy, Direction: direction, PageSize: 1}
			page, err := s.ListDocuments(t.Context(), query, nil, querystore.DocumentCatalogTraversalNext)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			assert.False(t, page.HasPrevious)
			assert.False(t, page.HasNext)
			for _, traversal := range []querystore.DocumentCatalogTraversal{
				querystore.DocumentCatalogTraversalNext, querystore.DocumentCatalogTraversalPrevious,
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
	checkDocumentCatalogMaximumPathPositionTraversesBothDirections(t, storetest.New(t))
}

func checkDocumentCatalogMaximumPathPositionTraversesBothDirections(t *testing.T, s *store.Store) {
	t.Helper()
	storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("path-a"), 1, "text/plain")
	parentID := s.RootID()
	segments := make([]string, 0, corestore.MaxWalkDepth)
	for depth := range corestore.MaxWalkDepth - 1 {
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
	file := storetest.MustFile(t, s, parentID, fileName, storetest.FakeHash("max-path"), 1, "text/plain")
	segments = append(segments, fileName)
	maxPath := "/" + strings.Join(segments, "/")
	require.Len(t, maxPath, corestore.MaxWalkPathBytes)
	storetest.MustFile(t, s, s.RootID(), "z.txt", storetest.FakeHash("path-z"), 1, "text/plain")

	query := querystore.DocumentCatalogQuery{PageSize: 1}
	first, err := s.ListDocuments(t.Context(), query, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	middle, err := s.ListDocuments(t.Context(), query, &first.LastPosition, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	last, err := s.ListDocuments(t.Context(), query, &middle.LastPosition, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	back, err := s.ListDocuments(t.Context(), query, &middle.FirstPosition,
		querystore.DocumentCatalogTraversalPrevious)
	require.NoError(t, err)
	assert.Equal(t, maxPath, middle.Items[0].Path)
	assert.Equal(t, "/z.txt", last.Items[0].Path)
	assert.Equal(t, "/a.txt", back.Items[0].Path)
	items, err := s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{{
		NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: maxPath,
	}})
	require.NoError(t, err)
	assert.Equal(t, []string{maxPath}, storetest.DocumentCatalogPaths(items))
}

func TestDocumentCatalogReturnsOnlySummaryProcessingAndActiveRenditionIdentity(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogReturnsOnlySummaryProcessingAndActiveRenditionIdentity(t, storetest.New(t))
}

func checkDocumentCatalogReturnsOnlySummaryProcessingAndActiveRenditionIdentity(t *testing.T, s *store.Store) {
	t.Helper()
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	_, waiter := storetest.QueueRendition(t, s, request)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: waiter.AttachmentID, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-28T10:00:00.000000000Z",
	}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment,
		"2026-08-28T10:01:00.000000000Z", storetest.FakeHash("a8")))

	page, err := s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{
		PathPrefix: "/", PageSize: 10,
	}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	item := page.Items[0]
	assert.Equal(t, versions[0], item.ContentVersionID)
	assert.Equal(t, "queued", item.LatestProcessingState)
	require.Len(t, item.ActiveRenditions, 1)
	assert.Equal(t, processingstore.DocumentRenditionIdentity{
		ProfileFingerprint: profile.Fingerprint,
		AttachmentID:       attachment.ID,
		BuildID:            build.ID,
	}, item.ActiveRenditions[0])
	resolved, err := s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{
		{NodeID: page.Items[1].NodeID, ContentVersionID: versions[1], Path: page.Items[1].Path},
		{NodeID: item.NodeID, ContentVersionID: versions[0], Path: item.Path},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"/synthetic-source-b.pdf", "/synthetic-source-a.pdf"}, storetest.DocumentCatalogPaths(resolved))
	assert.Equal(t, "queued", resolved[1].LatestProcessingState)
	assert.Equal(t, []processingstore.DocumentRenditionIdentity{{
		ProfileFingerprint: profile.Fingerprint,
		AttachmentID:       attachment.ID,
		BuildID:            build.ID,
	}}, resolved[1].ActiveRenditions)
	assert.Empty(t, resolved[0].ActiveRenditions)
}

func TestDocumentCatalogLatestProcessingStateUsesJobTransitionRecency(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogLatestProcessingStateUsesJobTransitionRecency(t, storetest.New(t))
}

func checkDocumentCatalogLatestProcessingStateUsesJobTransitionRecency(t *testing.T, s *store.Store) {
	t.Helper()
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))
	first, _ := storetest.QueueRendition(t, s, firstRequest)

	secondProfile := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.Rendition.MaxUnits++
	})
	secondRequest := storetest.RenditionJobTestRequest(versions[0], secondProfile)
	second, _ := storetest.QueueRendition(t, s, secondRequest)
	require.NotEqual(t, first.ID, second.ID)

	transitionedAt := time.Now().UTC().Add(time.Second)
	_, err := s.ClaimRenditionJob(t.Context(), first.ID, "worker:catalog", transitionedAt, time.Minute, nil)
	require.NoError(t, err)

	page, err := s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{}, nil,
		querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.NotEmpty(t, page.Items)
	assert.Equal(t, "running", page.Items[0].LatestProcessingState)
}

func TestDocumentCatalogReturnsOnlyTheCurrentContentVersion(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogReturnsOnlyTheCurrentContentVersion(t, storetest.New(t))
}

func checkDocumentCatalogReturnsOnlyTheCurrentContentVersion(t *testing.T, s *store.Store) {
	t.Helper()
	created := storetest.MustFile(t, s, s.RootID(), "versioned.txt", storetest.FakeHash("old"), 3, "text/plain")
	current, _ := storetest.MustReplace(t, s, created.ID, created.Revision,
		storetest.FakeHash("current"), 7, "text/markdown")

	page, err := s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{}, nil,
		querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, current.CurrentVersionID, page.Items[0].ContentVersionID)
	assert.Equal(t, int64(7), page.Items[0].Size)
	assert.Equal(t, "text/markdown", page.Items[0].MediaType)
}

func seedDocumentCatalog(t *testing.T, s *store.Store) {
	t.Helper()
	alpha := storetest.MustDir(t, s, s.RootID(), "alpha")
	beta := storetest.MustDir(t, s, s.RootID(), "beta")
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
			storetest.FakeHash(fmt.Sprintf("catalog-%d", index)), fixture.size, fixture.media)
		require.NoError(t, createErr)
		_, updateErr := s.DB.ExecContext(t.Context(), `UPDATE nodes SET modified_at=$1 WHERE id=$2`, fixture.modified, node.ID)
		require.NoError(t, updateErr)
	}
	hidden := storetest.MustFile(t, s, alpha.ID, "hidden.txt", storetest.FakeHash("hidden"), 5, "text/plain")
	storetest.MustTrash(t, s, hidden.ID, hidden.Revision)
}

func seedTiedDocumentCatalog(t *testing.T, s *store.Store) map[string]corestore.Node {
	t.Helper()
	nodes := make(map[string]corestore.Node, 6)
	for index, directoryName := range []string{"a", "b", "c", "d", "e", "f"} {
		dir := storetest.MustDir(t, s, s.RootID(), directoryName)
		node := storetest.MustFile(t, s, dir.ID, "shared.txt",
			storetest.FakeHash(fmt.Sprintf("matrix-%d", index)), 7, `text/plain; charset="a\\b"`)
		storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=$1 WHERE id=$2`,
			"2026-08-28T10:00:00.000000000Z", node.ID)
		nodes["/"+directoryName+"/shared.txt"] = node
	}
	return nodes
}

func reverseStrings(items []string) {
	for left, right := 0, len(items)-1; left < right; left, right = left+1, right-1 {
		items[left], items[right] = items[right], items[left]
	}
}

func TestDocumentCatalogRejectsUnboundedTraversal(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogRejectsUnboundedTraversal(t, storetest.New)
}

func checkDocumentCatalogRejectsUnboundedTraversal(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for _, fixture := range []struct {
		name    string
		depth   int
		segment string
	}{
		{"depth", corestore.MaxWalkDepth, "dir"},
		{"path bytes", 128, strings.Repeat("界", 85)},
		{"name", 1, strings.Repeat("x", 256)},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			s := open(t)
			parent := s.RootID()
			for range fixture.depth {
				dir := storetest.MustDir(t, s, parent, fixture.segment)
				parent = dir.ID
			}
			fileName := "file.txt"
			if fixture.name == "name" {
				fileName = strings.Repeat("x", 256)
			}
			storetest.MustFile(t, s, parent, fileName, storetest.FakeHash("bounded-catalog"), 1, "text/plain")
			_, err := s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{}, nil, querystore.DocumentCatalogTraversalNext)
			require.ErrorIs(t, err, corestore.ErrInvalidDocumentQuery)
			scoped := storetest.MustDir(t, s, s.RootID(), "scoped")
			storetest.MustFile(t, s, scoped.ID, "valid.txt", storetest.FakeHash("bounded-scoped"), 1, "text/plain")
			page, err := s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{PathPrefix: "/scoped"}, nil, querystore.DocumentCatalogTraversalNext)
			require.NoError(t, err)
			require.Equal(t, []string{"/scoped/valid.txt"}, storetest.DocumentCatalogPaths(page.Items))
		})
	}
}

func TestDocumentCatalogPreservesLongDirectoryNames(t *testing.T) {
	t.Parallel()
	checkDocumentCatalogPreservesLongDirectoryNames(t, storetest.New(t))
}

func checkDocumentCatalogPreservesLongDirectoryNames(t *testing.T, s *store.Store) {
	t.Helper()
	name := strings.Repeat("x", 256)
	dir := storetest.MustDir(t, s, s.RootID(), name)
	file := storetest.MustFile(t, s, dir.ID, "file.txt", storetest.FakeHash("long-directory"), 1, "text/plain")
	for _, prefix := range []string{"/", "/" + name} {
		page, err := s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{PathPrefix: prefix}, nil, querystore.DocumentCatalogTraversalNext)
		require.NoError(t, err)
		require.Equal(t, []string{"/" + name + "/file.txt"}, storetest.DocumentCatalogPaths(page.Items))
	}
	items, err := s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{{
		NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/" + name + "/file.txt",
	}})
	require.NoError(t, err)
	assert.Equal(t, []string{"/" + name + "/file.txt"}, storetest.DocumentCatalogPaths(items))
	file = storetest.MustFile(t, s, s.RootID(), name+".txt", storetest.FakeHash("long-file"), 1, "text/plain")
	_, err = s.ListDocuments(t.Context(), querystore.DocumentCatalogQuery{PathPrefix: "/" + name + ".txt"}, nil, querystore.DocumentCatalogTraversalNext)
	require.ErrorIs(t, err, corestore.ErrInvalidDocumentQuery)
	_, err = s.ResolveDocumentSummaries(t.Context(), []querystore.DocumentCatalogIdentity{{
		NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Path: "/" + name + ".txt",
	}})
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)
}

func TestDocumentCatalogPlan(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			s := storetest.NewTestStoreWithDriver(t, driver.Driver)
			assert.Contains(t, storetest.ExplainQueryPlan(t, s, querystore.DocumentCatalogRootSQL(false), s.RootID()), "nodes_live_children")
			query, args := querystore.CatalogTreeCandidatesSQL([]querystore.CatalogEntry{{ID: s.RootID(), Path: "/"}}, 251, nil, false, false)
			assert.Contains(t, storetest.ExplainQueryPlan(t, s, query, args...), "nodes_live_children")
		})
	}
}

// checkDocumentCatalogPlanPostgres verifies that PostgreSQL uses the partial
// oversized-name index and the covering index-only scan on nodes_live_children
// for the flat-root catalog fast path.
func checkDocumentCatalogPlanPostgres(t *testing.T) {
	t.Helper()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	// Seed enough live root files for the planner to choose index scans over a
	// sequential scan.
	for i := range 1000 {
		name := fmt.Sprintf("file-%04d", i)
		storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash(name), 1, "text/plain")
	}
	// Run VACUUM ANALYZE as the schema owner. The runtime role silently skips
	// ANALYZE with a warning, and without a populated visibility map the
	// planner prices nodes_live_children as doing heap fetches and falls back
	// to a narrower non-covering index scan.
	_, err := setup.ExecContext(t.Context(), "VACUUM ANALYZE documents.nodes")
	require.NoError(t, err)
	filesSQL, filesArgs := querystore.CatalogTreeCandidatesSQL([]querystore.CatalogEntry{{ID: s.RootID(), Path: "/"}}, 251, nil, false, true)
	for _, tc := range []struct {
		query string
		args  []any
		want  string
	}{
		{querystore.DocumentCatalogRootSQL(true), []any{s.RootID()}, "nodes_live_oversized_file_names"},
		{filesSQL, filesArgs, "Index Only Scan using nodes_live_children"},
	} {
		rows, err := s.DB.QueryContext(t.Context(), "EXPLAIN "+tc.query, tc.args...)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var plan []string
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			plan = append(plan, line)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.Contains(t, strings.Join(plan, "\n"), tc.want)
	}
}

// Compare the bounded walk and subtree query within the same snapshot.
func requireCatalogPageMatches(t *testing.T, s *store.Store, size int) {
	t.Helper()
	ctx := t.Context()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	query, err := querystore.NormalizeDocumentCatalogQuery(querystore.DocumentCatalogQuery{PageSize: size})
	require.NoError(t, err)
	root, hasDirs, eligible, err := querystore.DocumentCatalogRoot(ctx, tx, s.RootID(), s.PostgresSchema != "")
	require.NoError(t, err)
	require.True(t, eligible)
	for _, traversal := range []querystore.DocumentCatalogTraversal{querystore.DocumentCatalogTraversalNext, querystore.DocumentCatalogTraversalPrevious} {
		for _, boundary := range []*querystore.DocumentCatalogPosition{nil, {Path: "/a/file-100", NodeID: 1}, {Path: "/root-100", NodeID: 1}} {
			if boundary == nil && traversal == querystore.DocumentCatalogTraversalPrevious {
				continue
			}
			want, err := s.QueryDocumentCatalogPage(ctx, tx, query, boundary, traversal, append(querystore.DocumentCatalogArgs(root.ID, "/"), false))
			require.NoError(t, err)
			got, served, err := s.QueryBoundedTreePage(ctx, tx, query, root.ID, hasDirs, boundary, traversal)
			require.NoError(t, err)
			require.True(t, served)
			require.Equal(t, want, got)
		}
	}
}

func TestDocumentCatalogBoundedTreePage(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			checkDocumentCatalogBoundedTreePage(t, storetest.NewTestStoreWithDriver(t, driver.Driver))
		})
	}
}

func checkDocumentCatalogBoundedTreePage(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := t.Context()
	requireCatalogPageMatches(t, s, 50)
	run := storetest.MustIngestRun(t, s, "watch", "notes")
	_, err := s.IngestFileExact(ctx, run, s.RootID(), "B", storetest.FakeHash("a"), 5, "text/plain", "B", "")
	require.NoError(t, err)
	require.NoError(t, s.ReconcileWatchSourcePresence(ctx, "notes", store.WatchPresenceScan{ListedDirs: []string{""}}, time.Now()))
	for _, name := range []string{"é", strings.Repeat("界", 255)} {
		storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash("unicode"), 1, "text/plain")
	}
	for i := range 252 {
		name := fmt.Sprintf("root-%03d", i)
		storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash(name), 1, "text/plain")
	}
	for _, size := range []int{50, 127, 250} {
		requireCatalogPageMatches(t, s, size)
	}
	first, err := s.ListDocuments(ctx, querystore.DocumentCatalogQuery{PageSize: 1}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		query    querystore.DocumentCatalogQuery
		boundary *querystore.DocumentCatalogPosition
		path     string
	}{
		{"source present", querystore.DocumentCatalogQuery{PageSize: 1, SourcePresent: true}, nil, "/root-000"},
		{"cursor", querystore.DocumentCatalogQuery{PageSize: 1}, &first.LastPosition, "/root-000"},
		{"descending", querystore.DocumentCatalogQuery{PageSize: 1, Direction: querystore.DocumentCatalogDirectionDescending}, nil, "/" + strings.Repeat("界", 255)},
		{"size", querystore.DocumentCatalogQuery{PageSize: 1, Sort: querystore.DocumentCatalogSortSize}, nil, "/root-000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := s.ListDocuments(ctx, tc.query, tc.boundary, querystore.DocumentCatalogTraversalNext)
			require.NoError(t, err)
			require.Equal(t, []string{tc.path}, storetest.DocumentCatalogPaths(page.Items))
		})
	}
	long := storetest.MustFile(t, s, s.RootID(), strings.Repeat("界", 256), storetest.FakeHash("long-root"), 1, "text/plain")
	storetest.MustTrash(t, s, long.ID, long.Revision)
	requireCatalogPageMatches(t, s, 50)
	for _, name := range []string{"0-empty", "1-empty"} {
		storetest.MustDir(t, s, s.RootID(), name)
	}
	firstDir := storetest.MustDir(t, s, s.RootID(), "a")
	lastDir := storetest.MustDir(t, s, s.RootID(), "z")
	for i := range 255 {
		name := fmt.Sprintf("file-%03d", i)
		storetest.MustFile(t, s, firstDir.ID, name, storetest.FakeHash(name), 1, "text/plain")
	}
	storetest.MustFile(t, s, lastDir.ID, "last", storetest.FakeHash("last"), 1, "text/plain")
	storetest.MustFile(t, s, s.RootID(), "middle", storetest.FakeHash("middle"), 1, "text/plain")
	t.Run("combined candidate limit", func(t *testing.T) {
		dirs := []querystore.CatalogEntry{{ID: firstDir.ID, Path: "/a"}, {ID: lastDir.ID, Path: "/z"}}
		checkLimit := func(previous bool) {
			query, args := querystore.CatalogTreeCandidatesSQL(dirs, 2, nil, previous, s.PostgresSchema != "")
			rows, err := s.DB.QueryContext(ctx, query, args...)
			require.NoError(t, err)
			defer func() { require.NoError(t, rows.Close()) }()
			count := 0
			for rows.Next() {
				count++
			}
			require.NoError(t, rows.Err())
			require.Equal(t, 2, count)
		}
		checkLimit(false)
		checkLimit(true)
	})

	for _, size := range []int{50, 127, 250} {
		requireCatalogPageMatches(t, s, size)
	}
	query, err := querystore.NormalizeDocumentCatalogQuery(querystore.DocumentCatalogQuery{PageSize: 50})
	require.NoError(t, err)

	// An invalid file outside the page still makes the first request fail.
	long = storetest.MustFile(t, s, lastDir.ID, strings.Repeat("界", 256), storetest.FakeHash("long-tree"), 1, "text/plain")
	_, err = s.ListDocuments(ctx, query, nil, querystore.DocumentCatalogTraversalNext)
	require.ErrorIs(t, err, corestore.ErrInvalidDocumentQuery)
	storetest.MustTrash(t, s, long.ID, long.Revision)

	// Exhaust the directory budget and use the subtree query.
	for i := 4; i < querystore.MaxDocumentCatalogDirectories; i++ {
		storetest.MustDir(t, s, s.RootID(), fmt.Sprintf("extra-%03d", i))
	}
	storetest.MustDir(t, s, s.RootID(), "overflow")
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, err)
	_, _, eligible, err := querystore.DocumentCatalogRoot(ctx, tx, s.RootID(), s.PostgresSchema != "")
	require.NoError(t, err)
	require.False(t, eligible)
	require.NoError(t, tx.Rollback())
	for i := 4; i < querystore.MaxDocumentCatalogDirectories; i++ {
		_, _, err = s.TrashPath(ctx, fmt.Sprintf("/extra-%03d", i))
		require.NoError(t, err)
	}
	for _, path := range []string{"/0-empty", "/1-empty", "/overflow"} {
		_, _, err = s.TrashPath(ctx, path)
		require.NoError(t, err)
	}
	sub := storetest.MustDir(t, s, firstDir.ID, "0-sub")
	deep := storetest.MustDir(t, s, sub.ID, "deep")
	storetest.MustFile(t, s, deep.ID, "file", storetest.FakeHash("deep"), 1, "text/plain")
	requireCatalogPageMatches(t, s, 50)
}
