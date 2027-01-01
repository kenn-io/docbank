package emailmime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
)

func TestDecodeKeepsRawAndDisplayIdentities(t *testing.T) {
	headers := "Subject: First\r\nSubject: Second\r\nContent-Type: text/plain; charset=iso-8859-1\r\nContent-Transfer-Encoding: base64\r\n\r\n"
	raw := []byte(headers + "Y2Fm6Q==")
	sum := sha256.Sum256(raw)
	result, err := Decode(t.Context(), hex.EncodeToString(sum[:]), int64(len(raw)), bytes.NewReader(raw), canonicalTempDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, result.Close()) })
	require.Equal(t, document.EmailOutcome("decoded"), result.Evidence.Outcome)
	require.Len(t, result.Evidence.Inventory.Parts, 1)
	require.Len(t, result.Evidence.Inventory.Messages[0].Fields.Subject, 2)
	requireArtifact(t, result, "raw_headers", headers)
	requireArtifact(t, result, "decoded_payload", "caf\xe9")
	requireArtifact(t, result, "body_utf8", "café")
	part := result.Evidence.Inventory.Parts[0]
	require.NotEqual(t, part.Payload.SHA256, part.BodyUTF8.SHA256)
}

func requireArtifact(t *testing.T, result *Result, role, want string) {
	t.Helper()
	stream, err := result.OpenArtifact(t.Context(), "1", role)
	require.NoError(t, err)
	got, err := io.ReadAll(stream)
	require.NoError(t, errors.Join(err, stream.Close()))
	require.Equal(t, want, string(got))
}

func TestDecodeBodyLimitInsideRune(t *testing.T) {
	body := strings.Repeat("a", int(Recipe().Limits.BodyUTF8Bytes)) + "世界"
	result := decodeFixture(t, "Content-Type: text/plain; charset=utf-8\r\n\r\n"+body)
	part := result.Evidence.Inventory.Parts[0]
	require.Equal(t, 1, countDiagnostic(part, document.EmailDiagnosticBodyUTF8Limit))
	require.Zero(t, countDiagnostic(part, document.EmailDiagnosticCharsetInvalid))
}

func TestDecodePrefersReadablePlainOverGuessedHTML(t *testing.T) {
	const cleanPlain = "text/plain; charset=utf-8\r\n\r\nplain words"
	for name, tc := range map[string]struct{ plain, html, want string }{
		"UTF-16":          {cleanPlain, "text/html\r\n\r\n\xff\xfe<\x00p\x00>\x00x\x00", "1.1"},
		"unknown charset": {cleanPlain, "text/html; charset=x-unknown\r\n\r\n<p>x</p>", "1.1"},
		"both guessed":    {"text/plain\r\n\r\ncaf\xe9", "text/html\r\n\r\n<p>caf\xe9</p>", "1.2"},
		"damaged base64":  {cleanPlain, "text/html\r\nContent-Transfer-Encoding: base64\r\n\r\naHRt=bWw+", "1.1"},
		"readable HTML":   {cleanPlain, "text/html\r\n\r\n<p>café</p>", "1.2"},
	} {
		t.Run(name, func(t *testing.T) {
			result := decodeFixture(t, "Content-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: "+tc.plain+"\r\n--a\r\nContent-Type: "+tc.html+"\r\n--a--\r\n")
			require.Equal(t, tc.want, *result.Evidence.Inventory.Messages[0].SelectedBodyPath)
		})
	}

	cut := decodeFixture(t, "Content-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: "+cleanPlain+"\r\n--a\r\nContent-Type: text/html\r\n\r\n<p>pla")
	require.Equal(t, "1.1", *cut.Evidence.Inventory.Messages[0].SelectedBodyPath, "the message ends inside its HTML")
}

func TestDecodeQuotedPrintableSplitEscape(t *testing.T) {
	// Version 7 stored a damaged part when byte 4096 was the '=' in an escape.
	const header = "Content-Transfer-Encoding: quoted-printable\n\n"
	for _, media := range []string{"text/plain", "application/octet-stream"} {
		t.Run(media, func(t *testing.T) {
			result := decodeFixture(t, "Content-Type: "+media+"\n"+header+strings.Repeat("=41", 2000)+"\n")
			require.Equal(t, 1, countDiagnostic(result.Evidence.Inventory.Parts[0], document.EmailDiagnosticTransferInvalid))
		})
	}
}

