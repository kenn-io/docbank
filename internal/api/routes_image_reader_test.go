package api_test

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

func TestUnavailablePDFReaderPlan(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, func(d *api.Deps) {
		d.ImageReaderSource = api.ImageReaderSource{Manager: "Example", Provider: "Provider", Model: "model"}
	})
	resp, body := do(t, ts, http.MethodPost, "/api/v1/processing/image-reader/pdf/plans", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var plan api.ImageReaderPlan
	require.NoError(t, json.Unmarshal([]byte(body), &plan))
	require.Empty(t, plan.Provider)
	require.Empty(t, plan.Model)
}
