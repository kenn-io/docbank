package api_test

import (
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
	plan := doJSON[api.ImageReaderPlan](t, ts, http.MethodPost, "/api/v1/processing/image-reader/pdf/plans", nil, nil, http.StatusOK)
	require.Empty(t, plan.Provider)
	require.Empty(t, plan.Model)
}
