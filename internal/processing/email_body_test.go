package processing

import (
	"context"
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

func TestEmailHeaderUnitBudget(t *testing.T) {
	t.Parallel()
	header := strings.Repeat("z", 4090)
	units, err := headerFirst(t.Context(), header, strings.Repeat("abcd", 17), 4, 4096)
	require.NoError(t, err)
	require.Len(t, units, 18)
	require.Contains(t, units[0].Text, header)
	for i := range units {
		require.Equal(t, i, units[i].Order)
	}
	// The publisher refuses a rendition with more units than its profile allows.
	old := emailmime.Recipe()
	old.ImplementationRevision = 4
	for recipe, fits := range map[document.EmailRecipeV1]bool{emailmime.Recipe(): true, old: false} {
		rendition, err := emailTestRendition(t, recipe, units)
		require.NoError(t, err)
		profile, err := document.EmailBodyProfileV1(recipe)
		require.NoError(t, err)
		require.Equal(t, fits, len(rendition.Units) <= profile.Rendition.MaxUnits)
	}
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
	before := build(bodyUnits(t.Context(), body, emailBodyUnitBytes))
	after := build(headerFirst(t.Context(), "Zelda\nmarmot", body, emailBodyUnitBytes, 4096))
	require.Len(t, after.LexicalSegments, len(before.LexicalSegments)+1)
	for i, segment := range before.LexicalSegments {
		got := after.LexicalSegments[i+1]
		require.Equal(t, segment.Text, got.Text)
		require.Equal(t, segment.CharStart, got.CharStart)
		require.Equal(t, segment.CharEnd, got.CharEnd)
	}
	// "```\n" and "\n```" fence the joined text: 4088 runes of it fill one segment.
	header := "Zelda\nmarmot"
	fits := strings.Repeat("b", 4088-len(header)-2)
	joined := build(headerFirst(t.Context(), header, fits, emailBodyUnitBytes, 4096))
	require.Len(t, joined.LexicalSegments, 1)
	require.Contains(t, joined.LexicalSegments[0].Text, "Zelda")
	require.Contains(t, joined.LexicalSegments[0].Text, fits)
	over := fits + "b"
	plain := build(bodyUnits(t.Context(), over, emailBodyUnitBytes))
	split := build(headerFirst(t.Context(), header, over, emailBodyUnitBytes, 4096))
	require.Len(t, split.LexicalSegments, len(plain.LexicalSegments)+1)
	require.Equal(t, plain.LexicalSegments[0].Text, split.LexicalSegments[1].Text)
}

func TestEmailHeaderFieldCaps(t *testing.T) {
	t.Parallel()
	text := func(s string) document.EmailDecodedFieldV1 {
		return document.EmailDecodedFieldV1{State: document.EmailInterpretationDecoded, Text: &s}
	}
	long := strings.Repeat("s", 2500)
	header := emailHeaderText(document.EmailFieldsV1{From: []document.EmailDecodedFieldV1{text(long)}, Subject: []document.EmailDecodedFieldV1{text("marmot")}})
	require.Equal(t, long[:2000]+"\nmarmot", header)
	var from, subject []document.EmailDecodedFieldV1
	for range 3 {
		from = append(from, text("zelda "+strings.Repeat("f", 1994)))
		subject = append(subject, text("marmot "+strings.Repeat("`", 1993)))
	}
	header = emailHeaderText(document.EmailFieldsV1{From: from, Subject: subject})
	require.LessOrEqual(t, utf8.RuneCountInString(header), 4001)
	require.NotContains(t, header, "`")
	units, err := headerFirst(t.Context(), header, "", emailBodyUnitBytes, 4096)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(units[0].Text, "```\n"))
	rendition, err := emailTestRendition(t, emailmime.Recipe(), units)
	require.NoError(t, err)
	require.Len(t, rendition.LexicalSegments, 1)
	require.Contains(t, rendition.LexicalSegments[0].Text, "zelda")
	require.Contains(t, rendition.LexicalSegments[0].Text, "marmot")
}

func TestEmailBodyPreservesFullSupportedText(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("x", (16<<20)-12) + "final-marker"
	profile, err := document.EmailBodyProfileV1(emailmime.Recipe())
	require.NoError(t, err)
	ep, rp, err := document.RenditionExecutionPoliciesForProfileV1(profile)
	require.NoError(t, err)
	units, err := bodyUnits(t.Context(), text, emailBodyUnitBytes)
	require.NoError(t, err)
	require.LessOrEqual(t, len(units), 17)
	source := document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1,
		Completeness:    document.EvidenceDegradedProvenance, Family: "text", UnitKind: document.EvidenceUnitGeneric,
		Omissions: []document.SourceEvidenceOmissionV1{{Kind: document.EvidenceOmissionField, Field: "natural_provenance", Reason: "Selected body converted to derived generic text blocks; exact MIME authority retained separately."}},
		Units:     units,
	}
	evidence, err := document.NormalizeEvidenceV1(source, ep)
	require.NoError(t, err)
	rendition, err := document.BuildRenditionV1(evidence, rp)
	require.NoError(t, err)
	for _, warning := range rendition.Warnings {
		require.NotEqual(t, "truncated", warning.Code)
	}
	require.Contains(t, rendition.Units[len(rendition.Units)-1].Text, "final-marker")
}

func TestEmailBodyLiteralUnicodeAndLimits(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"<script>literalanglemarker</script> ``` & [x](javascript:alert(1))", strings.Repeat("`", 1<<20), strings.Repeat("a", (1<<20)-1) + "🌍尾"} {
		units, err := bodyUnits(t.Context(), text, emailBodyUnitBytes)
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
	_, err := bodyUnits(t.Context(), string([]byte{0xff}), emailBodyUnitBytes)
	require.Error(t, err)
	_, err = bodyUnits(t.Context(), strings.Repeat("x", (16<<20)+1), emailBodyUnitBytes)
	require.Error(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = bodyUnits(ctx, "body", emailBodyUnitBytes)
	require.ErrorIs(t, err, context.Canceled)
}
func TestEmailBodyStructuralText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, want string }{
		{"<p>A &amp; B</p><div>C<br>D</div>", "A & B\n\nC\nD"},
		{"<script>scriptsecret</script><style>stylesecret</style><noscript>nosecret</noscript><template>hidden<template>inner</template>stillhidden</template><p>visible</p>", "visible"},
		{"<script/>scriptsecret<p>stillsecret</p>", ""},
		{"<!-- commentsecret --><p>visible &lt;literal&gt;</p>", "visible <literal>"},
	} {
		got, err := emailBodyText(t.Context(), "html", []byte(tc.input))
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	_, err := emailBodyText(t.Context(), "html", []byte("≂̸"))
	require.NoError(t, err)
	// Each five-byte entity expands to six UTF-8 bytes, crossing the text cap.
	_, err = emailBodyText(t.Context(), "html", []byte(strings.Repeat("&nGt;", (16<<20)/5)))
	require.ErrorIs(t, err, emailBodyUnavailableError("body_text_limit"))
}

func TestEmailBodyRenderTruncationRefused(t *testing.T) {
	t.Parallel()
	ep, err := document.NewEvidencePolicy(1000)
	require.NoError(t, err)
	units, err := bodyUnits(t.Context(), strings.Repeat("before after tail ", 10), emailBodyUnitBytes)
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
	units, err := bodyUnits(t.Context(), text, emailBodyUnitBytes)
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
