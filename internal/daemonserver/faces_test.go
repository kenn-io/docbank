package daemonserver_test

import (
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/kit/embedlocal"
)

func TestServeFaceSuggestionsFollowSetupAndRestart(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	server := httptest.NewServer(modelruntimetest.LocalTextDiscoveryHandler(embedlocal.FaceModel))
	t.Cleanup(server.Close)
	modelruntimetest.RegisterLocalRuntime(t, server.URL)

	stop := daemonservertest.Start(t)
	record := daemonservertest.WaitFor(t, root)
	client := daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	list, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	for _, job := range list.Items {
		require.NotEqual(t, "process:face-suggestions", job.Name)
	}
	plan, err := client.API().PlanFaces(t.Context())
	require.NoError(t, err)
	// Repeated setup must succeed when the worker is already registered.
	for range 2 {
		_, err = client.API().ApplyFaces(t.Context(), &apiclient.ApplyFacesRequestOptions{Body: &api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
		require.NoError(t, err)
	}
	list, err = client.API().ListJobs(t.Context())
	require.NoError(t, err)
	index := slices.IndexFunc(list.Items, func(job api.Job) bool { return job.Name == "process:face-suggestions" })
	require.NotEqual(t, -1, index)
	require.Equal(t, "running", list.Items[index].Status)

	stop()
	daemonservertest.Start(t)
	record = daemonservertest.WaitFor(t, root)
	client = daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	list, err = client.API().ListJobs(t.Context())
	require.NoError(t, err)
	index = slices.IndexFunc(list.Items, func(job api.Job) bool { return job.Name == "process:face-suggestions" })
	require.NotEqual(t, -1, index)
	require.Equal(t, "running", list.Items[index].Status)
}