// Each row is a header or body that a mail program still reads.
func TestDecodeRecoversMalformedMail(t *testing.T) {
	const charsetInvalid = document.EmailDiagnosticCharsetInvalid
	const invalidHeader = document.EmailDiagnosticInvalidHeader
	const badTransfer = document.EmailDiagnosticTransferInvalid
	const unclosed = document.EmailDiagnosticBoundaryUnclosed
	text := func(label, body string) string { return "Content-Type: text/plain" + label + "\r\n\r\n" + body }
	typed := func(contentType string) string { return "Content-Type: " + contentType + "\r\n\r\nwords" }
	encoded := func(encoding, body string) string {
		return "Content-Transfer-Encoding: " + encoding + "\r\n\r\n" + body
	}
	mixed := func(boundary, parts string) string {
		return "Content-Type: multipart/mixed; boundary=" + boundary + "\r\n\r\n" + parts
	}
	attached := func(disposition string) string {
		return mixed("m", "--m\r\n\r\nwords\r\n--m\r\nContent-Disposition: attachment; "+disposition+"\r\n\r\ndata\r\n--m--\r\n")
	}
	longName := strings.Repeat("長", 90) + ".txt"
	for _, tc := range []struct {
		name, raw, want, file string
		code                  document.EmailDiagnosticCode
	}{
		{name: "byte order mark", raw: "\ufeff" + encoded("base64", "d29yZHM="), want: "words"},
		{name: "no charset", raw: text("", "caf\xe9"), want: "café", code: charsetInvalid},
		{name: "not UTF-16", raw: text("", "\xff\xfeinvoice"), want: "ÿþinvoice", code: charsetInvalid},
		{name: "us-ascii", raw: text("; charset=us-ascii", "\x93final\x94"), want: "“final”", code: charsetInvalid},
		{name: "ascii", raw: text("; charset=ascii", "café"), want: "café", code: charsetInvalid},
		{name: "ascii alias", raw: text("; charset=ansi_x3.4-1968", "café"), want: "café", code: charsetInvalid},
		{name: "unknown charset", raw: text("; charset=x-unknown", "café\x93世界"), want: "café“世界", code: document.EmailDiagnosticCharsetUnsupported},
		{name: "utf-8 punctuation", raw: text("; charset=utf-8", "café\x94"), want: "café”", code: charsetInvalid},
		{name: "utf-8 byte", raw: text("; charset=utf-8", "valid\xff"), want: "validÿ", code: charsetInvalid},
		{name: "extra semicolons", raw: typed("text/plain; charset=utf-8;;"), want: "words", code: invalidHeader},
		{name: "unquoted name", raw: typed("text/plain; charset=utf-8; name=my file.txt"), want: "words", file: "my file.txt", code: invalidHeader},
		{name: "braces in media type", raw: typed("text/{x}"), want: "words", code: invalidHeader},
		{name: "no subtype", raw: typed("text"), want: "words", code: invalidHeader},
		{name: "empty type", raw: typed(""), want: "words", code: invalidHeader},
		{name: "unquoted boundary", raw: mixed("a=1", "--a=1\r\n\r\nwords\r\n--a=1--\r\n"), want: "words", code: invalidHeader},
		{name: "8bits", raw: encoded("8bits", "words"), want: "words", code: document.EmailDiagnosticTransferUnsupported},
		{name: "encoding comment", raw: encoded("base64 (mail)", "d29yZHM="), want: "words"},
		{name: "base64 with a semicolon", raw: encoded("base64;", "d29yZHM="), want: "words"},
		{name: "base64 trailing space", raw: encoded("base64", "d29y \r\nZHM= \r\n"), want: "words", code: badTransfer},
		{name: "base64 leading space", raw: encoded("base64", " d29y\r\n ZHM=\r\n"), want: "words", code: badTransfer},
		{name: "base64 footer", raw: encoded("base64", "d29yZHMu\r\n_____\r\nList footer\r\n"), want: "words.", code: badTransfer},
		{name: "base64 stray character", raw: encoded("base64", "d29y\r\n!ZHM=\r\n"), want: "words", code: badTransfer},
		{name: "base64 text after padding", raw: encoded("base64", "d29yZHM=\r\nList footer\r\n"), want: "words", code: badTransfer},
		{name: "missing closing line", raw: mixed("m", "--m\r\n\r\nwords"), want: "words", code: unclosed},
		{name: "cut off nested parts", raw: mixed("m", "--m\r\nContent-Type: multipart/alternative; boundary=n\r\n\r\n--n\r\n\r\nwords"), want: "words", code: unclosed},
		{name: "shift_jis in HTML", raw: "Content-Type: text/html\r\n\r\n<meta charset=shift_jis><p>\x93\xfa\x96\x7b</p>", want: "<meta charset=shift_jis><p>日本</p>", code: document.EmailDiagnosticCharsetMissing},
		{name: "windows-1251 in HTML", raw: "Content-Type: text/html\r\n\r\n<meta http-equiv=Content-Type content=\"text/html; charset=windows-1251\">\xec\xe8\xf0", want: "<meta http-equiv=Content-Type content=\"text/html; charset=windows-1251\">мир", code: document.EmailDiagnosticCharsetMissing},
		{name: "hz-gb-2312 in HTML", raw: "Content-Type: text/html\r\n\r\n<meta charset=hz-gb-2312><p>words</p>", want: "<meta charset=hz-gb-2312><p>words</p>", code: document.EmailDiagnosticCharsetUnsupported},
		{name: "outdated charset and a bad byte", raw: "Content-Type: text/html\r\n\r\n<meta charset=gb2312><p>café crème\xff</p>", want: "<meta charset=gb2312><p>café crèmeÿ</p>", code: charsetInvalid},
		{name: "outdated charset in UTF-8 HTML", raw: "Content-Type: text/html\r\n\r\n<meta charset=windows-1251><p>café</p>", want: "<meta charset=windows-1251><p>café</p>", code: document.EmailDiagnosticCharsetMissing},
		{name: "unquoted file name", raw: attached("filename=minutes of June.txt"), want: "words", file: "minutes of June.txt", code: invalidHeader},
		{name: "brackets in file name", raw: attached("filename=scan(2).txt"), want: "words", file: "scan(2).txt", code: invalidHeader},
		{name: "long file name", raw: attached("filename=\"" + longName + "\""), want: "words", file: strings.Repeat("長", 78) + ".txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := decodeFixture(t, tc.raw)
			inventory := result.Evidence.Inventory
			selected := inventory.Messages[0].SelectedBodyPath
			require.NotNil(t, selected)
			stream, err := result.OpenArtifact(t.Context(), *selected, "body_utf8")
			require.NoError(t, err)
			body, err := io.ReadAll(stream)
			require.NoError(t, errors.Join(err, stream.Close()))
			assert.Equal(t, tc.want, string(body))
			var codes []document.EmailDiagnosticCode
			if inventory.Termination != nil {
				codes = append(codes, inventory.Termination.Code)
			}
			for _, part := range inventory.Parts {
				for _, diagnostic := range slices.Concat(part.Diagnostics, part.Media.Diagnostics) {
					codes = append(codes, diagnostic.Code)
				}
			}
			if tc.code != "" {
				assert.Contains(t, codes, tc.code)
			}
			if tc.file != "" {
				assert.Equal(t, tc.file, inventory.Parts[len(inventory.Parts)-1].Filename.SafeName)
			}
		})
	}
}

