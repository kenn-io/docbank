package api_test

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
)

func TestPeopleRebuildRoutesReplayAndCoverage(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	response, raw := get(t, ts, "/api/v1/people/coverage", nil)
	coverage := decodeReply[api.PeopleCoverage](t, http.StatusOK, response, raw)
	require.Equal(t, document.PersonResolverFingerprint(), coverage.ResolverFingerprint)

	const operationID = "10000000-0000-4000-8000-000000000011"
	body := map[string]any{"operation_id": operationID}

	response, raw = do(t, ts, http.MethodPost, "/api/v1/people/rebuilds", nil, body)
	first := decodeReply[api.PeopleBuild](t, http.StatusAccepted, response, raw)
	require.Equal(t, operationID, first.OperationID)
	require.Equal(t, "running", first.State)

	response, raw = do(t, ts, http.MethodPost, "/api/v1/people/rebuilds", nil, body)
	replay := decodeReply[api.PeopleBuild](t, http.StatusAccepted, response, raw)
	require.Equal(t, first, replay)

	response, raw = get(t, ts, "/api/v1/people/rebuilds/"+operationID, nil)
	status := decodeReply[api.PeopleBuild](t, http.StatusOK, response, raw)
	require.Equal(t, replay, status)

	response, raw = get(t, ts, "/api/v1/people/coverage", nil)
	require.Equal(t, http.StatusOK, response.StatusCode, raw)
	require.NoError(t, json.Unmarshal([]byte(raw), &coverage))
	require.Equal(t, int64(0), coverage.Published+coverage.Pending+coverage.Failed+coverage.Unavailable)
}
