package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/pdfproduction"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func TestRedactionPackageVerifyOffline(t *testing.T) {
	if runRedactionVerificationInSubprocess(t) {
		return
	}
	// Run completely offline against a nonexistent DOCBANK_HOME to prove no daemon starts.
	absentHome := filepath.Join(t.TempDir(), "no-vault-home")
	t.Setenv("DOCBANK_HOME", absentHome)

	f := newRedactionVerifyFixture(t)
	ns := store.BatesNamespace{NamespaceID: uuid.New().String(), Prefix: "VERIFY", Padding: 6}

	buildNumbered := func(start int64, scenario string) (processing.RecipientPackageDocument, []byte, []byte, daemonconn.RecipientPackageInput) {
		t.Helper()
		recipe, err := processing.BuildNumberedRecipe(uuid.New(), ns, start, f.review)
		require.NoError(t, err)
		presentation, err := recipe.Presentation()
		require.NoError(t, err)
		pdf := redactionVerifyPDF(t, f.review, presentation, scenario)
		labels := recipe.Labels()
		allocationID := uuid.New().String()
		text := []byte("[REDACTED] KEEP SECRET\f")
		doc := processing.RecipientPackageDocument{
			DocumentID:             labels[0],
			AllocationID:           allocationID,
			NamespaceID:            ns.NamespaceID,
			ArtifactManifestSHA256: redactionPDFHash([]byte("manifest-" + allocationID)),
			RecipeSHA256:           redactionPDFHash([]byte("recipe-" + allocationID)),
			ReviewSHA256:           f.review.SHA256,
			PageCount:              1,
			Labels:                 labels,
			PDF:                    processing.RecipientPackageFile{Size: int64(len(pdf)), SHA256: redactionPDFHash(pdf)},
			Text:                   processing.RecipientPackageFile{Size: int64(len(text)), SHA256: redactionPDFHash(text)},
		}
		input := daemonconn.RecipientPackageInput{
			AllocationID: allocationID,
			Preparation:  f.args[2],
			Masks:        f.args[3],
			Review:       f.args[4],
		}
		return doc, pdf, text, input
	}

	writeArchive := func(docs []processing.RecipientPackageDocument, pdfs, texts [][]byte) string {
		t.Helper()
		for i := range docs {
			docs[i].Ordinal = i + 1
			docs[i].PDF.Path = "VOL001/PDF/" + formatOrdinal(i+1) + ".pdf"
			docs[i].Text.Path = "VOL001/TEXT/" + formatOrdinal(i+1) + ".txt"
		}
		path := filepath.Join(t.TempDir(), "recipient.zip")
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		_, err = processing.WriteRecipientPackage(t.Context(), file, docs, func(_ context.Context, i int) (io.ReadCloser, []byte, error) {
			return io.NopCloser(bytes.NewReader(pdfs[i])), texts[i], nil
		})
		require.NoError(t, err)
		require.NoError(t, file.Close())
		return path
	}

	writeSelection := func(inputs []daemonconn.RecipientPackageInput) string {
		t.Helper()
		raw, err := json.Marshal(daemonconn.RecipientSelection{
			Contract:  "native-pdf-recipient-selection/v1",
			Documents: inputs,
		})
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "selection.json")
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		return path
	}

	runVerify := func(args ...string) (string, error) {
		cmd := newRedactionPackageCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"verify"}, args...))
		err := cmd.ExecuteContext(t.Context())
		return out.String(), err
	}

	doc1, pdf1, text1, input1 := buildNumbered(10, "valid")
	doc2, pdf2, text2, input2 := buildNumbered(20, "valid")
	validZIP := writeArchive([]processing.RecipientPackageDocument{doc2, doc1}, [][]byte{pdf2, pdf1}, [][]byte{text2, text1})
	selectionPath := writeSelection([]daemonconn.RecipientPackageInput{input2, input1})

	// 1. Structural offline check without --selection (JSON + plain text).
	jsonOut, err := runVerify(validZIP, "--json")
	require.NoError(t, err)
	var structural recipientPackageVerification
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &structural))
	require.Equal(t, "package_structure_and_hashes", structural.Verification)
	require.Equal(t, 2, structural.Receipt.DocumentCount)
	require.Equal(t, 2, structural.Receipt.PageCount)
	require.Equal(t, doc2.AllocationID, structural.Receipt.Documents[0].AllocationID)
	require.Equal(t, doc1.AllocationID, structural.Receipt.Documents[1].AllocationID)

	plainOut, err := runVerify(validZIP)
	require.NoError(t, err)
	require.Contains(t, plainOut, "Package structure, hashes, load files, and mapping match receipt.json.")
	require.Contains(t, plainOut, "1. VERIFY000020 (1 page, VOL001/PDF/000001.pdf)")
	require.Contains(t, plainOut, "2. VERIFY000010 (1 page, VOL001/PDF/000002.pdf)")

	// 2. Full offline PDF mask, text, and Bates label verification with --selection.
	fullJSON, err := runVerify(validZIP, "--selection", selectionPath, "--json")
	require.NoError(t, err)
	var full recipientPackageVerification
	require.NoError(t, json.Unmarshal([]byte(fullJSON), &full))
	require.Equal(t, "masks_text_and_numbers", full.Verification)
	require.Equal(t, structural.SHA256, full.SHA256)
	require.Equal(t, structural.ReceiptSHA256, full.ReceiptSHA256)

	fullPlain, err := runVerify(validZIP, "--selection", selectionPath)
	require.NoError(t, err)
	require.Contains(t, fullPlain, "PDF masks and reviewed text match the supplied reviews; visible numbers and load files match receipt.json.")

	// Explicit empty --selection must fail closed instead of silently running structural-only checks.
	_, err = runVerify(validZIP, "--selection=")
	require.Error(t, err)
	require.Equal(t, exitUsage, commandExitCode(err, true))

	// Prove offline verification never touched or created DOCBANK_HOME.
	_, statErr := os.Stat(absentHome)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	// 3. Reversed selection order must fail closed (never silently reorder).
	swappedSelection := writeSelection([]daemonconn.RecipientPackageInput{input1, input2})
	_, err = runVerify(validZIP, "--selection", swappedSelection)
	require.ErrorIs(t, err, processing.ErrRedactionReviewChanged)
	require.Equal(t, exitStale, commandExitCode(err, true))

	// 4. Selection with wrong document count fails closed.
	shortSelection := writeSelection([]daemonconn.RecipientPackageInput{input2})
	_, err = runVerify(validZIP, "--selection", shortSelection)
	require.ErrorIs(t, err, processing.ErrRedactionReviewChanged)
	require.Equal(t, exitStale, commandExitCode(err, true))

	// 5. A structurally valid ZIP whose second PDF has a wrong visible Bates number
	// passes structural checks (hashes match receipt) but fails --selection with exitIntegrity.
	badDoc, badPDF, badText, badInput := buildNumbered(30, "wrong visible number")
	badNumberZIP := writeArchive([]processing.RecipientPackageDocument{doc1, badDoc}, [][]byte{pdf1, badPDF}, [][]byte{text1, badText})
	badNumberSelection := writeSelection([]daemonconn.RecipientPackageInput{input1, badInput})
	_, err = runVerify(badNumberZIP)
	require.NoError(t, err)
	_, err = runVerify(badNumberZIP, "--selection", badNumberSelection)
	require.ErrorIs(t, err, pdfproduction.ErrPDFIntegrity)
	require.Equal(t, exitIntegrity, commandExitCode(err, true))

	// 6. Tampered archive bytes fail structural verification with exitIntegrity.
	tamperedBytes, err := os.ReadFile(validZIP)
	require.NoError(t, err)
	tamperedBytes[len(tamperedBytes)/3] ^= 0xff
	tamperedZIP := filepath.Join(t.TempDir(), "tampered.zip")
	require.NoError(t, os.WriteFile(tamperedZIP, tamperedBytes, 0o600))
	_, err = runVerify(tamperedZIP)
	require.ErrorIs(t, err, processing.ErrRecipientPackageIntegrity)
	require.Equal(t, exitIntegrity, commandExitCode(err, true))

	// 7. Non-regular path (directory) fails with usage error.
	_, err = runVerify(t.TempDir())
	require.Error(t, err)
	require.Equal(t, exitUsage, commandExitCode(err, true))
}

func formatOrdinal(n int) string {
	const digits = "0123456789"
	buf := [6]byte{'0', '0', '0', '0', '0', '0'}
	for i := 5; i >= 0 && n > 0; i-- {
		buf[i] = digits[n%10]
		n /= 10
	}
	return string(buf[:])
}
