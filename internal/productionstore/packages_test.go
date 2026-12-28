package productionstore_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestSnapshotMemberHashUsesNumericNodeOrderAndDistinctMembership(t *testing.T) {
	t.Parallel()
	const first = "00000000-0000-4000-8000-000000000001"
	const second = "00000000-0000-4000-8000-000000000002"
	members := []querystore.CollectionSnapshotMember{
		{NodeID: 10, ContentVersionID: first},
		{NodeID: 2, ContentVersionID: first},
		{NodeID: 2, ContentVersionID: first},
	}
	want := sha256.Sum256([]byte("2:" + first + "\n10:" + first + "\n"))
	got, err := productionstore.CollectionSnapshotMemberHash(members)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(want[:]), got)

	members[2].ContentVersionID = second
	_, err = productionstore.CollectionSnapshotMemberHash(members)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func checkSealCollectionSnapshotFreezesExactVersion(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	body := []byte("Synthetic document A")
	hash := sha256.Sum256(body)
	encodedHash := hex.EncodeToString(hash[:])
	node := storetest.MustFile(t, s, s.RootID(), "a.txt", encodedHash, int64(len(body)), "text/plain")
	version := storetest.MustVersion(t, s, node.CurrentVersionID)
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	occurrence := strings.Repeat("a", 32)
	request := productionstore.SnapshotSealRequest{SnapshotID: id, Members: []querystore.CollectionSnapshotMember{{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID,
		ContentVersionID: version.ID, BlobSHA256: version.BlobHash, Size: version.Size,
		FamilyID: occurrence, FamilyOrder: 1, DocumentKind: "other",
		DisplayName: node.Name, FrozenFieldsJSON: "{}",
		Representations: []querystore.CollectionSnapshotRepresentation{{
			OccurrenceID: occurrence, Role: "native", Status: "available",
			TextAuthority: "none", ContentVersionID: version.ID,
			BlobSHA256: version.BlobHash, Size: version.Size, MediaType: "text/plain",
		}},
	}}}
	sealed, err := s.SealCollectionSnapshot(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 1, sealed.MemberCount)
	require.True(t, canonical.IsSHA256Hex(sealed.MemberHash))
	require.True(t, canonical.IsSHA256Hex(sealed.ManifestSHA256))
	require.True(t, canonical.IsSHA256Hex(sealed.Checksum))
	require.NotEqual(t, sealed.ManifestSHA256, sealed.Checksum)
	read, err := s.CollectionSnapshot(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, sealed, read)
	members, err := s.SnapshotMembers(t.Context(), id, 0, 100)
	require.NoError(t, err)
	require.Equal(t, request.Members, members)

	if s.PostgresSchema == "" {
		_, err = s.DB.ExecContext(t.Context(), `UPDATE collection_snapshot_members SET size=99 WHERE snapshot_id=$1`, id)
		require.ErrorContains(t, err, "collection snapshot members are immutable")
	}
	again, err := s.SealCollectionSnapshot(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, sealed, again)

	invalidID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	request.SnapshotID = invalidID
	request.Members[0].Representations[0].BlobSHA256 = storetest.FakeHash("d1")
	_, err = s.SealCollectionSnapshot(t.Context(), request)
	require.ErrorIs(t, err, querystore.ErrPackageConflict, "a role cannot claim unknown bytes")
	request.Members[0].Representations[0].BlobSHA256 = version.BlobHash
	request.Members[0].ParentOccurrenceID = occurrence
	_, err = s.SealCollectionSnapshot(t.Context(), request)
	require.ErrorIs(t, err, querystore.ErrPackageConflict, "a family cannot contain itself")
	request.Members[0].ParentOccurrenceID = ""

	request.Members[0].Size++
	_, err = s.SealCollectionSnapshot(t.Context(), request)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func checkSnapshotSourceCollectionsFreezeMembership(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	body := []byte("Synthetic collection document")
	hash := sha256.Sum256(body)
	node := storetest.MustFile(t, s, s.RootID(), "source.txt", hex.EncodeToString(hash[:]), int64(len(body)), "text/plain")
	first, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	second, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	for _, collectionID := range []string{first, second} {
		storetest.MustExec(t, s.DB, `INSERT INTO ingests(id,started_at,source_kind,source_desc) VALUES($1,$2,$3,$4)`,
			collectionID, corestore.NowRFC3339(), "file", "Synthetic collection")
		provenanceID, idErr := corestore.NewUUIDv4()
		require.NoError(t, idErr)
		storetest.MustExec(t, s.DB, `INSERT INTO provenance(identity,node_id,ingest_id,original_path) VALUES($1,$2,$3,$4)`,
			provenanceID, node.ID, collectionID, "source.txt")
	}
	snapshotID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	occurrence := strings.Repeat("b", 32)
	member := querystore.CollectionSnapshotMember{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID,
		ContentVersionID: node.CurrentVersionID, BlobSHA256: hex.EncodeToString(hash[:]),
		Size: int64(len(body)), FamilyID: occurrence, FamilyOrder: 1,
		DisplayName: node.Name, FrozenFieldsJSON: "{}", DocumentKind: "other",
		SourceCollectionIDs: []string{first, second},
	}
	request := productionstore.SnapshotSealRequest{SnapshotID: snapshotID, SourceCollectionIDs: []string{second, first, second}, Members: []querystore.CollectionSnapshotMember{member}}
	sealed, err := s.SealCollectionSnapshot(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, sealed.SourceCollectionIDs, 2)
	wantCollections := []string{first, second}
	slices.Sort(wantCollections)
	require.Equal(t, wantCollections, sealed.SourceCollectionIDs)
	duplicateID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	duplicate := member
	duplicate.Ordinal = 2
	duplicate.OccurrenceID = strings.Repeat("d", 32)
	duplicate.FamilyID = duplicate.OccurrenceID
	request.SnapshotID = duplicateID
	request.Members = []querystore.CollectionSnapshotMember{member, duplicate}
	_, err = s.SealCollectionSnapshot(t.Context(), request)
	require.ErrorIs(t, err, querystore.ErrPackageConflict, "overlapping collections must not duplicate one node/version")
	request.Members = []querystore.CollectionSnapshotMember{member}

	unknown, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	newID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	request.SnapshotID = newID
	request.SourceCollectionIDs = []string{unknown}
	_, err = s.SealCollectionSnapshot(t.Context(), request)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)

	replacement := []byte("Replaced")
	replacementHash := sha256.Sum256(replacement)
	storetest.MustReplace(t, s, node.ID, node.Revision, hex.EncodeToString(replacementHash[:]), int64(len(replacement)), "text/plain")
	request.SourceCollectionIDs = []string{first}
	_, err = s.SealCollectionSnapshot(t.Context(), request)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	read, err := s.CollectionSnapshot(t.Context(), snapshotID)
	require.NoError(t, err)
	require.Equal(t, sealed, read)
}

