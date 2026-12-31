package querystore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/reporting"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/report"
	"go.kenn.io/kit/packstore"
)

func TestTermReportRenditionTextLimit(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	content := strings.Repeat("x", (16<<20)+1)
	digest := storetest.TestSHA256([]byte(content))
	require.NoError(t, s.RecordRenditionBlob(t.Context(), digest, int64(len(content)), corestore.BlobPhysical{
		Encoding: "raw", StoredBytes: int64(len(content)), Created: true, PackEligible: true,
	}))
	build.MarkdownChecksum = digest
	build.Artifacts[1].BlobHash = digest
	build.Artifacts[1].Checksum = digest
	build.Artifacts[1].Size = int64(len(content))
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment,
		"2026-08-22T10:01:00.000000000Z", storetest.TestSHA256([]byte("large-rendition-generation"))))
	budget := report.NewBudget(64 << 20)
	defer func() { _ = budget.Close() }()
	named := storetest.TermFrameRequest()
	named.Profile = "selected"
	_, err := s.MaterializeTermReportFrame(t.Context(), named,
		report.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}, budget, budget)
	require.ErrorIs(t, err, report.ErrReportLimit)

	frame, err := s.MaterializeTermReportFrame(t.Context(), storetest.TermFrameRequest(),
		report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.Empty(t, frame.Texts)
	require.Equal(t, "missing", frame.Members[0].Coverage.SearchState)

	other := storetest.CatalogProcessingProfile(t, true)
	small := storetest.LexicalSearchBuild(s, other, storetest.FakeHash("95"), "Synthetic report")
	require.NoError(t, s.StageRenditionBuild(t.Context(), small))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: small.ID, Profile: other, AttachedAt: "2026-08-22T10:02:00.000000000Z",
	}))
	frame, err = s.MaterializeTermReportFrame(t.Context(), storetest.TermFrameRequest(),
		report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.Len(t, frame.Texts, 1)
	require.Equal(t, small.ID, frame.Texts[0].BuildID)
}

