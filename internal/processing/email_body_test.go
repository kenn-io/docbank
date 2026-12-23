package processing

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/emailmime"
)

func emailTestRendition(t *testing.T, recipe document.EmailRecipeV1, units []document.SourceEvidenceUnitV1) (document.RenditionV1, error) {
	t.Helper()
	profile, err := document.EmailBodyProfileV1(recipe)
	require.NoError(t, err)
	ep, rp, err := document.RenditionExecutionPoliciesForProfileV1(profile)
	require.NoError(t, err)
	evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceDegradedProvenance, Family: "text", UnitKind: document.EvidenceUnitGeneric, Omissions: []document.SourceEvidenceOmissionV1{{Kind: document.EvidenceOmissionField, Field: "natural_provenance", Reason: "Derived text."}}, Units: units}, ep)
	if err != nil {
		return document.RenditionV1{}, err
	}
	return document.BuildRenditionV1(evidence, rp)
}

func TestEmailHeaderPreservesBodySegments(t *testing.T) {
	t.Parallel()
	build := func(units []document.SourceEvidenceUnitV1, err error) document.RenditionV1 {
		t.Helper()
		require.NoError(t, err)
		rendition, err := emailTestRendition(t, emailmime.Recipe(), units)
		require.NoError(t, err)
		return rendition
	}
	body := strings.Repeat("body word ", 500)
	before := build(bodyUnits(t.Context(), body))
	after := build(headerFirst(t.Context(), "Zelda\nmarmot", body, 4096))
	require.Len(t, after.LexicalSegments, len(before.LexicalSegments)+1)
	for i, segment := range before.LexicalSegments {
		got := after.LexicalSegments[i+1]
		require.Equal(t, segment.Text, got.Text)
		require.Equal(t, segment.CharStart, got.CharStart)
		require.Equal(t, segment.CharEnd, got.CharEnd)
	}
}

func TestEmailHeaderFields(t *testing.T) {
	t.Parallel()
	text := func(s string) document.EmailDecodedFieldV1 {
		return document.EmailDecodedFieldV1{State: document.EmailInterpretationDecoded, Text: &s}
	}
	long := strings.Repeat("s", 2500)
	header := emailHeaderText(document.EmailFieldsV1{From: []document.EmailDecodedFieldV1{text(long), {State: document.EmailInterpretationDecoded}}, Subject: []document.EmailDecodedFieldV1{text("marmot")}})
	require.Equal(t, long+"\nmarmot", header)
	var from, subject []document.EmailDecodedFieldV1
	for range 3 {
		from = append(from, text("zelda "+strings.Repeat("f", 1994)))
		subject = append(subject, text("marmot "+strings.Repeat("s", 1993)))
	}
	header = emailHeaderText(document.EmailFieldsV1{From: from, Subject: subject})
	profile, err := document.EmailBodyProfileV1(emailmime.Recipe())
	require.NoError(t, err)
	units, err := headerFirst(t.Context(), header, "", profile.EvidenceLexical.MaxSegmentRunes)
	require.NoError(t, err)

	rendition, err := emailTestRendition(t, emailmime.Recipe(), units)
	require.NoError(t, err)
	require.Greater(t, len(rendition.LexicalSegments), 1)
	require.Contains(t, rendition.LexicalSegments[0].Text, "zelda")
	require.Contains(t, rendition.LexicalSegments[len(rendition.LexicalSegments)-1].Text, "marmot")
}

func TestEmailBodyPreservesFullSupportedText(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("x", emailBodyUnitBytes-1) + "🌍" + strings.Repeat("x", emailBodyMaxBytes-emailBodyUnitBytes-3-12) + "final-marker"
	units, err := headerFirst(t.Context(), "sender\nsubject", text, 4096)
	require.NoError(t, err)
	require.Len(t, units, 18)
	rendition, err := emailTestRendition(t, emailmime.Recipe(), units)
	require.NoError(t, err)
	for _, warning := range rendition.Warnings {
		require.NotEqual(t, "truncated", warning.Code)
	}
	require.Contains(t, rendition.Units[0].Text, "sender")
	require.Contains(t, rendition.Units[0].Text, "subject")
	require.Contains(t, rendition.Units[len(rendition.Units)-2].Text, "final-marke")
	require.Contains(t, rendition.Units[len(rendition.Units)-1].Text, "r")
}

