package api_test

import (
	"archive/zip"
	"bytes"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/report"
)

func TestTermReportOptionalProfile(t *testing.T) {
	t.Parallel()
	for _, multiple := range []bool{false, true} {
		name := "sole profile"
		if multiple {
			name = "multiple profiles"
		}
		t.Run(name, func(t *testing.T) {
			var cfg config.Config
			ts, s := newTestServer(t, func(d *api.Deps) {
				renditionTextConfig(d)
				if multiple {
					second := d.Cfg.ProcessingProfiles["archive"]
					second.MaxDocumentChars = 90000
					d.Cfg.ProcessingProfiles["second"] = second
				}
				cfg = d.Cfg
			})
			hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("%PDF-1.4 synthetic source"))
			require.NoError(t, err)
			node, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.pdf", hash, size, "application/pdf")
			require.NoError(t, err)
			publishRenditionTextFixture(t, s, cfg, node)
			request := report.Request{Version: 1, AllDocuments: true, Timezone: "UTC", CoverageMode: "available_only",
				Terms: []report.Term{{Number: 1, Expression: "alpha", Syntax: "simple",
					Dates: report.DateRange{Start: "2020-01-01", End: "2030-12-31"}}}}
			for _, profile := range []string{"", "archive"} {
				request.Profile = profile
				response, body := do(t, ts, http.MethodPost, "/api/v1/search-exports", nil, request)
				require.Equal(t, http.StatusOK, response.StatusCode, body)
				var summary report.Summary
				require.NoError(t, json.Unmarshal([]byte(body), &summary))
				require.Equal(t, "complete", summary.State)
				require.Len(t, summary.Counts, 1)
				require.Equal(t, int64(1), summary.Counts[0].Hits)
				require.Zero(t, summary.Coverage.MissingText)
			}

			request.Profile = ""
			request.Terms[0].Syntax = "advanced"
			request.Terms[0].Expression = "alpha AND text_coverage:complete"
			response, body := do(t, ts, http.MethodPost, "/api/v1/search-exports", nil, request)
			if multiple {
				require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
				require.Contains(t, body, "invalid_profile")
			} else {
				require.Equal(t, http.StatusOK, response.StatusCode, body)
			}
		})
	}
}

func TestTermReportSkipsPhotoReaderForDefaultCoverage(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, func(d *api.Deps) {
		withReader, err := d.Cfg.WithImageReader(config.ImageReaderConfig{Manager: "Example", Provider: "Provider", Model: "synthetic", Endpoint: "http://127.0.0.1:4100", CredentialEnv: "READER_KEY"})
		require.NoError(t, err)
		d.Cfg, err = withReader.WithPDFReader(config.ImageReaderProfile)
		require.NoError(t, err)
	})
	createFileWithContent(t, ts, s, "/synthetic-alpha.txt", "synthetic alpha")
	request := report.Request{Version: 1, AllDocuments: true, Timezone: "UTC", CoverageMode: "available_only",
		Terms: []report.Term{{Number: 1, Expression: "alpha", Syntax: "simple",
			Dates: report.DateRange{Start: "2020-01-01", End: "2030-12-31"}}}}
	response, body := do(t, ts, http.MethodPost, "/api/v1/search-exports", nil, request)
	summary := decodeReply[report.Summary](t, http.StatusOK, response, body)
	response, bundle := get(t, ts, "/api/v1/search-exports/"+summary.ID+"/bundle", nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	archive, err := zip.NewReader(bytes.NewReader([]byte(bundle)), int64(len(bundle)))
	require.NoError(t, err)
	manifestFile, err := archive.Open("manifest.json")
	require.NoError(t, err)
	defer func() { require.NoError(t, manifestFile.Close()) }()
	var manifest struct {
		CoverageSelection report.CoverageSelection `json:"coverage_selection"`
	}
	require.NoError(t, json.UnmarshalRead(manifestFile, &manifest))
	require.Equal(t, "unconfigured", manifest.CoverageSelection.Configuration)
	require.Empty(t, manifest.CoverageSelection.ProfileFingerprint)

	request.Profile = ""
	request.Terms[0].Syntax = "advanced"
	request.Terms[0].Expression = "alpha AND text_coverage:complete"
	response, body = do(t, ts, http.MethodPost, "/api/v1/search-exports", nil, request)
	require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	require.Contains(t, body, "invalid_profile")
}