func checkTermReportFrozenGenerationAndCurrentVersions(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	alpha, err := s.CreateFile(ctx, s.RootID(), "alpha.txt", storetest.FakeHash("report-alpha"), 10, "text/plain")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "beta.txt", storetest.FakeHash("report-beta"), 10, "text/plain")
	require.NoError(t, err)
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	frame, err := s.MaterializeTermReportFrame(ctx, storetest.TermFrameRequest(), report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.Equal(t, s.VaultID(), frame.VaultID)
	require.Equal(t, "native", frame.GenerationKind)
	require.Len(t, frame.Members, 2)
	require.Equal(t, []bool{true, false}, frame.Members[0].RawMatches)
	require.Equal(t, []bool{false, true}, frame.Members[1].RawMatches)
	for _, member := range frame.Members {
		require.NotEmpty(t, member.Identity.VersionID)
		require.Len(t, member.Identity.SHA256, 64)
		require.NotEmpty(t, member.Candidates, "addition evidence must be retained")
	}
	_, _, err = s.ReplaceContent(ctx, alpha.ID, alpha.Revision, storetest.FakeHash("report-alpha-replaced"), 11, "text/plain")
	require.NoError(t, err)
	require.Equal(t, []bool{true, false}, frame.Members[0].RawMatches, "frozen bits changed after a live replacement")
	fresh, err := s.MaterializeTermReportFrame(ctx, storetest.TermFrameRequest(), report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.NotEqual(t, frame.Members[0].Identity.VersionID, fresh.Members[0].Identity.VersionID)
}

func checkTermReportScopeAndEarliestAddition(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	first := createCollectionRun(t, s, "alpha.txt", "term-scope-alpha")
	_ = createCollectionRun(t, s, "beta.txt", "term-scope-beta")
	ctx := t.Context()
	request := storetest.TermFrameRequest()
	request.AllDocuments = false
	request.CollectionIDs = []string{first.ID()}
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	frame, err := s.MaterializeTermReportFrame(ctx, request, report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.Len(t, frame.Members, 1)
	require.Equal(t, []bool{true, false}, frame.Members[0].RawMatches)
	require.Len(t, frame.Members[0].CollectionWitnesses, 1)
	require.Equal(t, first.ID(), frame.Members[0].CollectionWitnesses[0].CollectionID)
	require.Len(t, frame.Members[0].CollectionWitnesses[0].MembershipSHA256, 64)
	download, err := s.BeginIngest(ctx, "url", "Synthetic URL")
	require.NoError(t, err)
	storetest.AddCollectionMembership(t, s, download, frame.Members[0].Identity.NodeID, "https://user:password@example.com/filing?signature=private#fragment", nil)
	request.CollectionIDs = []string{download.ID()}
	frame, err = s.MaterializeTermReportFrame(ctx, request, report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.Equal(t, "https://example.com/filing", frame.Members[0].CollectionWitnesses[0].OriginalPath)
	request.CollectionIDs = []string{"unknown"}
	_, err = s.MaterializeTermReportFrame(ctx, request, report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.Error(t, err)

	embedded, err := s.BeginIngest(ctx, "Embedded:agent", "Synthetic supplied evidence")
	require.NoError(t, err)
	_, err = s.IngestFileExact(ctx, embedded, s.RootID(), "supplied.txt",
		storetest.TestSHA256([]byte("synthetic supplied material")), 10, "text/plain", "supplied.txt", "")
	require.NoError(t, err)
	request.CollectionIDs = []string{embedded.ID()}
	_, err = s.MaterializeTermReportFrame(ctx, request, report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.ErrorIs(t, err, querystore.ErrUnknownReportCollection)
}

func checkTermReportNativeTextProducesFrozenContentDate(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	digest := sha256.Sum256([]byte("term-native"))
	hash := hex.EncodeToString(digest[:])
	_, err := s.CreateFile(ctx, s.RootID(), "alpha.txt", hash, 24, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "synthetic-native", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "Document dated 2024-05-06",
	}))
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	svc := &reporting.ReportService{Source: s, Budget: budget}
	frame, err := svc.Prepare(ctx, storetest.TermFrameRequest())
	require.NoError(t, err)
	require.Len(t, frame.Texts, 1)
	require.Nil(t, frame.Texts[0].Native.Text)
	require.Equal(t, report.StateComplete, frame.Members[0].Coverage.SearchState)
	require.Len(t, frame.Members[0].Candidates, 2)
	result, err := svc.Finalize(ctx, frame, nil)
	require.NoError(t, err)
	require.Equal(t, "2024-05-06", result.Frame.Members[0].Selection.Date)
	require.Equal(t, int64(1), result.Counts[0].Hits)
}

type verifiedTestStream struct {
	*bytes.Reader

	verified bool
}

func (r *verifiedTestStream) Close() error { return nil }

func (r *verifiedTestStream) Verified() bool { return r.verified }

func (r *verifiedTestStream) Verify() error {
	r.verified = true
	return nil
}

type termReportFixtureText map[string][]byte

func (texts termReportFixtureText) open(_ context.Context, hash string) (packstore.VerifiedReadCloser, int64, error) {
	text, found := texts[hash]
	if !found {
		text = storetest.CatalogBlobContents[hash]
	}
	return &verifiedTestStream{Reader: bytes.NewReader(text)}, int64(len(text)), nil
}

func checkTermReportAllReadings(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	text := "synthetic alpha. Document dated 2024-05-06."
	plainHash := storetest.TestSHA256([]byte(text))
	note, err := s.CreateFile(ctx, s.RootID(), "report.txt", plainHash, int64(len(text)), "text/plain")
	require.NoError(t, err)
	storetest.SeedCachedPlainText(t, s, plainHash, text)
	migration, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, migration.LexicalGenerationID)
	storetest.SeedRenditionCatalogArtifactBlobs(t, s)
	pdf, err := s.CreateFile(ctx, s.RootID(), "report.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	require.NoError(t, err)
	scan, err := s.CreateFile(ctx, s.RootID(), "scan.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	require.NoError(t, err)
	scanText := []byte("   ")
	scanHash := storetest.TestSHA256(scanText)
	scanSize := int64(len(scanText))
	require.NoError(t, s.RecordRenditionBlob(ctx, scanHash, scanSize, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: scanSize}))
	for i, version := range []string{pdf.CurrentVersionID, scan.CurrentVersionID, note.CurrentVersionID} {
		profile := storetest.CatalogProcessingProfileWith(t, false, func(p *document.ProcessingProfileV1) { p.Rendition.Name = []string{"pdf", "empty", "second"}[i] })
		text := []string{"synthetic markdown", string(scanText), "synthetic markdown"}[i]
		build := storetest.LexicalSearchBuild(s, profile, profile.Fingerprint, text)
		if version == scan.CurrentVersionID {
			build.MarkdownChecksum = scanHash
			build.Artifacts[1].BlobHash = scanHash
			build.Artifacts[1].Checksum = scanHash
			build.Artifacts[1].Size = scanSize
		}
		if version == note.CurrentVersionID {
			build.SourceSHA256 = note.BlobHash
		}
		require.NoError(t, s.StageRenditionBuild(ctx, build))
		require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
			ID: processingstore.RenditionAttachmentID(build.ID, version, profile.Fingerprint), VaultID: s.VaultID(),
			ContentVersionID: version, BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
		}))
	}
	email := storetest.NewEmailFixture(t, s, "report.eml")
	view, err := s.PublishEmailGeneration(ctx, email.Publication)
	require.NoError(t, err)
	publication, body := storetest.StageEmailBodyWithTextForTest(t, s, view)
	_, err = s.PublishEmailBody(ctx, publication)
	require.NoError(t, err)
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	svc := &reporting.ReportService{Source: s, Budget: budget, Text: reporting.CapturedReportTextReader{
		Open: termReportFixtureText{storetest.TestSHA256(body): body, scanHash: scanText}.open,
	}}
	request := storetest.TermFrameRequest()
	request.Terms[0].Expression = "synthetic"
	request.Terms[0].Dates = report.DateRange{Start: "1900-01-01", End: "2099-12-31"}
	frame, err := svc.Prepare(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "rendition", frame.GenerationKind)
	require.NotEmpty(t, frame.GenerationID)
	counts := map[string]int{}
	for _, binding := range frame.Texts {
		counts[binding.Document.VersionID]++
		if binding.Document.VersionID == note.CurrentVersionID {
			require.NotNil(t, binding.Native)
		}
	}
	require.Equal(t, map[string]int{note.CurrentVersionID: 1, pdf.CurrentVersionID: 1, view.Version.ID: 1}, counts)
	for _, member := range frame.Members {
		if member.Identity.VersionID == scan.CurrentVersionID {
			require.Equal(t, "missing", member.Coverage.SearchState)
			require.Equal(t, []bool{false, false}, member.RawMatches)
		} else {
			require.Equal(t, report.StateComplete, member.Coverage.SearchState)
			require.Equal(t, []bool{true, false}, member.RawMatches)
		}
	}
	result, err := svc.Finalize(ctx, frame, nil)
	require.NoError(t, err)
	require.Equal(t, int64(3), result.Counts[0].Hits)
	require.Zero(t, result.Counts[1].Hits)
	for _, member := range result.Frame.Members {
		if member.Identity.NodeID == note.ID {
			require.Equal(t, "2024-05-06", member.Selection.Date)
		}
	}
	packet, err := report.BuildBundle(ctx, budget, result)
	require.NoError(t, err)
	verification, err := report.VerifyBundle(ctx, budget, bytes.NewReader(packet), int64(len(packet)))
	require.NoError(t, err)
	require.True(t, verification.InternallyConsistent)
}

