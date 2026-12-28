package peoplestore_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestEmailMetadataRoundTripAndTamper(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	f := storetest.NewEmailFixture(t, s, "source.eml")
	v, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	out := storetest.ExportMetadata(t, s)
	require.Contains(t, string(out), `"type":"email_generation"`)
	require.Contains(t, string(out), `"type":"email_part_artifact"`)
	require.Contains(t, string(out), `"type":"email_attachment"`)
	require.Contains(t, string(out), `"type":"email_head"`)
	restored := storetest.RestoreMetadata(t, out)
	got, err := restored.EmailMetadata(t.Context(), v.Version.ID)
	require.NoError(t, err)
	require.Equal(t, v, got)
	again := storetest.ExportMetadata(t, restored)
	require.Equal(t, string(out), string(again))
	for _, tc := range []string{"checksum", "part", "timestamp", "unknown"} {
		t.Run(tc, func(t *testing.T) {
			lines := strings.Split(string(out), "\n")
			for i, line := range lines {
				if strings.Contains(line, `"type":"email_generation"`) {
					switch tc {
					case "checksum":
						lines[i] = strings.Replace(line, v.Generation.Checksum, storetest.FakeHash("e1"), 1)
					case "timestamp":
						lines[i] = strings.Replace(line, v.Generation.CreatedAt, "invalid", 1)
					case "unknown":
						lines[i] = strings.TrimSuffix(line, "}") + `,"unknown":true}`
					}
				}
				if tc == "part" && strings.Contains(line, `"type":"email_part_artifact"`) {
					lines[i] = ""
					break
				}
			}
			target := storetest.New(t)
			require.Error(t, target.ImportMetadata(t.Context(), strings.NewReader(strings.Join(lines, "\n"))))
			require.Equal(t, []int{0, 0, 0, 0, 0, 0}, emailTableCounts(t, target))
		})
	}
	storetest.MustExec(t, s.DB, `UPDATE email_generations SET checksum=?`, storetest.FakeHash("e2"))
	require.Error(t, s.ValidateMetadata(t.Context()))
	require.Error(t, s.ExportMetadata(t.Context(), &bytes.Buffer{}))
}

func TestEmailMetadataValidatesUnattachedGeneration(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	f := storetest.NewEmailFixture(t, s, "source.eml")
	_, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	for _, table := range []string{"email_heads", "email_body_results", "email_attachments"} {
		storetest.MustExec(t, s.DB, "DELETE FROM "+table)
	}
	require.NoError(t, s.ValidateMetadata(t.Context()))
	storetest.MustExec(t, s.DB, `UPDATE email_generations SET checksum=?`, storetest.FakeHash("e2"))
	require.ErrorIs(t, s.ValidateMetadata(t.Context()), processingstore.ErrEmailCorrupt)
}