func TestDecodeListsAttachmentWithoutItsSemicolon(t *testing.T) {
	result := decodeFixture(t, "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: application/octet-stream name=data.csv\r\n\r\na,b\r\n--m\r\nContent-Type: text/plain\r\n\r\nwords\r\n--m--\r\n")
	assert.Equal(t, "1.2", *result.Evidence.Inventory.Messages[0].SelectedBodyPath)
	attachments := document.EmailAttachmentParts(result.Evidence)
	require.Len(t, attachments, 1)
	assert.Equal(t, "data.csv", attachments[0].Filename.SafeName)
}

func TestDecodeKeepsNoDamagedPartWithoutAType(t *testing.T) {
	result := decodeFixture(t, "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\n\r\nwords\r\n--m\r\nContent-Type: image\r\nContent-Transfer-Encoding: base64\r\n\r\niVBORw0KGgo!AAAA\r\n--m--\r\n")
	part := result.Evidence.Inventory.Parts[2]
	assert.Equal(t, document.EmailDecodeFailed, part.DecodeState)
	assert.Nil(t, part.Payload)
}

func TestEnclosedAttachmentOwnsItsMessageBody(t *testing.T) {
	result := decodeFixture(t, "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nouter\r\n--m\r\nContent-Type: message/rfc822\r\nContent-Disposition: attachment; filename=forward.eml\r\n\r\nSubject: Forwarded\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<i>inner</i>\r\n--m--\r\n")
	require.Len(t, result.Evidence.Inventory.Messages, 2)
	outer, enclosed := result.Evidence.Inventory.Messages[0], result.Evidence.Inventory.Messages[1]
	require.Len(t, outer.Alternatives, 1)
	assert.Equal(t, "1.1", outer.Alternatives[0].PartPath)
	require.Len(t, enclosed.Alternatives, 1)
	assert.Equal(t, "1.2.1", enclosed.Alternatives[0].PartPath)
	require.NotNil(t, enclosed.SelectedBodyPath)
	assert.Equal(t, "1.2.1", *enclosed.SelectedBodyPath)
}