func TestTermReportPrepareReleasesNativeTextBudget(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	text := strings.Repeat("ordinary text ", 10000)
	hash := storetest.TestSHA256([]byte(text))
	_, err := s.CreateFile(t.Context(), s.RootID(), "alpha.txt", hash, int64(len(text)), "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "synthetic-native", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: text,
	}))
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	svc := reporting.ReportService{Source: s, Budget: budget}
	frame, err := svc.Prepare(t.Context(), storetest.TermFrameRequest())
	require.NoError(t, err)
	require.Len(t, frame.Texts, 1)
	require.Nil(t, frame.Texts[0].Native.Text)
	require.Less(t, budget.Used(), int64(len(text)), "discarded text must not consume the retained frame budget")
}

func checkTermReportMatchesSelectedProcessingProfile(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	selected := storetest.CatalogProcessingProfile(t, false)
	other := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.Rendition.Name = "other"
	})
	for i, profile := range []processingstore.ProcessingProfileRecord{selected, other} {
		text := []string{"alpha", "beta"}[i]
		build := storetest.LexicalSearchBuild(s, profile, storetest.TestSHA256([]byte(text)), text)
		require.NoError(t, s.StageRenditionBuild(t.Context(), build))
		require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
			ID: storetest.TestSHA256([]byte("attachment-" + text)), VaultID: s.VaultID(),
			ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
			AttachedAt: "2026-08-22T10:00:00.000000000Z",
		}))
	}
	request := storetest.TermFrameRequest()
	request.Terms = append(request.Terms, report.Term{Number: 3, Expression: "alpha AND NOT beta",
		Syntax: "advanced", Dates: request.Terms[0].Dates},
		report.Term{Number: 4, Expression: "alpha AND beta", Syntax: "advanced", Dates: request.Terms[0].Dates})
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	selection := report.CoverageSelection{Configuration: "configured", ProfileFingerprint: selected.Fingerprint}
	frame, err := s.MaterializeTermReportFrame(t.Context(), request, selection, budget, budget)
	require.NoError(t, err)
	// A file's own texts count together: each can hold only part of it.
	require.Equal(t, []bool{true, true, false, true}, frame.Members[0].RawMatches)

	request.Profile = "selected"
	frame, err = s.MaterializeTermReportFrame(t.Context(), request, selection, budget, budget)
	require.NoError(t, err)
	require.Equal(t, []bool{true, false, true, false}, frame.Members[0].RawMatches)
	require.Equal(t, selected.Fingerprint, frame.Texts[0].ProfileFingerprint)

	// The second file has the same bytes and also a sender's text. A saved
	// search that hides duplicates still counts only the first file.
	sent := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.Rendition.Name = "sent"
	})
	build := storetest.LexicalSearchBuild(s, sent, storetest.TestSHA256([]byte("sent")), "alpha")
	build.ProviderOperationID = "supplied-text-" + build.RenditionRequestFingerprint
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	for i, attachment := range []processingstore.RenditionAttachmentRecord{
		{BuildID: storetest.TestSHA256([]byte("alpha")), Profile: selected}, {BuildID: build.ID, Profile: sent},
	} {
		attachment.ID, attachment.VaultID = storetest.TestSHA256([]byte{byte(i)}), s.VaultID()
		attachment.ContentVersionID, attachment.AttachedAt = versions[1], "2026-08-22T11:00:00.000000000Z"
		require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
	}
	_, err = s.CreateSavedQuery(t.Context(), "first", "", "query",
		[]byte(`{"v":1,"text":"alpha","syntax":"advanced","mode":"lexical","filters":{"collapse_duplicates":true}}`))
	require.NoError(t, err)
	request.Profile, request.Terms = "", request.Terms[:1]
	request.Terms[0].Expression, request.Terms[0].Syntax = "saved:first", "advanced"
	frame, err = s.MaterializeTermReportFrame(t.Context(), request,
		report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.Len(t, frame.Members, 2)
	require.Equal(t, []bool{true}, frame.Members[0].RawMatches)
	require.Equal(t, []bool{false}, frame.Members[1].RawMatches)
}

