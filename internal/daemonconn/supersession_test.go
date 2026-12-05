package daemonconn

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

func TestSupersessionClientBindsMutationReceipts(t *testing.T) {
	for _, tc := range []struct {
		name             string
		nodeID, revision int64
		changed          bool
		etag             string
		bad              bool
	}{
		{"changed predecessor", 3, 8, true, `"8"`, false},
		{"unchanged predecessor", 3, 7, false, `"7"`, false},
		{"wrong node", 4, 8, true, `"8"`, true},
		{"wrong revision", 3, 7, true, `"8"`, true},
		{"wrong ETag", 3, 8, true, `"7"`, true},
		{"missing ETag", 3, 8, true, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPut, r.Method)
				assert.Equal(t, "/api/v1/nodes/3/superseded-by/5", r.URL.Path)
				assert.Equal(t, `"7"`, r.Header.Get("If-Match"))
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("ETag", tc.etag)
				_ = json.MarshalWrite(w, api.ValidityReceipt{Node: api.Node{ID: tc.nodeID, Revision: tc.revision}, Changed: tc.changed})
			}))
			t.Cleanup(server.Close)
			receipt, err := New(server.URL, "synthetic-key").PutSupersession(t.Context(), 5, 3, 7, new("replacement"))
			if tc.bad {
				require.Error(t, err)
				assert.True(t, IsResponseDecodeError(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.nodeID, receipt.Node.ID)
			assert.Equal(t, tc.changed, receipt.Changed)
		})
	}
}

func TestSupersessionClientBindsValidityDate(t *testing.T) {
	for _, tc := range []struct {
		name, requestedDate, date string
		nodeID, revision          int64
		from, to, state           string
		bad                       bool
	}{
		{"requested", "2025-06-01", "2025-06-01", 3, 1, "", "", "current", false},
		{"wrong date", "2025-06-01", "2025-06-02", 3, 1, "", "", "current", true},
		{"wrong node", "2025-06-01", "2025-06-01", 4, 1, "", "", "current", true},
		{"daemon date", "", "2025-06-01", 3, 1, "", "2025-07-01", "current", false},
		{"missing daemon date", "", "", 3, 1, "", "", "current", true},
		{"invalid daemon date", "", "2025-02-30", 3, 1, "", "", "current", true},
		{"missing revision", "", "2025-06-01", 3, 0, "", "", "current", true},
		{"invalid effective date", "", "2025-06-01", 3, 1, "not-a-date", "", "current", true},
		{"reversed effective window", "", "2025-06-01", 3, 1, "2025-08-01", "2025-07-01", "current", true},
		{"unknown state", "", "2025-06-01", 3, 1, "", "", "unknown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.requestedDate, r.URL.Query().Get("as_of"))
				w.Header().Set("Content-Type", "application/json")
				_ = json.MarshalWrite(w, api.NodeValidity{Node: api.Node{ID: tc.nodeID, Revision: tc.revision}, AsOf: tc.date, State: tc.state, EffectiveFrom: tc.from, EffectiveTo: tc.to})
			}))
			t.Cleanup(server.Close)
			view, err := New(server.URL, "synthetic-key").NodeValidity(t.Context(), 3, tc.requestedDate)
			if tc.bad {
				require.Error(t, err)
				assert.True(t, IsResponseDecodeError(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "current", view.State)
		})
	}
}
