package store

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/report"
)

func cacheFixture(now time.Time, reads *int) *ReportService {
	member := testMember()
	member.Identity.VersionID = "20000000-0000-4000-8000-000000000001"
	member.Candidates = []report.DateCandidate{{
		ID: "date", Document: member.Identity, Role: "imported", SourceClass: "vault_addition",
		Value: "2024-05-06", Precision: "date",
		Locator: report.Locator{EvidenceSHA256: strings.Repeat("b", 64)},
	}}
	return &ReportService{Source: frameSourceFunc(func(_ context.Context, request report.Request,
		selection report.CoverageSelection, _, _ report.Budget) (report.Frame, error) {
		*reads++
		return report.Frame{VaultID: "synthetic-vault", GenerationKind: "native", ObservedAt: now,
			Request: request, CoverageSelection: selection, Members: []report.Member{member}}, nil
	})}
}

// Screenshot builds show a fixed observation time that can lie far in the
// past. A report's lifetime still counts from when the cache built it, and a
// revision keeps the original expiry.
func TestCacheLifetimeCountsFromBuildTime(t *testing.T) {
	t.Parallel()
	observed := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	clock := observed.Add(2 * time.Hour)
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	cache := NewReportCache(func() time.Time { return clock }, budget)
	defer cache.InvalidateAll()
	reads := 0
	service := cacheFixture(observed, &reads)
	summary, err := cache.Create(context.Background(), "owner", service, testRequest())
	if err != nil {
		t.Fatal(err)
	}
	if !summary.ObservedAt.Equal(observed) || !summary.ExpiresAt.Equal(clock.Add(30*time.Minute)) {
		t.Fatalf("observed=%v expires=%v, want observed %v and expiry 30 minutes after %v",
			summary.ObservedAt, summary.ExpiresAt, observed, clock)
	}
	clock = clock.Add(10 * time.Minute)
	revision, err := cache.Revise(context.Background(), "owner", summary.ID, service, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !revision.ExpiresAt.Equal(summary.ExpiresAt) {
		t.Fatalf("revision expires %v, want the original %v", revision.ExpiresAt, summary.ExpiresAt)
	}
}

func TestCacheReleasesCalculationBudget(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	cache := NewReportCache(func() time.Time { return now }, budget)
	defer cache.InvalidateAll()
	reads := 0
	service := cacheFixture(now, &reads)
	summary, err := cache.Create(context.Background(), "owner", service, testRequest())
	if err != nil {
		t.Fatal(err)
	}
	retained := summary.CSVBytes + summary.BundleBytes
	if used := budget.Used(); used != retained {
		t.Fatalf("completed export retains %d bytes; artifacts need %d", used, retained)
	}
	revision, err := cache.Revise(context.Background(), "owner", summary.ID, service, nil)
	if err != nil {
		t.Fatal(err)
	}
	retained += revision.CSVBytes + revision.BundleBytes
	if used := budget.Used(); used != retained {
		t.Fatalf("completed revision retains %d bytes; artifacts need %d", used, retained)
	}
}

func TestCacheOwnerBoundImmutableRevisionAndExpiry(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	clock := now
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	cache := NewReportCache(func() time.Time { return clock }, budget)
	reads := 0
	svc := cacheFixture(now, &reads)
	request := testRequest()
	request.AllDocuments = false
	capturedIdentity := report.Identity{NodeID: 1, VersionID: "20000000-0000-4000-8000-000000000001", SHA256: strings.Repeat("a", 64)}
	request.SelectedDocuments = &report.SelectedDocuments{Documents: []report.Identity{capturedIdentity}}
	summary, err := cache.Create(context.Background(), "owner-a", svc, request)
	if err != nil || summary.State != "complete" || len(summary.Counts) != 1 || summary.Counts[0].Hits != 1 {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	request.SelectedDocuments.Documents[0].NodeID = 99
	reusable, err := cache.Request("owner-a", summary.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reusable.SelectedDocuments.Documents[0] != capturedIdentity {
		t.Fatal("caller changed captured selection")
	}
	reusable.SelectedDocuments.Documents[0].NodeID = 88
	reusable.SelectedDocuments.Documents = nil
	reread, err := cache.Request("owner-a", summary.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reread.SelectedDocuments.Documents) != 1 || reread.SelectedDocuments.Documents[0] != capturedIdentity {
		t.Fatal("returned request changed captured selection")
	}
	if _, err := cache.Summary("owner-b", summary.ID); !errors.Is(err, ErrReportUnavailable) {
		t.Fatalf("cross-owner lookup: %v", err)
	}
	page, err := cache.Dates(context.Background(), "owner-a", summary.ID, report.DatePageRequest{Limit: 10})
	if err != nil || len(page.Members) != 1 || len(page.Members[0].Candidates) != 1 {
		t.Fatalf("dates=%+v err=%v", page, err)
	}
	stream, size, digest, err := cache.Acquire(context.Background(), "owner-a", summary.ID, "bundle")
	if err != nil {
		t.Fatal(err)
	}
	packet, err := io.ReadAll(stream)
	if err != nil || int64(len(packet)) != size || digest != summary.BundleSHA256 {
		t.Fatalf("packet=%d size=%d digest=%s err=%v", len(packet), size, digest, err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	choice := report.DateChoice{Document: page.Members[0].Document, CandidateID: "date",
		EvidenceSHA256: strings.Repeat("b", 64), Reason: "Reviewed source", Action: "select"}
	revision, err := cache.Revise(context.Background(), "owner-a", summary.ID, svc, []report.DateChoice{choice})
	if err != nil || revision.ParentID != summary.ID || revision.ID == summary.ID ||
		!revision.ExpiresAt.Equal(summary.ExpiresAt) || reads != 1 {
		t.Fatalf("revision=%+v reads=%d err=%v", revision, reads, err)
	}
	revisedDates, err := cache.Dates(context.Background(), "owner-a", revision.ID, report.DatePageRequest{Limit: 10})
	if err != nil || revisedDates.Members[0].Selection.Mode != "override" ||
		revisedDates.Members[0].Choice == nil || revisedDates.Members[0].Choice.Reason != "Reviewed source" {
		t.Fatalf("revision date evidence=%+v err=%v", revisedDates, err)
	}
	parent, err := cache.Summary("owner-a", summary.ID)
	if err != nil || parent.ParentID != "" {
		t.Fatalf("parent changed: %+v err=%v", parent, err)
	}
	clock = now.Add(31 * time.Minute)
	if _, err := cache.Summary("owner-a", summary.ID); !errors.Is(err, ErrReportUnavailable) {
		t.Fatalf("expired parent: %v", err)
	}
	if _, err := cache.Summary("owner-a", revision.ID); !errors.Is(err, ErrReportUnavailable) {
		t.Fatalf("expired revision: %v", err)
	}
	cache.InvalidateAll()
	if used := budget.Used(); used != 0 {
		t.Fatalf("retained %d bytes after invalidation", used)
	}
}

func TestCacheNeedsReviewKeepsDatesWithoutDownloads(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	cache := NewReportCache(func() time.Time { return now }, budget)
	member := testMember()
	for i, value := range []string{"2024-05-06", "2024-06-07"} {
		member.Candidates = append(member.Candidates, report.DateCandidate{ID: string(rune('a' + i)),
			Document: member.Identity, Role: "created", SourceClass: "native", Value: value,
			Precision: "date", Locator: report.Locator{EvidenceSHA256: strings.Repeat("b", 64)}})
	}
	svc := &ReportService{Source: frameSourceFunc(func(_ context.Context, request report.Request,
		selection report.CoverageSelection, _, _ report.Budget) (report.Frame, error) {
		return report.Frame{VaultID: "synthetic-vault", GenerationKind: "native", ObservedAt: now,
			Request: request, CoverageSelection: selection, Members: []report.Member{member}}, nil
	})}
	summary, err := cache.Create(context.Background(), "owner", svc, testRequest())
	if err != nil || summary.State != "needs_review" || len(summary.Counts) != 0 {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	if _, _, _, err := cache.Acquire(context.Background(), "owner", summary.ID, "csv"); !errors.Is(err, ErrReportReviewRequired) {
		t.Fatalf("review-only download: %v", err)
	}
	page, err := cache.Dates(context.Background(), "owner", summary.ID, report.DatePageRequest{Limit: 10})
	if err != nil || len(page.Members[0].Candidates) != 2 {
		t.Fatalf("review dates=%+v err=%v", page, err)
	}
	cache.InvalidateAll()
}

func TestCacheRevisionKeepsEarlierDateChoices(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	clock := now
	cache := NewReportCache(func() time.Time { return clock }, budget)
	members := make([]report.Member, 2)
	for index := range members {
		members[index] = testMember()
		members[index].Identity.NodeID = int64(index + 1)
		for candidateIndex, value := range []string{"2024-05-06", "2024-06-07"} {
			members[index].Candidates = append(members[index].Candidates, report.DateCandidate{
				ID: string(rune('a' + candidateIndex)), Document: members[index].Identity,
				Role: "imported", SourceClass: "vault_addition", Value: value, Precision: "date",
				Locator: report.Locator{EvidenceSHA256: strings.Repeat("b", 64)},
			})
		}
	}
	svc := &ReportService{Source: frameSourceFunc(func(_ context.Context, request report.Request,
		selection report.CoverageSelection, _, _ report.Budget) (report.Frame, error) {
		return report.Frame{VaultID: "synthetic-vault", GenerationKind: "native", ObservedAt: now,
			Request: request, CoverageSelection: selection, Members: members}, nil
	})}
	first, err := cache.Create(context.Background(), "owner", svc, testRequest())
	if err != nil || first.State != "needs_review" || first.UnresolvedDates != 2 {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	parentPage, err := cache.Dates(t.Context(), "owner", first.ID, report.DatePageRequest{Limit: 1})
	if err != nil || parentPage.NextCursor == "" {
		t.Fatalf("parent page=%+v err=%v", parentPage, err)
	}
	choice := func(index int) report.DateChoice {
		return report.DateChoice{Document: members[index].Identity, CandidateID: "a",
			EvidenceSHA256: strings.Repeat("b", 64), Reason: "Reviewed synthetic source", Action: "select"}
	}
	second, err := cache.Revise(context.Background(), "owner", first.ID, svc, []report.DateChoice{choice(0)})
	if err != nil || second.State != "needs_review" || second.UnresolvedDates != 1 {
		t.Fatalf("second=%+v err=%v", second, err)
	}
	third, err := cache.Revise(context.Background(), "owner", second.ID, svc, []report.DateChoice{choice(1)})
	if err != nil || third.State != "complete" || len(third.Counts) != 1 || third.Counts[0].Hits != 2 {
		t.Fatalf("third=%+v err=%v", third, err)
	}
	page, err := cache.Dates(context.Background(), "owner", third.ID, report.DatePageRequest{Limit: 10})
	if err != nil || len(page.Members) != 2 || page.Members[0].Choice == nil || page.Members[1].Choice == nil {
		t.Fatalf("review page=%+v err=%v", page, err)
	}
	if _, err := cache.Dates(t.Context(), "owner", third.ID,
		report.DatePageRequest{Cursor: parentPage.NextCursor}); !errors.Is(err, ErrReportUnavailable) {
		t.Fatalf("parent cursor accepted on child: %v", err)
	}
	latest := third
	for count := 3; count < 8; count++ {
		clock = clock.Add(time.Minute)
		latest, err = cache.Revise(t.Context(), "owner", latest.ID, svc, nil)
		if err != nil || !latest.ExpiresAt.Equal(first.ExpiresAt) {
			t.Fatalf("revision %d expiry=%v err=%v", count, latest.ExpiresAt, err)
		}
	}
	if _, err := cache.Revise(t.Context(), "owner", latest.ID, svc, nil); !errors.Is(err, ErrReportCapacity) {
		t.Fatalf("ninth handle: %v", err)
	}
	clock = now.Add(31 * time.Minute)
	for _, id := range []string{first.ID, second.ID, third.ID, latest.ID} {
		if _, err := cache.Summary("owner", id); !errors.Is(err, ErrReportUnavailable) {
			t.Fatalf("expired child: %v", err)
		}
	}
	cache.InvalidateAll()
}

func TestFallbackLeftOutWarningNamesTermWhenDatesDiffer(t *testing.T) {
	t.Parallel()
	const want = "2 matching documents weren't counted for at least one term. They have no usable creation dates, and they were added to Docbank outside that term's date range."
	if got := fallbackLeftOutWarning(2, false); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestCacheWarnsAboutFallbackLeftOut(t *testing.T) {
	t.Parallel()
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	cache := NewReportCache(time.Now, budget)
	defer cache.InvalidateAll()
	request := testRequest()
	request.Terms[0].Dates = report.DateRange{Start: "2023-01-01", End: "2023-12-31"}
	summary, err := cache.Create(t.Context(), "owner", cacheFixture(time.Now(), new(int)), request)
	if err != nil {
		t.Fatal(err)
	}
	const warning = "1 matching document wasn't counted. It has no usable creation date, and it was added to Docbank outside the date range."
	if summary.Counts[0].Hits != 0 || !slices.Contains(summary.Coverage.Warnings, warning) {
		t.Fatalf("counts=%+v warnings=%v", summary.Counts, summary.Coverage.Warnings)
	}

	packet := readReleasePacket(t, cache, summary.ID)
	archive, err := zip.NewReader(bytes.NewReader(packet), int64(len(packet)))
	if err != nil {
		t.Fatal(err)
	}
	data, err := fs.ReadFile(archive, "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Coverage report.Coverage `json:"coverage"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(manifest.Coverage.Warnings, warning) {
		t.Fatalf("manifest warnings=%v", manifest.Coverage.Warnings)
	}
}

func TestCacheRecordDateChoices(t *testing.T) {
	t.Parallel()
	now := time.Now()
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	cache := NewReportCache(func() time.Time { return now }, budget)
	defer cache.InvalidateAll()
	members := []report.Member{testMember(), testMember()}
	members[0].Identity.VersionID = "20000000-0000-4000-8000-000000000001"
	members[1].Identity.NodeID = 2
	members[1].Identity.VersionID = "20000000-0000-4000-8000-000000000002"
	for i := range members {
		members[i].RecordID = members[0].Identity.VersionID
		members[i].FamilyID = members[0].Identity.VersionID
	}
	fields := []report.RawDateField{}
	for i, value := range []string{"2024-05-06", "2024-06-07", "2024-07-08"} {
		fields = append(fields, report.RawDateField{Document: members[i/2].Identity, Namespace: "loadfile", Key: "loadfile.date.sent", SourceField: string(rune('A' + i)), Raw: value, Normalized: value, Precision: "date", GenerationID: "row", GenerationSHA256: strings.Repeat("b", 64)})
	}
	svc := &ReportService{Source: frameSourceFunc(func(_ context.Context, request report.Request, selection report.CoverageSelection, _, _ report.Budget) (report.Frame, error) {
		return report.Frame{VaultID: "synthetic-vault", GenerationKind: "native", ObservedAt: now, Request: request, CoverageSelection: selection, Members: members, RawDateFields: fields}, nil
	})}
	first, err := cache.Create(t.Context(), "owner", svc, testRequest())
	if err != nil || first.UnresolvedDates != 1 {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	candidates, err := report.AdaptDateFields(t.Context(), budget, fields)
	if err != nil {
		t.Fatal(err)
	}
	var choices []report.DateChoice
	for _, i := range []int{0, 2} {
		c := candidates[i]
		choices = append(choices, report.DateChoice{Document: c.Document, CandidateID: c.ID, EvidenceSHA256: c.Locator.EvidenceSHA256, Reason: "Reviewed source", Action: "select"})
	}
	if _, err := cache.Revise(t.Context(), "owner", first.ID, svc, choices); !errors.Is(err, report.ErrInvalidChoice) {
		t.Fatalf("two choices: %v", err)
	}
	for i, c := range choices {
		first, err = cache.Revise(t.Context(), "owner", first.ID, svc, []report.DateChoice{c})
		if err != nil || first.State != "complete" {
			t.Fatalf("revision=%+v err=%v", first, err)
		}
		page, err := cache.Dates(t.Context(), "owner", first.ID, report.DatePageRequest{Limit: 10})
		if err != nil || len(page.Members) != 1 || page.Members[0].Document != members[0].Identity || len(page.Members[0].Candidates) != 3 ||
			page.Members[0].Choice == nil || page.Members[0].Choice.CandidateID != c.CandidateID || page.Members[0].Selection.CandidateID != candidates[2*i].ID {
			t.Fatalf("page=%+v err=%v", page, err)
		}
	}

	req := testRequest()
	req.AllDocuments = false
	req.SelectedDocuments = &report.SelectedDocuments{Documents: []report.Identity{members[0].Identity, members[1].Identity}}
	selected, err := cache.Create(t.Context(), "owner", svc, req)
	require.NoError(t, err)
	page, err := cache.Dates(t.Context(), "owner", selected.ID, report.DatePageRequest{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Members, 2)
	for i, row := range page.Members {
		require.Equal(t, members[i].Identity, row.Document)
		require.Len(t, row.Candidates, 2-i)
	}
}

func TestCacheRecordListsEachDateChoiceOnce(t *testing.T) {
	t.Parallel()
	now := time.Now()
	budget := report.NewBudget(16 << 20)
	defer func() { _ = budget.Close() }()
	cache := NewReportCache(func() time.Time { return now }, budget)
	defer cache.InvalidateAll()
	members := []report.Member{testMember(), testMember()}
	members[0].Identity.VersionID = "20000000-0000-4000-8000-000000000001"
	members[1].Identity.NodeID = 2
	members[1].Identity.VersionID = "20000000-0000-4000-8000-000000000002"
	for i := range members {
		// The main file sorts after the other, and each file has its own import time.
		members[i].RecordID = members[1].Identity.VersionID
		members[i].FamilyID = members[0].Identity.VersionID
		add := func(id, role, class, raw, value, rendition string) {
			members[i].Candidates = append(members[i].Candidates, report.DateCandidate{
				ID: fmt.Sprintf("%s-%d", id, i), Document: members[i].Identity, Role: role, SourceClass: class,
				Raw: raw, Value: value, Precision: "date",
				Locator: report.Locator{RenditionID: rendition, EvidenceSHA256: strings.Repeat("b", 64)},
			})
		}
		add("first", "document_date", "content", "2024-03-05", "2024-03-05", "")
		// Extracted Markdown escapes punctuation that the review screen removes.
		add("second", "document_date", "content", []string{"2024-03-08", `2024\-03\-08`}[i], "2024-03-08", "r"+strconv.Itoa(i))
		add("imported", "imported", "vault_addition", fmt.Sprintf("2026-01-01T00:00:0%dZ", i), "2026-01-01", "")
	}
	// A second record stays unresolved, so revising builds no evidence packet.
	other := testMember()
	other.Identity.NodeID = 3
	for i, value := range []string{"2024-04-01", "2024-04-02"} {
		other.Candidates = append(other.Candidates, report.DateCandidate{ID: "other-" + strconv.Itoa(i), Document: other.Identity,
			Role: "document_date", SourceClass: "content", Value: value, Precision: "date"})
	}
	members = append(members, other)
	svc := &ReportService{Source: frameSourceFunc(func(_ context.Context, request report.Request, selection report.CoverageSelection, _, _ report.Budget) (report.Frame, error) {
		return report.Frame{VaultID: "synthetic-vault", GenerationKind: "native", ObservedAt: now, Request: request, CoverageSelection: selection, Members: members}, nil
	})}
	listed := func(id string) (ids []string) {
		page, err := cache.Dates(t.Context(), "owner", id, report.DatePageRequest{Limit: 10})
		require.NoError(t, err)
		require.Len(t, page.Members, 2)
		for _, candidate := range page.Members[0].Candidates {
			ids = append(ids, candidate.ID)
		}
		return ids
	}
	first, err := cache.Create(t.Context(), "owner", svc, testRequest())
	require.NoError(t, err)
	require.Equal(t, []string{"first-0", "second-0", "imported-1"}, listed(first.ID))

	// A reviewed duplicate stays listed, so the choice still names a listed date.
	chosen := members[1].Candidates[1]
	revised, err := cache.Revise(t.Context(), "owner", first.ID, svc, []report.DateChoice{{
		Document: chosen.Document, CandidateID: chosen.ID, EvidenceSHA256: chosen.Locator.EvidenceSHA256,
		Reason: "Reviewed source", Action: "select"}})
	require.NoError(t, err)
	require.Equal(t, []string{"first-0", "second-1", "imported-1"}, listed(revised.ID))

	chosen = members[0].Candidates[2]
	revised, err = cache.Revise(t.Context(), "owner", first.ID, svc, []report.DateChoice{{
		Document: chosen.Document, CandidateID: chosen.ID, EvidenceSHA256: chosen.Locator.EvidenceSHA256,
		Reason: "Reviewed source", Action: "select"}})
	require.NoError(t, err)
	require.Equal(t, []string{"first-0", "second-0", "imported-0"}, listed(revised.ID))
}