func TestTermReportSharedChildJoinsExactVersionFamily(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	f := storetest.NewEmailFixture(t, s, "report-parent.eml")
	source, err := s.ContentVersionByID(t.Context(), f.Publication.ContentVersionID)
	require.NoError(t, err)
	selected, err := s.BeginIngest(t.Context(), "cli", "Synthetic selected email")
	require.NoError(t, err)
	parentNode, err := s.IngestFileExact(t.Context(), selected, s.RootID(), "selected-parent.eml",
		source.BlobHash, source.Size, "message/rfc822", "/synthetic/selected-parent.eml", "")
	require.NoError(t, err)
	f.Publication.ContentVersionID = parentNode.CurrentVersionID
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	first, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "report-family-first"))
	require.NoError(t, err)
	require.Len(t, first.Relations, 1)
	child := first.Relations[0].Child
	require.NotNil(t, child)
	childNode, err := s.NodeByID(t.Context(), child.NodeID)
	require.NoError(t, err)
	other, err := s.CreateFile(t.Context(), s.RootID(), "other-parent.eml", view.Version.BlobHash,
		view.Version.Size, "message/rfc822")
	require.NoError(t, err)
	publication := f.Publication
	publication.ContentVersionID = other.CurrentVersionID
	otherView, err := s.PublishEmailGeneration(t.Context(), publication)
	require.NoError(t, err)
	request := storetest.AttachmentRequest(t, s, otherView, "report-family-shared")
	request.Reuse = []document.EmailDocumentReuse{{PartPath: "1.2", Child: *child, Revision: childNode.Revision}}
	_, err = s.PublishEmailDocuments(t.Context(), request)
	require.NoError(t, err)
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	frame, err := s.MaterializeTermReportFrame(t.Context(), storetest.TermFrameRequest(),
		report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.Len(t, frame.Relations, 2)
	families := make(map[int64]string)
	for _, member := range frame.Members {
		families[member.Identity.NodeID] = member.FamilyID
	}
	require.NotEmpty(t, families[child.NodeID])
	require.Equal(t, families[view.Version.NodeID], families[child.NodeID])
	require.Equal(t, families[other.ID], families[child.NodeID])

	t.Run("selected parents through unselected child", func(t *testing.T) {
		request := storetest.TermFrameRequest()
		request.AllDocuments = false
		request.Terms = request.Terms[:1]
		request.Terms[0].Expression = "parent"
		request.SelectedDocuments = &report.SelectedDocuments{Documents: []report.Identity{
			{NodeID: parentNode.ID, VersionID: parentNode.CurrentVersionID, SHA256: parentNode.BlobHash},
			{NodeID: other.ID, VersionID: other.CurrentVersionID, SHA256: other.BlobHash},
		}}
		svc := reporting.ReportService{Source: s, Budget: budget}
		selectedFrame, err := svc.Prepare(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, selectedFrame.Members, 2)
		require.Len(t, selectedFrame.Relations, 2)
		require.Equal(t, selectedFrame.Members[0].FamilyID, selectedFrame.Members[1].FamilyID)
		for _, m := range selectedFrame.Members {
			require.NotEqual(t, child.NodeID, m.Identity.NodeID)
		}
		for _, text := range selectedFrame.Texts {
			require.NotEqual(t, child.NodeID, text.Document.NodeID)
		}
		for _, field := range selectedFrame.RawDateFields {
			require.NotEqual(t, child.NodeID, field.Document.NodeID)
		}
		result, err := svc.Finalize(t.Context(), selectedFrame, nil)
		require.NoError(t, err)
		require.Equal(t, int64(2), result.Counts[0].Hits)
		require.Equal(t, int64(2), result.Counts[0].HitsPlusFamily)
		packet, err := report.BuildBundle(t.Context(), budget, result)
		require.NoError(t, err)
		_, err = report.VerifyBundle(t.Context(), budget, bytes.NewReader(packet), int64(len(packet)))
		require.NoError(t, err)
	})

	unrelated := createCollectionRun(t, s, "alpha.txt", "ab")
	for _, tc := range []struct {
		name, collectionID, familyID string
		relations, warnings          int
	}{
		{name: "unrelated collection", collectionID: unrelated.ID()},
		{name: "selected parent", collectionID: selected.ID(),
			familyID: families[parentNode.ID], relations: 2, warnings: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := storetest.TermFrameRequest()
			request.AllDocuments, request.CollectionIDs = false, []string{tc.collectionID}
			svc := reporting.ReportService{Source: s, Budget: budget}
			frame, err := svc.Prepare(t.Context(), request)
			require.NoError(t, err)
			require.Len(t, frame.Members, 1)
			require.Equal(t, tc.familyID, frame.Members[0].FamilyID)
			require.Len(t, frame.Relations, tc.relations)
			require.Len(t, frame.Coverage.Warnings, tc.warnings)
			result, err := svc.Finalize(t.Context(), frame, nil)
			require.NoError(t, err)
			packet, err := report.BuildBundle(t.Context(), budget, result)
			require.NoError(t, err)
			_, err = report.VerifyBundle(t.Context(), budget, bytes.NewReader(packet), int64(len(packet)))
			require.NoError(t, err)
		})
	}
}