func TestMalformedHeaderOverflowReturnsCanonicalReceipt(t *testing.T) {
	raw := []byte(strings.Repeat("\rbad\r\n", 4097) + "\r\nbody")
	result := decodePublicFixture(t, raw)
	assert.Equal(t, document.EmailInventoryPartial, result.Evidence.Inventory.State)
	require.NotNil(t, result.Evidence.Inventory.Termination)
	assert.Equal(t, document.EmailDiagnosticHeaderFieldsLimit, result.Evidence.Inventory.Termination.Code)
}

func TestDecodeCompressedHeaderProducesCanonicalEvidence(t *testing.T) {
	result := decodePublicFixture(t, []byte("Subject: =?utf-8?B?YWJj?=\r\n\r\nbody"))
	field := result.Evidence.Inventory.Messages[0].Fields.Subject[0]
	assert.Equal(t, document.EmailInterpretationDecoded, field.State)
	require.NotNil(t, field.Text)
	assert.Equal(t, "abc", *field.Text)
}

func TestDecodeHeaderDisplayProductionLimitMatrix(t *testing.T) {
	const limit = 1 << 20
	for _, delta := range []int{-1, 0, 1} {
		t.Run(map[int]string{-1: "below", 0: "at", 1: "above"}[delta], func(t *testing.T) {
			first := strings.Repeat("a", limit/2)
			second := strings.Repeat("b", limit/2+delta)
			raw := []byte("Content-Type: multipart/mixed; boundary=b\r\n\r\n" +
				"--b\r\nContent-Type: message/rfc822\r\n\r\nSubject: " + first + "\r\nContent-Type: application/octet-stream\r\n\r\nx\r\n" +
				"--b\r\nContent-Type: message/rfc822\r\n\r\nSubject: " + second + "\r\nContent-Type: application/octet-stream\r\n\r\ny\r\n--b--\r\n")
			result := decodePublicFixture(t, raw)
			require.Len(t, result.Evidence.Inventory.Messages, 3)
			firstField := result.Evidence.Inventory.Messages[1].Fields.Subject[0]
			secondField := result.Evidence.Inventory.Messages[2].Fields.Subject[0]
			assert.Equal(t, document.EmailInterpretationDecoded, firstField.State)
			if delta <= 0 {
				assert.Equal(t, document.EmailInterpretationDecoded, secondField.State)
				require.NotNil(t, secondField.Text)
				assert.Len(t, *secondField.Text, limit/2+delta)
			} else {
				assert.Equal(t, document.EmailInterpretationUnsupported, secondField.State)
				assert.Nil(t, secondField.Text)
				require.Len(t, result.Evidence.Inventory.Messages[2].Diagnostics, 1)
				assert.Equal(t, document.EmailDiagnosticHeaderDisplayLimit, result.Evidence.Inventory.Messages[2].Diagnostics[0].Code)
			}
		})
	}
}