func TestEmailBodyLiteralUnicodeAndLimits(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"<script>literalanglemarker</script> ``` & [x](javascript:alert(1))", strings.Repeat("`", 1<<20), strings.Repeat("a", (1<<20)-1) + "🌍尾"} {
		units, err := bodyUnits(t.Context(), text)
		require.NoError(t, err)
		var recovered strings.Builder
		for _, u := range units {
			require.True(t, utf8.ValidString(u.Text))
			require.LessOrEqual(t, len(u.Text), 3*(1<<20)+4)
			first := strings.IndexByte(u.Text, '\n')
			last := strings.LastIndexByte(u.Text, '\n')
			recovered.WriteString(u.Text[first+1 : last])
		}
		require.Equal(t, text, recovered.String())
		profile, err := document.EmailBodyProfileV1(emailmime.Recipe())
		require.NoError(t, err)
		ep, rp, err := document.RenditionExecutionPoliciesForProfileV1(profile)
		require.NoError(t, err)
		evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceDegradedProvenance, Family: "text", UnitKind: document.EvidenceUnitGeneric, Omissions: []document.SourceEvidenceOmissionV1{{Kind: document.EvidenceOmissionField, Field: "natural_provenance", Reason: "Selected body converted to derived generic text blocks; exact MIME authority retained separately."}}, Units: units}, ep)
		require.NoError(t, err)
		rendition, err := document.BuildRenditionV1(evidence, rp)
		require.NoError(t, err)
		require.NoError(t, checkEmailBodyRendition(rendition))
		for index, unit := range rendition.Units {
			input := units[index].Text
			first, last := strings.IndexByte(input, '\n'), strings.LastIndexByte(input, '\n')
			require.Contains(t, unit.Text, input[first+1:last])
		}
	}
	_, err := bodyUnits(t.Context(), string([]byte{0xff}))
	require.Error(t, err)
	_, err = bodyUnits(t.Context(), strings.Repeat("x", (16<<20)+1))
	require.Error(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = bodyUnits(ctx, "body")
	require.ErrorIs(t, err, context.Canceled)
}
func TestEmailBodyStructuralText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, want string }{
		{"<p>A &amp; B</p><div>C<br>D</div>", "A & B\n\nC\nD"},
		{"<script>scriptsecret</script><style>stylesecret</style><noscript>nosecret</noscript><template>hidden<template>inner</template>stillhidden</template><p>visible</p>", "visible"},
		{`<table><tr><td>A</td><td>B</td></tr><tr><td>C</td><td><img alt="D"></td></tr></table>`, "A\tB\nC\tD"},
		{"<script/>scriptsecret<p>stillsecret</p>", ""},
		{"<!-- commentsecret --><p>visible &lt;literal&gt;</p>", "visible <literal>"},
	} {
		got, err := emailBodyText(t.Context(), "html", []byte(tc.input))
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	_, err := emailBodyText(t.Context(), "html", []byte(strings.Repeat("<div>", 600)))
	require.ErrorIs(t, err, emailBodyUnavailableError("unsupported_body"))
	_, err = emailBodyText(t.Context(), "html", []byte("≂̸"))
	require.NoError(t, err)
	// Each five-byte entity expands to six UTF-8 bytes, crossing the text cap.
	_, err = emailBodyText(t.Context(), "html", []byte(strings.Repeat("&nGt;", (16<<20)/5)))
	require.ErrorIs(t, err, emailBodyUnavailableError("body_text_limit"))
}