func TestTermReportFamilyStaysWithinCollectionAndCurrentVersions(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	f := storetest.NewEmailFixture(t, s, "source.eml")
	source, err := s.ContentVersionByID(t.Context(), f.Publication.ContentVersionID)
	require.NoError(t, err)
	run, err := s.BeginIngest(t.Context(), "cli", "Synthetic email collection")
	require.NoError(t, err)
	parent, err := s.IngestFileExact(t.Context(), run, s.RootID(), "alpha.eml", source.BlobHash,
		source.Size, "message/rfc822", "alpha.eml", "")
	require.NoError(t, err)
	f.Publication.ContentVersionID = parent.CurrentVersionID
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "scoped-family"))
	require.NoError(t, err)
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	request := storetest.TermFrameRequest()
	request.AllDocuments, request.CollectionIDs = false, []string{run.ID()}
	svc := reporting.ReportService{Source: s, Budget: budget}
	frame, err := svc.Prepare(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, frame.Members, 1)
	require.Len(t, frame.Relations, 1)
	result, err := svc.Finalize(t.Context(), frame, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.Counts[0].HitsPlusFamily)
	child, err := s.NodeByID(t.Context(), receipt.Relations[0].Child.NodeID)
	require.NoError(t, err)
	_, _, err = s.ReplaceContent(t.Context(), child.ID, child.Revision, storetest.FakeHash("replaced-child"), 3, "text/plain")
	require.NoError(t, err)
	fresh, err := svc.Prepare(t.Context(), request)
	require.NoError(t, err)
	require.Empty(t, fresh.Relations)
	require.Equal(t, "incomplete", fresh.Members[0].Coverage.FamilyState)
	result, err = svc.Finalize(t.Context(), fresh, nil)
	require.NoError(t, err)
	_, err = report.BuildBundle(t.Context(), budget, result)
	require.NoError(t, err)
}