func checkSnapshotValidationReportsFirstFailureInMemberOrder(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	members := make([]querystore.CollectionSnapshotMember, 4)
	for i := range members {
		node := storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("member-%d.pdf", i), storetest.FakeHash(fmt.Sprintf("a%d", i)), int64(100+i), "application/pdf")
		occurrence := fmt.Sprintf("%032x", i+1)
		native := querystore.CollectionSnapshotRepresentation{OccurrenceID: occurrence, Role: "native", Status: productionstore.RoleAvailable, TextAuthority: "none",
			ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, Size: node.Size,
			MediaType: "application/pdf", VerifiedPageCount: 2}
		image := native
		image.Role, image.ContentVersionID, image.VerifiedPageCount = "page_image", "", 0
		missing := querystore.CollectionSnapshotRepresentation{OccurrenceID: occurrence, Role: "text", Status: "missing", TextAuthority: "none"}
		members[i] = querystore.CollectionSnapshotMember{Ordinal: i + 1, OccurrenceID: occurrence, NodeID: node.ID,
			FamilyID: occurrence, DisplayName: node.Name, FrozenFieldsJSON: "{}", DocumentKind: "pdf",
			ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, Size: node.Size,
			SourcePageCount: 2, SelectedPDFSHA256: node.BlobHash,
			Representations: []querystore.CollectionSnapshotRepresentation{image, missing, native}}
	}
	other := storetest.MustFile(t, s, s.RootID(), "other.pdf", storetest.FakeHash("b1"), 100, "application/pdf")
	validate := func(members []querystore.CollectionSnapshotMember) (int, error) {
		q := &storetest.MembershipCountingQuerier{MetadataQuerier: s.DB}
		err := productionstore.ValidateSnapshotMembersTx(t.Context(), q, productionstore.SnapshotSealRequest{Members: members}, s.PostgresSchema != "")
		return q.Queries, err
	}
	one, err := validate(members[:1])
	require.NoError(t, err)
	all, err := validate(members)
	require.NoError(t, err)
	require.Equal(t, one, all, "the number of queries does not grow with the batch")

	const unknownVersion = "00000000-0000-4000-8000-000000000001"
	badVersion := func(m *querystore.CollectionSnapshotMember) { m.ContentVersionID = unknownVersion }
	badImage := func(m *querystore.CollectionSnapshotMember) { m.Representations[0].Size++ }
	malformedImage := func(m *querystore.CollectionSnapshotMember) { m.Representations[0].ContentVersionID = "bad\x00id" }
	// Without a verified PDF representation, a member needs a page document.
	noPages := func(m *querystore.CollectionSnapshotMember) { m.Representations[2].VerifiedPageCount++ }
	type changes map[int][]func(*querystore.CollectionSnapshotMember)
	for name, test := range map[string]struct {
		changes changes
		want    error
	}{
		"unknown version":        {changes{3: {badVersion}}, querystore.ErrPackageConflict},
		"another node's version": {changes{1: {func(m *querystore.CollectionSnapshotMember) { m.NodeID = other.ID }}}, querystore.ErrPackageConflict},
		"wrong hash":             {changes{1: {func(m *querystore.CollectionSnapshotMember) { m.BlobSHA256 = members[0].BlobSHA256 }}}, querystore.ErrPackageConflict},
		"wrong size":             {changes{1: {func(m *querystore.CollectionSnapshotMember) { m.Size++ }}}, querystore.ErrPackageConflict},
		"unknown representation blob": {changes{1: {func(m *querystore.CollectionSnapshotMember) {
			m.Representations[0].BlobSHA256 = storetest.FakeHash("ff")
		}}}, querystore.ErrPackageConflict},
		"wrong representation size":      {changes{3: {badImage}}, querystore.ErrPackageConflict},
		"unknown representation version": {changes{1: {func(m *querystore.CollectionSnapshotMember) { m.Representations[0].ContentVersionID = unknownVersion }}}, querystore.ErrPackageConflict},
		"malformed representation":       {changes{1: {malformedImage}, 2: {noPages}}, querystore.ErrPackageConflict},
		"pages before malformed":         {changes{1: {noPages, malformedImage}}, corestore.ErrNotFound},
		"earlier pages before malformed": {changes{1: {noPages}, 2: {malformedImage}}, corestore.ErrNotFound},
		"no page document":               {changes{1: {noPages}}, corestore.ErrNotFound},
		"version before pages":           {changes{1: {badVersion, noPages}}, querystore.ErrPackageConflict},
		"pages before representations":   {changes{1: {noPages, badImage}}, corestore.ErrNotFound},
		"earlier member's pages":         {changes{1: {noPages}, 2: {badVersion}, 3: {badImage}}, corestore.ErrNotFound},
		"earlier member's version":       {changes{1: {badVersion}, 2: {noPages}}, querystore.ErrPackageConflict},
		"earlier member's image":         {changes{1: {badImage}, 2: {noPages}}, querystore.ErrPackageConflict},
	} {
		changed := slices.Clone(members)
		for i, edits := range test.changes {
			changed[i].Representations = slices.Clone(changed[i].Representations)
			for _, edit := range edits {
				edit(&changed[i])
			}
		}
		id, err := corestore.NewUUIDv4()
		require.NoError(t, err)
		_, err = s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: changed})
		require.ErrorIs(t, err, test.want, name)
	}
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: members})
	require.NoError(t, err)
}

