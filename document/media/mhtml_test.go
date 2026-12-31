package media_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/internal/formatdetect"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/internal/canonical"
)

func TestInspectMHTML(t *testing.T) {
	t.Parallel()
	data := []byte("Subject: Exported From Confluence\r\nMIME-Version: 1.0\r\nContent-Type: multipart/related;\r\n boundary=web\r\n\r\n" +
		"--web\r\nContent-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n<p>static</p><img src='https://example.invalid/x'>\r\n--web--\r\n")
	for _, tc := range []struct{ filename, mime string }{
		{"page.mhtml", "multipart/related"}, {"page.MHT", "multipart/related"}, {"report.doc", "application/msword"}, {"report.doc", "multipart/related"},
	} {
		result := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, tc.filename, tc.mime))
		require.True(t, result.Eligible, "%s: %s", tc.filename, result.Reason)
		require.Equal(t, "web", result.MediaFamily)
		require.Equal(t, "multipart/related", result.MediaType)
		require.Equal(t, "mhtml", result.Format)
		require.NoError(t, media.ValidateCapabilityRecord(result))
	}
	_, qualified := canonical.LookupFormatQualification(canonical.FormatQualificationQuery{
		CatalogID: "mhtml", Capability: canonical.FormatCapabilityDetect, Evidence: "TestInspectMHTML",
		ImplementationID: formatdetect.MHTMLDetectionImplementationID, InputKind: canonical.FormatInputOriginalFile,
	})
	require.True(t, qualified)
	for _, tc := range []struct {
		filename, mime string
		data           []byte
		want           media.CapabilityReason
	}{
		{"mail.eml", "multipart/related", data, media.CapabilityReasonMalformed},
		{"word.doc", "application/msword", []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"), media.CapabilityReasonUnboundedFamily},
		{"word.doc", "multipart/related", []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"), media.CapabilityReasonUnsupported},
		{"plain.doc", "multipart/related", []byte("ordinary text saved under .doc"), media.CapabilityReasonUnsupported},
		{"mail.doc", "application/msword", append([]byte("From: sender@example.test\r\n"), data...), media.CapabilityReasonUnboundedFamily},
		{"broken.mht", "multipart/related", bytes.TrimSuffix(data, []byte("--web--\r\n")), media.CapabilityReasonMalformed},
	} {
		record := mustInspect(t, bytes.NewReader(tc.data), inspectionPolicy(tc.data, tc.filename, tc.mime))
		require.False(t, record.Eligible)
		require.Equal(t, tc.want, record.Reason, "%s (%s)", tc.filename, tc.mime)
	}
}

func TestInspectMHTMLBounds(t *testing.T) {
	t.Parallel()
	// The root produces "café\n\nd". Its UTF-8 body takes 20 bytes. The other
	// frame and binary resource contribute seven bytes but no searchable text.
	data := []byte("Content-Type: multipart/related; boundary=a\r\n\r\n" +
		"--a\r\nContent-Type: multipart/alternative; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/html; charset=windows-1252\r\n\r\n<p>caf\xe9</p><p>d</p>\r\n" +
		"--b\r\nContent-Type: text/html\r\nContent-Transfer-Encoding: base64\r\n\r\nYWJjCmQ=\r\n--b--\r\n" +
		"--a\r\nContent-Type: image/png\r\nContent-Transfer-Encoding: binary\r\n\r\n\x00\xff\r\n--a--\r\n")
	policy := inspectionPolicy(data, "page.mht", "multipart/related")
	policy.MaxEntries, policy.MaxNestingDepth, policy.MaxEntryBytes, policy.MaxExpandedBytes = 4, 2, 20, 27
	policy.MaxCharacters, policy.MaxTextLines = 7, 3
	got := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, got.Eligible, "%s", got.Reason)
	require.Equal(t, media.CapabilityMeasurements{
		Entries: 4, NestingDepth: 2, MaxEntryBytes: 20, ExpandedBytes: 27, CompressedBytes: int64(len(data)), Characters: 7, TextLines: 3,
	}, got.Measurements)
	for _, tc := range []struct {
		change func(*media.InspectionPolicy)
		why    media.CapabilityReason
	}{
		{func(p *media.InspectionPolicy) { p.MaxEntries-- }, media.CapabilityReasonEntryCount},
		{func(p *media.InspectionPolicy) { p.MaxNestingDepth-- }, media.CapabilityReasonNestedContainer},
		{func(p *media.InspectionPolicy) { p.MaxEntryBytes-- }, media.CapabilityReasonEntryBytes},
		{func(p *media.InspectionPolicy) { p.MaxExpandedBytes-- }, media.CapabilityReasonExpandedBytes},
		{func(p *media.InspectionPolicy) { p.MaxCharacters-- }, media.CapabilityReasonSemanticUnits},
		{func(p *media.InspectionPolicy) { p.MaxTextLines-- }, media.CapabilityReasonSemanticUnits},
	} {
		limited := policy
		tc.change(&limited)
		result := mustInspect(t, bytes.NewReader(data), limited)
		require.False(t, result.Eligible)
		require.Equal(t, tc.why, result.Reason)
	}
}

func TestInspectMHTMLLimitsVisibleText(t *testing.T) {
	t.Parallel()
	body := "<script>" + strings.Repeat("noop();\n", 20_000) + "</script><p>visible text</p>"
	data := []byte("Content-Type: multipart/related; boundary=a\r\n\r\n--a\r\nContent-Type: text/html\r\n\r\n" + body + "\r\n--a--\r\n")
	policy := inspectionPolicy(data, "page.mhtml", "multipart/related")
	policy.MaxCharacters, policy.MaxTextLines = 12, 1
	got := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, got.Eligible, "%s", got.Reason)
	require.Equal(t, int64(12), got.Measurements.Characters)
	require.Equal(t, int64(1), got.Measurements.TextLines)
	require.Equal(t, int64(len(body)), got.Measurements.ExpandedBytes)
}
