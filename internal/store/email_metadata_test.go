package store

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestEmailMetadataRoundTripAndTamper(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	f := newEmailFixture(t, s, "source.eml")
	v, err := s.PublishEmailGeneration(t.Context(), f.publication)
	require.NoError(t, err)
	out := exportMetadata(t, s)
	require.Contains(t, string(out), `"type":"email_generation"`)
	require.Contains(t, string(out), `"type":"email_part_artifact"`)
	require.Contains(t, string(out), `"type":"email_attachment"`)
	require.Contains(t, string(out), `"type":"email_head"`)
	restored := restoreMetadata(t, out)
	got, err := restored.EmailMetadata(t.Context(), v.Version.ID)
	require.NoError(t, err)
	require.Equal(t, v, got)
	again := exportMetadata(t, restored)
	require.Equal(t, string(out), string(again))
	for _, tc := range []string{"checksum", "part", "timestamp", "unknown"} {
		t.Run(tc, func(t *testing.T) {
			lines := strings.Split(string(out), "\n")
			for i, line := range lines {
				if strings.Contains(line, `"type":"email_generation"`) {
					switch tc {
					case "checksum":
						lines[i] = strings.Replace(line, v.Generation.Checksum, fakeHash("e1"), 1)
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
			target := newTestStore(t)
			require.Error(t, target.ImportMetadata(t.Context(), strings.NewReader(strings.Join(lines, "\n"))))
			require.Equal(t, []int{0, 0, 0, 0, 0, 0}, emailTableCounts(t, target))
		})
	}
	mustExec(t, s.DB, `UPDATE email_generations SET checksum=?`, fakeHash("e2"))
	require.Error(t, s.ValidateMetadata(t.Context()))
	require.Error(t, s.ExportMetadata(t.Context(), &bytes.Buffer{}))
}

func TestEmailMetadataValidatesUnattachedGeneration(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	f := newEmailFixture(t, s, "source.eml")
	_, err := s.PublishEmailGeneration(t.Context(), f.publication)
	require.NoError(t, err)
	for _, table := range []string{"email_heads", "email_body_results", "email_attachments"} {
		mustExec(t, s.DB, "DELETE FROM "+table)
	}
	require.NoError(t, s.ValidateMetadata(t.Context()))
	mustExec(t, s.DB, `UPDATE email_generations SET checksum=?`, fakeHash("e2"))
	require.ErrorIs(t, s.ValidateMetadata(t.Context()), processingstore.ErrEmailCorrupt)
}
