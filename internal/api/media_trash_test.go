package api_test

import (
	"encoding/json/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
)

// Trashing a recording must take its imported words out of search and folders,
// and restoring the recording must bring them back.
func TestTrashedRecordingTextLeavesSearch(t *testing.T) {
	t.Parallel()
	var worker renditionTestWorker
	ts, catalog := newTestServer(t, configureLoomManualTestService(t, &worker))
	c := daemonconn.New(ts.URL, testAPIKey)
	receipt := submitTestRecording(t, c, "call.wav", "call")
	const body = "the quenchwood account number\n"
	_, err := c.ImportMediaArtifact(t.Context(), receipt.SourceID, api.MediaArtifactMetadata{
		OperationID: uuid.New().String(), OccurrenceID: receipt.OccurrenceID, Kind: "transcript",
		Filename: "call.txt", MediaType: "text/plain",
		SHA256: processingTestHash(body), ByteLength: int64(len(body)),
	}, strings.NewReader(body))
	require.NoError(t, err)
	require.NoError(t, catalog.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: processingTestHash(body), Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: body,
	}))
	version, err := catalog.ContentVersionByID(t.Context(), receipt.ContentVersionID)
	require.NoError(t, err)

	requireHits := func(want int) {
		t.Helper()
		response, raw := get(t, ts, "/api/v1/search?q=quenchwood&limit=10", nil)
		require.Equal(t, http.StatusOK, response.StatusCode, raw)
		var page struct {
			Hits []struct{} `json:"hits"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &page))
		require.Len(t, page.Hits, want, raw)
	}
	change := func(action string) {
		t.Helper()
		node, err := catalog.NodeByID(t.Context(), version.NodeID)
		require.NoError(t, err)
		response, raw := do(t, ts, http.MethodPost, "/api/v1/nodes/"+strconv.FormatInt(node.ID, 10)+"/"+action,
			map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(node.Revision, 10))}, nil)
		require.Equal(t, http.StatusOK, response.StatusCode, raw)
	}
	requireHits(1)
	change("trash")
	requireHits(0)
	change("restore")
	requireHits(1)
}