func TestTermReportPartialFamilyWithoutPublishedAttachments(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	f := storetest.NewEmailSourceFixture(t, s, "partial.eml",
		"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain; charset=utf-8\n\nbody")
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "partial-family"))
	require.NoError(t, err)
	require.Equal(t, "partial", receipt.InventoryState)
	require.Empty(t, receipt.Relations)
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	svc := reporting.ReportService{Source: s, Budget: budget}
	frame, err := svc.Prepare(t.Context(), storetest.TermFrameRequest())
	require.NoError(t, err)
	require.Equal(t, "incomplete", frame.Members[0].Coverage.FamilyState)
	result, err := svc.Finalize(t.Context(), frame, nil)
	require.NoError(t, err)
	_, err = report.BuildBundle(t.Context(), budget, result)
	require.NoError(t, err)
}

func TestTermReportRetainsRejectedRawMetadataWithoutEventHead(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	source := sha256.Sum256([]byte("raw-date-source"))
	hash := hex.EncodeToString(source[:])
	_, err := s.CreateFile(ctx, s.RootID(), "message.eml", hash, 15, "message/rfc822")
	require.NoError(t, err)
	raw := "not an RFC 5322 date"
	metadata := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{{
			Key: "email.sent.raw", Namespace: "email", SourceField: "Date",
			Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: &raw},
		}}}
	encoded, _, err := document.MarshalSourceMetadataV1(metadata)
	require.NoError(t, err)
	extractor := sha256.Sum256([]byte("synthetic extractor"))
	_, err = s.PublishSourceMetadata(ctx, hash, hex.EncodeToString(extractor[:]), encoded)
	require.NoError(t, err)
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	frame, err := s.MaterializeTermReportFrame(ctx, storetest.TermFrameRequest(),
		report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.Len(t, frame.RawDateFields, 1)
	require.Equal(t, raw, frame.RawDateFields[0].Raw)
	require.Equal(t, "email.sent.raw", frame.RawDateFields[0].Key)
}