func checkSnapshotSelectedPagesUseVerifiedFullPDF(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	node := storetest.MustFile(t, s, s.RootID(), "eight.pdf", storetest.FakeHash("a1"), 123, "application/pdf")
	source := document.PageSource{VersionID: node.CurrentVersionID, SHA256: node.BlobHash, Size: 123}
	pages := []int{1, 2, 3, 4, 5, 6, 7, 8}
	operationID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.QueuePageJob(t.Context(), operationID, processingstore.PageJobRequest{
		Source: source, NodeID: node.ID, Revision: node.Revision, Pages: pages,
		DPI: 144, RuntimeFingerprint: storetest.FakeHash("b1"),
	})
	require.NoError(t, err)
	claim, err := s.ClaimPageJob(t.Context())
	require.NoError(t, err)
	frames := make([]document.PageFrameV1, 0, 8)
	for _, page := range pages {
		frame, frameErr := document.NewPDFPageFrame(source, page, [4]float64{0, 0, 72, 144}, [4]float64{0, 0, 72, 144}, 0)
		require.NoError(t, frameErr)
		frames = append(frames, frame)
	}
	require.NoError(t, s.PublishPageFrames(t.Context(), claim, frames))
	occurrence := strings.Repeat("c", 32)
	member := querystore.CollectionSnapshotMember{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID,
		ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, Size: 123,
		FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name,
		FrozenFieldsJSON: "{}", DocumentKind: "other",
		SourcePageCount: 8, SelectedPDFSHA256: node.BlobHash,
		SelectedSourcePages: []int{3, 6},
		Representations: []querystore.CollectionSnapshotRepresentation{{
			OccurrenceID: occurrence, Role: "pdf", Status: "available", TextAuthority: "none",
			ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash,
			Size: 123, MediaType: "application/pdf", VerifiedPageCount: 8,
		}},
	}
	seal := func(m querystore.CollectionSnapshotMember) (productionstore.CollectionSnapshot, error) {
		t.Helper()
		id, idErr := corestore.NewUUIDv4()
		require.NoError(t, idErr)
		return s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: []querystore.CollectionSnapshotMember{m}})
	}
	selected, err := seal(member)
	require.NoError(t, err)
	require.Equal(t, 2, selected.PageCount)
	stored, err := s.SnapshotMembers(t.Context(), selected.SnapshotID, 0, 100)
	require.NoError(t, err)
	require.Equal(t, []int{3, 6}, stored[0].SelectedSourcePages)
	require.Equal(t, 8, stored[0].SourcePageCount)

	all := member
	all.SelectedSourcePages = nil
	allSnapshot, err := seal(all)
	require.NoError(t, err)
	require.Equal(t, 8, allSnapshot.PageCount)
	require.NotEqual(t, selected.ManifestSHA256, allSnapshot.ManifestSHA256)
	stored, err = s.SnapshotMembers(t.Context(), allSnapshot.SnapshotID, 0, 100)
	require.NoError(t, err)
	require.Equal(t, pages, stored[0].SelectedSourcePages)

	for name, change := range map[string]func(*querystore.CollectionSnapshotMember){
		"explicit empty": func(m *querystore.CollectionSnapshotMember) { m.SelectedSourcePages = []int{} },
		"duplicate":      func(m *querystore.CollectionSnapshotMember) { m.SelectedSourcePages = []int{3, 3} },
		"zero":           func(m *querystore.CollectionSnapshotMember) { m.SelectedSourcePages = []int{0} },
		"past end":       func(m *querystore.CollectionSnapshotMember) { m.SelectedSourcePages = []int{9} },
		"wrong count":    func(m *querystore.CollectionSnapshotMember) { m.SourcePageCount = 9 },
		"wrong PDF":      func(m *querystore.CollectionSnapshotMember) { m.SelectedPDFSHA256 = storetest.FakeHash("c1") },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := member
			change(&invalid)
			_, err := seal(invalid)
			require.ErrorIs(t, err, querystore.ErrPackageConflict)
		})
	}
}