func TestDecodeMalformedPartHeadersRemainPartial(t *testing.T) {
	raw := []byte("Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\n" + strings.Repeat("bad\r\n", 4095) + "Content-Type: invalid@type\r\n\r\nbody\r\n--b--\r\n")
	result := decodePublicFixture(t, raw)
	assert.Equal(t, document.EmailInventoryPartial, result.Evidence.Inventory.State)
	require.NotNil(t, result.Evidence.Inventory.Termination)
	assert.Equal(t, document.EmailDiagnosticBoundaryInvalid, result.Evidence.Inventory.Termination.Code)
	require.Len(t, result.Evidence.Inventory.Parts, 1)
}

func decodePublicFixture(t *testing.T, raw []byte) *Result {
	t.Helper()
	sum := sha256.Sum256(raw)
	result, err := Decode(t.Context(), hex.EncodeToString(sum[:]), int64(len(raw)), bytes.NewReader(raw), canonicalTempDir(t))
	require.NoError(t, err)
	require.NotNil(t, result)
	t.Cleanup(func() { require.NoError(t, result.Close()) })
	_, _, err = document.MarshalEmailV1(result.Evidence)
	require.NoError(t, err)
	return result
}

func TestDecodeDoesNotSelectAttachmentOrEncryptedDescendants(t *testing.T) {
	tests := []struct {
		name, raw, selected string
	}{
		{"attachment container", "Content-Type: multipart/mixed; boundary=o\r\n\r\n--o\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nouter\r\n--o\r\nContent-Type: multipart/alternative; boundary=i\r\nContent-Disposition: attachment\r\n\r\n--i\r\nContent-Type: text/html; charset=utf-8\r\n\r\nattachment\r\n--i--\r\n--o--\r\n", "1.1"},
		{"encrypted container", "Content-Type: multipart/encrypted; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nciphertext\r\n--b--\r\n", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := decodeFixture(t, test.raw)
			message := result.Evidence.Inventory.Messages[0]
			if test.selected == "" {
				assert.Nil(t, message.SelectedBodyPath)
				assert.Empty(t, message.Alternatives)
			} else {
				require.NotNil(t, message.SelectedBodyPath)
				assert.Equal(t, test.selected, *message.SelectedBodyPath)
				assert.Len(t, message.Alternatives, 1)
			}
		})
	}
}

func TestDecodeHeaderLimitReturnsCanonicalPartialEvidence(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  []byte
		code document.EmailDiagnosticCode
		lim  int64
	}{
		{"bytes", []byte("X: " + strings.Repeat("a", 1<<20) + "\r\n\r\nbody"), document.EmailDiagnosticHeaderBytesLimit, 1 << 20},
		{"fields", []byte(strings.Repeat("X: a\r\n", 4097) + "\r\nbody"), document.EmailDiagnosticHeaderFieldsLimit, 4096},
	} {
		t.Run(test.name, func(t *testing.T) {
			sum := sha256.Sum256(test.raw)
			result, err := Decode(t.Context(), hex.EncodeToString(sum[:]), int64(len(test.raw)), bytes.NewReader(test.raw), canonicalTempDir(t))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, result.Close()) })
			require.Equal(t, document.EmailInventoryPartial, result.Evidence.Inventory.State)
			assert.Equal(t, document.EmailVerificationVerified, result.Evidence.Source.Verification)
			assert.Empty(t, result.Evidence.Inventory.Parts)
			assert.Empty(t, result.Evidence.Inventory.Messages)
			require.NotNil(t, result.Evidence.Inventory.Termination)
			assert.Equal(t, test.code, result.Evidence.Inventory.Termination.Code)
			assert.Equal(t, "1", *result.Evidence.Inventory.Termination.Path)
			assert.Equal(t, test.lim, *result.Evidence.Inventory.Termination.Limit)
			assert.Equal(t, test.lim+1, *result.Evidence.Inventory.Termination.Observed)
			_, _, err = document.MarshalEmailV1(result.Evidence)
			require.NoError(t, err)
		})
	}
}