func TestTermReportLabelsLegacyMissingAdditionAsRecordedFallback(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node, err := s.CreateFile(ctx, s.RootID(), "legacy.txt", storetest.FakeHash("legacy-date"), 1, "text/plain")
	require.NoError(t, err)
	var earliest string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT recorded_at FROM content_versions WHERE version_id=?`,
		node.CurrentVersionID).Scan(&earliest))
	_, err = s.DB.ExecContext(ctx, `UPDATE nodes SET created_at='' WHERE id=?`, node.ID)
	require.NoError(t, err)
	_, _, err = s.ReplaceContent(ctx, node.ID, node.Revision, storetest.FakeHash("legacy-date-new"), 2, "text/plain")
	require.NoError(t, err)
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	frame, err := s.MaterializeTermReportFrame(ctx, storetest.TermFrameRequest(),
		report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	require.NoError(t, err)
	require.Len(t, frame.Members, 1)
	require.Equal(t, "vault_observation", frame.Members[0].Candidates[0].SourceClass)
	require.Equal(t, "vault_recorded", frame.Members[0].Candidates[0].Role)
	require.Equal(t, earliest, frame.Members[0].Candidates[0].Raw)
}

func TestTermReportCapturesExactRenditionBinding(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	generationID := storetest.TestSHA256([]byte("term-report-rendition-generation"))
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment,
		"2026-08-22T10:01:00.000000000Z", generationID))
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	frame, err := s.MaterializeTermReportFrame(t.Context(), storetest.TermFrameRequest(),
		report.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}, budget, budget)
	require.NoError(t, err)
	require.Equal(t, generationID, frame.GenerationID)
	require.Len(t, frame.Texts, 1)
	binding := frame.Texts[0]
	require.Equal(t, "rendition", binding.Kind)
	require.Equal(t, versions[0], binding.Document.VersionID)
	require.Equal(t, profile.Fingerprint, binding.ProfileFingerprint)
	require.Equal(t, generationID, binding.GenerationID)
	require.Equal(t, attachment.ID, binding.AttachmentID)
	require.Equal(t, build.ID, binding.BuildID)
	require.Equal(t, build.Artifacts[1].ID, binding.ArtifactID)
	require.Equal(t, storetest.CatalogMarkdownBlobHash, binding.ArtifactSHA256)
	require.Equal(t, int64(len(storetest.CatalogBlobContents[storetest.CatalogMarkdownBlobHash])), binding.Size)
	require.Equal(t, report.StateComplete, frame.Members[0].Coverage.SearchState)
}

func checkTermReportSelectedAdmission(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	alpha, err := s.CreateFile(ctx, s.RootID(), "alpha.txt", storetest.TestSHA256([]byte("selected-alpha")), 10, "text/plain")
	require.NoError(t, err)
	beta, err := s.CreateFile(ctx, s.RootID(), "beta.txt", storetest.TestSHA256([]byte("selected-beta")), 10, "text/plain")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "unselected-alpha.txt", storetest.TestSHA256([]byte("unselected-alpha")), 10, "text/plain")
	require.NoError(t, err)
	first := report.Identity{NodeID: alpha.ID, VersionID: alpha.CurrentVersionID, SHA256: alpha.BlobHash}
	second := report.Identity{NodeID: beta.ID, VersionID: beta.CurrentVersionID, SHA256: beta.BlobHash}
	request := storetest.TermFrameRequest()
	request.AllDocuments = false
	request.SelectedDocuments = &report.SelectedDocuments{Documents: []report.Identity{second, first}}
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	capture := func(r report.Request) (report.Frame, error) {
		return s.MaterializeTermReportFrame(ctx, r, report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
	}
	frame, err := capture(request)
	require.NoError(t, err)
	require.Len(t, frame.Members, 2)
	require.Equal(t, first, frame.Members[0].Identity)
	require.Equal(t, second, frame.Members[1].Identity)
	require.Equal(t, []bool{true, false}, frame.Members[0].RawMatches)
	// Renaming and moving changes metadata, but not the selected content identity.
	folder, err := s.Mkdir(ctx, s.RootID(), "archive")
	require.NoError(t, err)
	alpha, _, err = s.Move(ctx, alpha.ID, folder.ID, "renamed.txt", alpha.Revision)
	require.NoError(t, err)
	renamed, err := capture(request)
	require.NoError(t, err)
	require.Equal(t, first, renamed.Members[0].Identity)
	for _, tc := range []struct {
		name     string
		identity report.Identity
		want     error
	}{
		{"missing", report.Identity{NodeID: 99999, VersionID: first.VersionID, SHA256: first.SHA256}, querystore.ErrReportSelectionChanged},
		{"noncurrent", report.Identity{NodeID: first.NodeID, VersionID: second.VersionID, SHA256: first.SHA256}, querystore.ErrReportSelectionChanged},
		{"wrong hash", report.Identity{NodeID: first.NodeID, VersionID: first.VersionID, SHA256: second.SHA256}, report.ErrInvalidSelection},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := request
			bad.SelectedDocuments = &report.SelectedDocuments{Documents: []report.Identity{tc.identity, second}}
			_, err := capture(bad)
			require.ErrorIs(t, err, tc.want)
		})
	}
	_, _, err = s.ReplaceContent(ctx, alpha.ID, alpha.Revision, alpha.BlobHash, alpha.Size, "text/plain")
	require.NoError(t, err)
	_, err = capture(request)
	require.ErrorIs(t, err, querystore.ErrReportSelectionChanged)
	require.Equal(t, []bool{true, false}, frame.Members[0].RawMatches)
	request.SelectedDocuments = &report.SelectedDocuments{Documents: []report.Identity{second}}
	_, _, err = s.Trash(ctx, beta.ID, beta.Revision)
	require.NoError(t, err)
	_, err = capture(request)
	require.ErrorIs(t, err, querystore.ErrReportSelectionChanged)
}

func checkRefreshTermReportSelection(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	a, err := s.CreateFile(ctx, s.RootID(), "changed.txt", storetest.TestSHA256([]byte("old")), 3, "text/plain")
	require.NoError(t, err)
	b, err := s.CreateFile(ctx, s.RootID(), "trash.txt", storetest.TestSHA256([]byte("trash")), 5, "text/plain")
	require.NoError(t, err)
	c, err := s.CreateFile(ctx, s.RootID(), "current.txt", storetest.TestSHA256([]byte("current")), 7, "text/plain")
	require.NoError(t, err)
	identity := func(n corestore.Node) report.Identity {
		return report.Identity{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash}
	}
	old, trash, current := identity(a), identity(b), identity(c)
	updated, _, err := s.ReplaceContent(ctx, a.ID, a.Revision, storetest.TestSHA256([]byte("new")), 3, "text/plain")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, b.ID, b.Revision)
	require.NoError(t, err)
	missing := old
	missing.NodeID = 99999
	got, err := s.RefreshTermReportSelection(ctx, []report.Identity{missing, current, trash, old})
	require.NoError(t, err)
	require.Len(t, got, 4)
	require.Equal(t, "changed", got[0].Status)
	require.Equal(t, identity(updated), *got[0].Current)
	require.Equal(t, "/changed.txt", got[0].Path)
	require.NotEmpty(t, got[0].SelectedRecorded)
	require.NotEmpty(t, got[0].Modified)
	require.Equal(t, "trashed", got[1].Status)
	require.Nil(t, got[1].Current)
	require.Equal(t, "current", got[2].Status)
	require.Equal(t, "missing", got[3].Status)
	_, err = s.RefreshTermReportSelection(ctx, []report.Identity{old, old})
	require.ErrorIs(t, err, report.ErrInvalidSelection)
}