func TestEmailBodyRenderTruncationRefused(t *testing.T) {
	t.Parallel()
	ep, err := document.NewEvidencePolicy(1000)
	require.NoError(t, err)
	units, err := bodyUnits(t.Context(), strings.Repeat("before after tail ", 10))
	require.NoError(t, err)
	units[0].Order = 1
	units = append([]document.SourceEvidenceUnitV1{{Order: 0, Text: "prefix", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorGeneric, IndexOrigin: document.EvidenceIndexOriginNone}}}, units...)
	evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceDegradedProvenance, Family: "text", UnitKind: document.EvidenceUnitGeneric, Omissions: []document.SourceEvidenceOmissionV1{{Kind: document.EvidenceOmissionField, Field: "natural_provenance", Reason: "Selected body converted to derived generic text blocks; exact MIME authority retained separately."}}, Units: units}, ep)
	require.NoError(t, err)
	rp, err := document.NewRenditionPolicy(document.RenditionLimits{MaxDocumentChars: 100, MaxUnitRunes: 1000, MaxSegmentRunes: 12})
	require.NoError(t, err)
	rendition, err := document.BuildRenditionV1(evidence, rp)
	require.NoError(t, err)
	require.ErrorIs(t, checkEmailBodyRendition(rendition), emailBodyUnavailableError("body_render_limit"))
}

func TestEmailBodyFullUnicodeNeedsSeventeenUnits(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("€", (16<<20)/3) + "x"
	units, err := bodyUnits(t.Context(), text)
	require.NoError(t, err)
	require.Len(t, units, 17)
	var recovered strings.Builder
	for _, unit := range units {
		require.True(t, utf8.ValidString(unit.Text))
		first, last := strings.IndexByte(unit.Text, '\n'), strings.LastIndexByte(unit.Text, '\n')
		recovered.WriteString(unit.Text[first+1 : last])
	}
	require.Equal(t, text, recovered.String())
}

// Only the visible text of the selected body takes up room.
func TestEmailSearchTextKeepsRoomForSelectedBody(t *testing.T) {
	t.Parallel()
	large, body := strings.Repeat("a", 9<<20), strings.Repeat("b", 9<<20)
	for _, tc := range []struct{ name, first, selected, want string }{
		{"no room before the body", large, body, body + "\n\nfooter"},
		{"blank body", large, strings.Repeat(" ", 9<<20), large + "\n\nfooter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := emailSearchTextOf(t, 1, tc.first, tc.selected, "footer")
			require.Len(t, got, len(tc.want))
			require.Equal(t, renditionBytesSHA256([]byte(tc.want)), renditionBytesSHA256([]byte(got)))
		})
	}
}

// emailSearchTextOf indexes plain text parts of one message, of which one is selected.
func emailSearchTextOf(t *testing.T, selected int, texts ...string) string {
	t.Helper()
	f := newPublicationFixture(t)
	message := document.EmailMessageV1{Path: "1"}
	parts := []document.EmailPartV1{{Path: "1", MessagePath: "1"}}
	for index, text := range texts {
		blob := mustWriteBlob(t, f.blobs, strings.NewReader(text))
		path := fmt.Sprintf("1.%d", index+1)
		mustFile(t, f.catalog, f.catalog.RootID(), path, blob.Hash, blob.Size, "text/plain", processingBlobPhysical(t, blob))
		parts = append(parts, document.EmailPartV1{Path: path, ParentPath: &message.Path, MessagePath: "1"})
		message.Alternatives = append(message.Alternatives, document.EmailAlternativeV1{PartPath: path, Kind: "plain",
			DisplayState: document.EmailDisplayAvailable, Display: &document.EmailArtifactRefV1{SHA256: blob.Hash, Size: blob.Size}})
	}
	text, err := emailSearchText(t.Context(), f.blobs, parts, message, message.Alternatives[selected])
	require.NoError(t, err)
	return text
}