func TestDecodeHeaderProductionBoundaryAtAndBelow(t *testing.T) {
	for _, delta := range []int{-1, 0} {
		t.Run("bytes/"+map[int]string{-1: "below", 0: "at"}[delta], func(t *testing.T) {
			const suffix = "\r\n\r\n"
			want := (1 << 20) + delta
			raw := []byte("X: " + strings.Repeat("a", want-len("X: ")-len(suffix)) + suffix + "body")
			result := decodeBytes(t, raw)
			assert.Equal(t, document.EmailInventoryComplete, result.Evidence.Inventory.State)
			assert.Equal(t, int64(want), result.Evidence.Inventory.Parts[0].HeaderBlock.Size)
		})
		t.Run("fields/"+map[int]string{-1: "below", 0: "at"}[delta], func(t *testing.T) {
			want := 4096 + delta
			raw := []byte(strings.Repeat("X: a\r\n", want) + "\r\nbody")
			result := decodeBytes(t, raw)
			assert.Equal(t, document.EmailInventoryComplete, result.Evidence.Inventory.State)
			assert.Len(t, result.Evidence.Inventory.Parts[0].Headers, want)
		})
	}
}

func decodeBytes(t *testing.T, raw []byte) *Result {
	t.Helper()
	sum := sha256.Sum256(raw)
	result, err := Decode(t.Context(), hex.EncodeToString(sum[:]), int64(len(raw)), bytes.NewReader(raw), canonicalTempDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, result.Close()) })
	return result
}

func TestDecodeInvalidUTF8HeaderRetainsRawEvidence(t *testing.T) {
	raw := []byte("Subject: bad\xff\r\n\r\nbody")
	sum := sha256.Sum256(raw)
	result, err := Decode(t.Context(), hex.EncodeToString(sum[:]), int64(len(raw)), bytes.NewReader(raw), canonicalTempDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, result.Close()) })
	field := result.Evidence.Inventory.Messages[0].Fields.Subject[0]
	assert.Equal(t, document.EmailInterpretationInvalid, field.State)
	assert.Nil(t, field.Text)
	stream, err := result.OpenArtifact(t.Context(), "1", "raw_headers")
	require.NoError(t, err)
	retained, err := io.ReadAll(stream)
	require.NoError(t, errors.Join(err, stream.Close()))
	assert.Equal(t, raw[:bytes.Index(raw, []byte("\r\n\r\n"))+4], retained)
}

