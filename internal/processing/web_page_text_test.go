package processing

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestBuiltinPDFTextIdentity(t *testing.T) {
	t.Parallel()
	_, profile := mustPDFTextProfile(t)
	_, fingerprints, err := document.CanonicalProfile(profile.Profile)
	require.NoError(t, err)
	require.Equal(t, "d42057e1b048fdfed3fc9602d3ee43e3048320fd8be3762eea8595399570f19d", fingerprints.Profile)
}

func TestWebPageTextBackfill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newPublicationFixture(t)
	name, profile, err := NewWebPageTextProfile()
	require.NoError(t, err)
	service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: profile}})
	t.Cleanup(service.Stop)
	runner := &PDFTextRunner{Service: service, Profile: name}
	const header = "MIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=b\r\n\r\n"
	storeFile(t, fixture.catalog, fixture.blobs, "bad.mht", []byte(header+"--b\r\n"), "text/plain")
	storeFile(t, fixture.catalog, fixture.blobs, "word.doc", []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}, "application/msword")
	require.NoError(t, runner.Initialize(ctx))
	process := func(count int) {
		t.Helper()
		items, err := runner.targets(ctx, "", 50)
		require.NoError(t, err)
		require.Len(t, items, count)
		for _, item := range items {
			require.NoError(t, runner.process(ctx, item), item.Name)
		}
	}
	process(2)
	require.Len(t, runner.skips, 2)
	pages := []struct{ file, prefix, stored, word string }{
		{"browser.mht", "", "text/plain", "watermelon"},
		{"confluence.doc", "Date: Mon, 1 Jan 2026 00:00:00 +0000\r\nMessage-ID: <1.2@x>\r\nSubject: Exported From Confluence\r\n", "", "confluenceword"},
		{"legacy.DOC", "", "application/msword", "legacyword"},
		{"upload.MHTML", "", "application/octet-stream", "uploadedword"},
	}
	for _, page := range pages {
		data := []byte(page.prefix + header + "--b\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n<html><body><p>" + page.word[:4] + "=\r\n" + page.word[4:] + "</p></body></html>\r\n--b--\r\n")
		typ := page.stored
		if typ == "" {
			typ = ingest.DetectMIME(page.file, data)
		}
		node := storeFile(t, fixture.catalog, fixture.blobs, page.file, data, typ)
		if page.file == "browser.mht" {
			items, err := runner.targets(ctx, "", 1)
			require.NoError(t, err)
			require.Len(t, items, 1)
			moved := storetest.MustMove(t, fixture.catalog, node.ID, *node.ParentID, "browser.bin", node.Revision)
			require.NoError(t, runner.process(ctx, items[0]))
			storetest.MustMove(t, fixture.catalog, node.ID, *node.ParentID, page.file, moved.Revision)
		}
	}
	process(len(pages))
	process(0)
	coverage, err := fixture.catalog.SearchTextCoverage(ctx, querystore.SearchOptions{MIMEType: "application/msword"}, "", "", service.profiles[name].record.Fingerprint, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, coverage.Pending)
	require.Equal(t, 1, coverage.NoText, "only the binary Word file lacks text")
	pending, err := runner.Pending(ctx)
	require.NoError(t, err)
	require.True(t, pending)
	for range pages {
		runPDFTextWorker(t, service)
	}
	pending, err = runner.Pending(ctx)
	require.NoError(t, err)
	require.False(t, pending)
	for _, page := range pages {
		hits, _, err := fixture.catalog.SearchExplainedLexicalCandidates(ctx, page.word, 10, querystore.SearchOptions{}, false)
		require.NoError(t, err)
		require.Len(t, hits, 1, page.file)
	}
}

func TestWebPageTextRejectsWordFromHeader(t *testing.T) {
	t.Parallel()
	source := bytes.NewReader(make([]byte, 2*media.MHTMLHeaderBytes))
	record, err := inspectRenditionStream(t.Context(), io.NopCloser(source), media.InspectionPolicy{DeclaredMediaType: "multipart/related"})
	require.NoError(t, err)
	require.Equal(t, media.CapabilityReasonUnsupported, record.Reason)
	require.Equal(t, media.MHTMLHeaderBytes, source.Len())
}

func TestWebPageTextResponseBudget(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newPublicationFixture(t)
	name, profile, err := NewWebPageTextProfile()
	require.NoError(t, err)
	// Scale the page and its text and response limits together. Quotes expand in JSON evidence.
	const scale = 1024
	profile.Profile.Rendition.MaxResponseBytes /= scale
	profile.Profile.EvidenceLexical.MaxUnitRunes /= scale
	profile.Profile.EvidenceLexical.MaxSegmentRunes /= scale
	service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: profile}})
	t.Cleanup(service.Stop)
	data := []byte("Content-Type: multipart/related; boundary=b\r\n\r\n--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body>watermelon ")
	word := append(bytes.Repeat([]byte("large archive "), 8), '"', ' ')
	data = append(data, bytes.Repeat(word, ((15<<20)/scale)/len(word))...)
	data = append(data, "orchard</body></html>\r\n--b--\r\n"...)
	node := storeFile(t, fixture.catalog, fixture.blobs, "export.doc", data, "application/msword")
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan := mustPlan(t, service, selector)
	job := mustStart(t, service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.Equal(t, "completed", mustStatus(t, service, job.ID).State)
	hits, _, err := fixture.catalog.SearchExplainedLexicalCandidates(ctx, "orchard", 10, querystore.SearchOptions{}, false)
	require.NoError(t, err)
	require.Len(t, hits, 1)
}

func TestWebPageTextKeepsLongCodeBlock(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	name, profile, err := NewWebPageTextProfile()
	require.NoError(t, err)
	service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: profile}})
	t.Cleanup(service.Stop)
	// Escaping the periods pushes Markdown past 16 MiB but well under 16 Mi runes.
	data := []byte("Content-Type: multipart/related; boundary=b\r\n\r\n--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body><p>")
	data = append(data, bytes.Repeat([]byte("東京. "), 1_000_000)...)
	data = append(data, "</p><pre>"...)
	data = append(data, bytes.Repeat([]byte("東京\n"), 1_150_000)...)
	data = append(data, "&lt;zebrafish&gt;</pre><p>orchard</p></body></html>\r\n--b--\r\n"...)
	node := storeFile(t, fixture.catalog, fixture.blobs, "page.mht", data, "text/plain")
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan := mustPlan(t, service, selector)
	job := mustStart(t, service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.Equal(t, "completed", mustStatus(t, service, job.ID).State)
	for _, word := range []string{"zebrafish", "orchard"} {
		hits, _, err := fixture.catalog.SearchExplainedLexicalCandidates(t.Context(), word, 10, querystore.SearchOptions{}, false)
		require.NoError(t, err)
		require.Len(t, hits, 1, word)
	}
}
