package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
)

func TestMediaCLIKeepsPrivateReferencesOutOfArguments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reference")
	require.NoError(t, os.WriteFile(path, []byte("https://recordings.invalid/private?token=secret\n"), 0o600))
	value, err := readPrivateReference(path)
	require.NoError(t, err)
	require.Contains(t, value, "secret")
	for _, command := range []*cobra.Command{mediaSubmitCmd, mediaAcquisitionPlanCmd} {
		require.Nil(t, command.Flags().Lookup("url"))
		require.NotNil(t, command.Flags().Lookup("reference-file"))
	}
	require.Empty(t, mediaSubmitFilename(""))
	require.Equal(t, "recording.wav", mediaSubmitFilename(filepath.Join("private", "recording.wav")))
}

func TestOpenMediaUploadUsesFixedMediaTypes(t *testing.T) {
	for extension, want := range map[string]string{
		".mp4": "video/mp4", ".srt": "application/x-subrip", ".wav": "audio/wav",
		".m4a": "audio/mp4", ".mp3": "audio/mpeg", ".txt": "text/plain; charset=utf-8",
	} {
		t.Run(extension, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "upload"+extension)
			require.NoError(t, os.WriteFile(path, []byte("synthetic"), 0o600))
			file, metadata, err := openMediaUpload(path)
			require.NoError(t, err)
			require.NoError(t, file.Close())
			require.Equal(t, want, metadata.MediaType)
		})
	}
}

func TestMediaOperationCLIRequiresOneUUID(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	_, err := runCLI(t, "media", "operation")
	require.ErrorContains(t, err, "accepts 1 arg(s)")
	// Argument validation fails before RunE starts, so main maps it to a usage exit.
	require.Equal(t, exitUsage, commandExitCode(err, false))

	_, err = runCLI(t, "media", "operation", "not-a-uuid")
	require.ErrorContains(t, err, "operation ID must be a UUID")
	require.Equal(t, exitUsage, commandExitCode(err, true))
}

func TestMediaTranscriptCLIRequiresStableVersionFlags(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	for _, flags := range [][]string{
		{"--source-version-id", "version"},
		{"--content-version-id", "00000000-0000-4000-8000-000000000001"},
	} {
		_, err := runCLI(t, append([]string{"media", "transcript", "source"}, flags...)...)
		exit, ok := errors.AsType[*exitError](err)
		require.True(t, ok, "missing version flag must be a usage error: %v", err)
		require.Equal(t, exitUsage, exit.code)
	}
}

func TestMediaImportText(t *testing.T) {
	setupVaultHome(t)
	dir := t.TempDir()
	scan := filepath.Join(dir, "scan.pdf")
	text := filepath.Join(dir, "lease.txt")
	require.NoError(t, os.WriteFile(scan, []byte("%PDF-1.4 synthetic scan"), 0600))
	require.NoError(t, os.WriteFile(text, []byte("Pet deposit"), 0600))
	_, err := runCLI(t, "add", scan, "--dest", "/")
	require.NoError(t, err)
	out, err := runCLI(t, "media", "import-text", "/scan.pdf", "--file", text, "--provider", "claude")
	require.NoError(t, err, out)
	require.Contains(t, out, "attachment_id")
	require.Contains(t, out, "version_id")
	for _, flags := range [][]string{nil, {"--profile", "supplied.text"}} {
		window, err := runCLI(t, append([]string{"rendition", "window", "/scan.pdf"}, flags...)...)
		require.NoError(t, err, window)
		require.Contains(t, window, `profile: "supplied.text"`)
		require.Contains(t, window, "Pet deposit")
	}
	for _, flags := range [][]string{{"--provider", "claude"}, {"--file", text}} {
		_, err = runCLI(t, append([]string{"media", "import-text", "/scan.pdf"}, flags...)...)
		require.ErrorContains(t, err, "requires --file and --provider")
	}
	require.NoError(t, os.WriteFile(text, []byte{0xff}, 0600))
	_, err = runCLI(t, "media", "import-text", "/scan.pdf", "--file", text, "--provider", "claude")
	require.ErrorContains(t, err, "UTF-8")
}

func TestImportedTextWindowWithConfiguredSuppliedTextReader(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	cfg := newReportRenditionFixture(t).config
	cfg.ProcessingProfiles["supplied-text"] = cfg.ProcessingProfiles["archive"]
	delete(cfg.ProcessingProfiles, "archive")
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
	startTestDaemon(t, root)
	scan := writeSourceFile(t, "lease.pdf", "%PDF-1.4 synthetic scan")
	text := writeSourceFile(t, "lease.txt", "Pet deposit")
	_, err := runCLI(t, "add", scan, "--dest", "/")
	require.NoError(t, err)
	_, err = runCLI(t, "media", "import-text", "/lease.pdf", "--file", text, "--provider", "scanner")
	require.NoError(t, err)
	window, err := runCLI(t, "rendition", "window", "/lease.pdf")
	require.NoError(t, err)
	require.Contains(t, window, `profile: "`+processing.SuppliedDocumentProfileName+`"`)
	pinned, err := runCLI(t, "rendition", "window", "/lease.pdf", "--profile", processing.SuppliedDocumentProfileName)
	require.NoError(t, err)
	require.Equal(t, window, pinned)
}