func TestMultipartCancellationPropagates(t *testing.T) {
	dir, err := createSpool(canonicalTempDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dir.cleanup()) })
	require.NoError(t, dir.root.WriteFile("input", []byte("--b\r\nX: y\r\n\r\nbody\r\n--b--\r\n"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	d := &decoder{ctx: ctx, limits: Recipe().Limits, spool: dir}
	err = d.parseMultipart("1", 1, "1", "input", "b")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, d.termination)
}

func TestMalformedLongDelimiterRemainsCanonicalPartial(t *testing.T) {
	result := decodeFixture(t, "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\n\r\nfirst\r\n--b"+strings.Repeat(" ", 8192)+"invalid\r\n")
	require.Equal(t, document.EmailInventoryPartial, result.Evidence.Inventory.State)
	require.NotNil(t, result.Evidence.Inventory.Termination)
	require.Equal(t, document.EmailDiagnosticCode("boundary_invalid"), result.Evidence.Inventory.Termination.Code)
}

func TestDecodeMultipartRetainsExactHeadersAndTransferBytes(t *testing.T) {
	for _, test := range []struct{ newline, boundary string }{{"\n", "b"}, {"\r\n", "b"}, {"\r\n", "b "}} {
		newline, boundary := test.newline, test.boundary
		header := "x-Custom: one" + newline + "\tfolded" + newline + "X-CUSTOM: two" + newline +
			"Content-Type: application/octet-stream" + newline + "Content-Transfer-Encoding: base64" + newline + newline
		raw := "Content-Type: multipart/mixed; boundary=\"" + boundary + "\"" + newline + newline + "preamble" + newline +
			"--" + boundary + newline + header + "YQBi" + newline + "--" + boundary + newline + newline + "second" + newline + "--" + boundary + "--"
		result := decodeFixture(t, raw)
		require.Equal(t, document.EmailInventoryComplete, result.Evidence.Inventory.State)
		require.Len(t, result.Evidence.Inventory.Parts, 3)
		for role, want := range map[string]string{"raw_headers": header, "decoded_payload": "a\x00b"} {
			reader, err := result.OpenArtifact(t.Context(), "1.1", role)
			require.NoError(t, err)
			got, readErr := io.ReadAll(reader)
			require.NoError(t, errors.Join(readErr, reader.Close()))
			assert.Equal(t, want, string(got))
		}
		headers := result.Evidence.Inventory.Parts[1].Headers
		require.Len(t, headers, 4)
		assert.Equal(t, "x-custom", *headers[0].Name)
		assert.Equal(t, "x-custom", *headers[1].Name)
		assert.Equal(t, int64(len("x-Custom: one"+newline+"\tfolded"+newline)), headers[1].Offset)
	}
}

func TestDecodeUnsupportedMultipartLinesKeepVerifiedPartialInventory(t *testing.T) {
	for _, body := range []string{
		strings.Repeat("x", 5000) + "\r\n--b--\r\n",
		"--b" + strings.Repeat(" ", 5000) + "\r\n\r\nbody\r\n--b--\r\n",
		"--b\r\nmalformed header\r\n\r\nbody\r\n--b--\r\n",
	} {
		result := decodeFixture(t, "Content-Type: multipart/mixed; boundary=b\r\n\r\n"+body)
		assert.Equal(t, document.EmailVerificationVerified, result.Evidence.Source.Verification)
		require.Equal(t, document.EmailInventoryPartial, result.Evidence.Inventory.State)
		require.NotNil(t, result.Evidence.Inventory.Termination)
		assert.Equal(t, document.EmailDiagnosticBoundaryInvalid, result.Evidence.Inventory.Termination.Code)
		reader, err := result.OpenArtifact(t.Context(), "1", "decoded_payload")
		require.NoError(t, err)
		got, readErr := io.ReadAll(reader)
		require.NoError(t, errors.Join(readErr, reader.Close()))
		assert.Equal(t, body, string(got))
	}
}

func TestDecodeTruncatedMultipartNeverClaimsCompleteInventory(t *testing.T) {
	for _, body := range []string{"", "preamble", "preamble\r\n", "--b\r\n", "--b\r\nX: y\r\n", "--b\r\n--b--", "--b\r\n\r\nbody\r\n--b\r\nX: y\r\n"} {
		result := decodeFixture(t, "Content-Type: multipart/mixed; boundary=b\r\n\r\n"+body)
		require.Equal(t, document.EmailInventoryPartial, result.Evidence.Inventory.State, "body %q", body)
		require.NotNil(t, result.Evidence.Inventory.Termination)
		if body == "--b\r\n--b--" {
			assert.Equal(t, document.EmailDiagnosticBoundaryInvalid, result.Evidence.Inventory.Termination.Code)
		} else {
			assert.Equal(t, document.EmailDiagnosticBoundaryUnclosed, result.Evidence.Inventory.Termination.Code, "body %q", body)
		}
	}
}

func TestDecodeMultipartUsesDelimiterLineEndings(t *testing.T) {
	for _, body := range []string{
		"--b\r\r\n--b--\r\n",
		"--b\r\n\r\nbody\n--b\nstill body\r\n--b--\r\n",
	} {
		result := decodeFixture(t, "Content-Type: multipart/mixed; boundary=b\r\n\r\n"+body)
		assert.Equal(t, document.EmailInventoryComplete, result.Evidence.Inventory.State)
	}
}
