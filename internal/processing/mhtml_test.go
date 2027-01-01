package processing

import (
	"encoding/json/v2"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/mhtml"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestProcessingServiceMHTML(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mediaType string
		disclose        bool
	}{
		{"binary.mhtml", "application/x-mimearchive", false},
		{"page.mhtml", "multipart/related", false},
		{"long.mht", "multipart/related", false},
		{"mail.eml", "multipart/related; type=\"text/html\"", false},
		{"saved.mht", "multipart/related; type=\"text/html\"", true},
		{"export.doc", "application/msword", true},
		{"withheld.doc", "application/msword", false},
		{"existing.mht", "text/plain; charset=utf-8", false},
		{"existing.mhtml", "message/rfc822", true},
		{"mail-type.mht", "message/rfc822", false},
		{"existing.doc", "text/plain", true},
		{"legacy.doc", "message/rfc822", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			p, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: webPageMaxDocumentBytes})
			require.NoError(t, err)
			stored := workerProcessingProfile(t, p.Descriptor(), func(profile *document.ProcessingProfileV1) {
				profile.Rendition.AdapterContract = mhtml.AdapterContract
				profile.Rendition.TrustBoundary = string(document.RenditionTrustLocalProcess)
				profile.Rendition.MaxDocumentBytes = webPageMaxDocumentBytes
				profile.Rendition.MaxUnits = 1
				profile.Rendition.DiscloseFilename = tc.disclose
				if tc.name == "long.mht" {
					profile.EvidenceLexical.MaxDocumentChars = 5
				}
			})
			var profile document.ProcessingProfileV1
			require.NoError(t, json.Unmarshal(stored.CanonicalProfile, &profile))
			name, builtin, err := NewWebPageTextProfile()
			require.NoError(t, err)
			service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(),
				SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: builtin, "web": {Profile: profile, RenditionProvider: p}},
			})
			pageType := "text/html"
			if tc.name == "page.mhtml" {
				pageType = "application/xhtml+xml"
			}
			data := []byte("Subject: Exported From Confluence\r\nMIME-Version: 1.0\r\nContent-Type: multipart/related;\r\n boundary=\"----=_Part_123\"\r\n\r\n" +
				"------=_Part_123\r\nContent-Type: " + pageType + "; charset=UTF-8\r\nContent-Location: file:///export.html\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" +
				"<html><body>banner<svg><title/><style/><script/></svg><pre>Apple<br/>Orch=\r\nard caf=C3=A9</pre><script>secretcode</script>" +
				"<ol start=3D'4'><li>first</li><li>second</li><li value=3D'9'>third</li><li>fourth</li></ol>" +
				"<template shadowmode=3D'invalid'>phantomword</template><template shadowmode=3D''>emptyword</template></body></html>\r\n------=_Part_123--\r\n")
			if tc.name == "long.mht" {
				data = []byte("Content-Type: multipart/related; boundary=x\r\n\r\n--x\r\nContent-Type: text/html\r\n\r\n<p>Résumé</p>\r\n--x--\r\n")
			}
			node := storeFile(t, fixture.catalog, fixture.blobs, tc.name, data, tc.mediaType)
			selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "web"}
			plan := mustPlan(t, service, selector)
			if tc.name == "mail.eml" {
				require.Equal(t, string(media.CapabilityReasonMalformed), plan.RenditionIneligibleReason)
				return
			}
			require.Empty(t, plan.RenditionIneligibleReason)
			require.Equal(t, "local_process", plan.Flow[0].TrustBoundary)
			_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
			if tc.name == "long.mht" {
				var failed *processingstore.RenditionJobFailedError
				require.ErrorAs(t, err, &failed)
				require.Equal(t, processingstore.RenditionFailureDocumentCharsExceeded, failed.Code)
				require.Equal(t, 6, failed.Characters)
				require.Equal(t, 5, failed.CharacterLimit)
				return
			}
			require.NoError(t, err)
			rendition, err := service.Rendition(t.Context(), selector, 1<<20)
			require.NoError(t, err)
			content, err := io.ReadAll(rendition.Reader)
			require.NoError(t, rendition.Reader.Close())
			require.NoError(t, err)
			require.Contains(t, string(content), "Apple\nOrchard café")
			require.NotContains(t, string(content), "secretcode")
			require.Contains(t, string(content), "4. first")
			require.Contains(t, string(content), "10) fourth")
			require.Equal(t, tc.mediaType, mustVersion(t, fixture.catalog, node.CurrentVersionID).MimeType)
			query := SearchRequest{Query: "orchard", Profile: "web", Mode: "lexical", Limit: 10,
				Fence: SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{node.CurrentVersionID}}}
			report := mustSearch(t, service, query)
			require.Len(t, report.Results, 1)
			require.Equal(t, node.CurrentVersionID, report.Results[0].Document.ContentVersionID)
			for _, hidden := range []string{"secretcode", "phantomword", "emptyword"} {
				query.Query = hidden
				require.Empty(t, mustSearch(t, service, query).Results, hidden)
			}
		})
	}
}

func TestMHTMLFormatCoverageRequiresQualifiedProfile(t *testing.T) {
	t.Parallel()
	for _, size := range []int64{webPageMaxDocumentBytes, 16 << 20, 1 << 20} {
		provider, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: size})
		require.NoError(t, err)
		coverage, err := ComputeFormatCoverage([]document.RenditionDescriptor{provider.Descriptor()}, SourceMetadataImplementationID)
		require.NoError(t, err)
		text := processingFormatByID(t, coverage, "mhtml").Capabilities[document.CapabilityText]
		require.Equal(t, size == webPageMaxDocumentBytes || size == 16<<20, text.State == document.CapabilityQualified)
		require.Equal(t, document.CapabilityUnsupported, processingFormatByID(t, coverage, "doc").Capabilities[document.CapabilityText].State)
	}
}
