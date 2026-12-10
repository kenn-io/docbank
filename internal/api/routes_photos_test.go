package api_test

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
)

func TestPhotoRoutesEnforceIfMatch(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	hash, size, err := fixture.Blobs.WriteContext(t.Context(), strings.NewReader("jpeg"))
	require.NoError(t, err)
	node, err := fixture.CreateFile(t.Context(), fixture.RootID(), "photo.jpg", hash, size, "image/jpeg")
	require.NoError(t, err)
	asset, err := fixture.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)

	path := "/api/v1/photos/assets/" + asset.ID + "/exclude"
	resp, body := do(t, ts, http.MethodPost, path, nil, map[string]bool{"excluded": true})
	assert.Equal(t, http.StatusPreconditionRequired, resp.StatusCode, body)
	assert.Equal(t, "precondition_required", decodeProblem(t, body).Code)

	resp, body = do(t, ts, http.MethodPost, path,
		map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(asset.Revision, 10))},
		map[string]bool{"excluded": true})
	assert.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, strconv.Quote(strconv.FormatInt(asset.Revision+1, 10)), resp.Header.Get("ETag"))
	var updated api.PhotoAsset
	require.NoError(t, json.Unmarshal([]byte(body), &updated))
	assert.Equal(t, asset.ID, updated.ID)
	assert.NotNil(t, updated.ExcludedAt)

	stale, staleBody := do(t, ts, http.MethodPost, path,
		map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(asset.Revision, 10))},
		map[string]bool{"excluded": true})
	assert.Equal(t, http.StatusPreconditionFailed, stale.StatusCode, staleBody)
	assert.Equal(t, "stale_revision", decodeProblem(t, staleBody).Code)
}

func TestPhotoTrashRouteRevision(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	hash, size, err := fixture.Blobs.WriteContext(t.Context(), strings.NewReader("synthetic jpeg"))
	require.NoError(t, err)
	node, err := fixture.CreateFile(t.Context(), fixture.RootID(), "photo.jpg", hash, size, "image/jpeg")
	require.NoError(t, err)
	asset, err := fixture.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	path := "/api/v1/photos/assets/" + asset.ID + "/trash"
	resp, body := do(t, ts, http.MethodPost, path, map[string]string{"If-Match": "999"}, nil)
	assert.Equal(t, http.StatusPreconditionFailed, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, path, map[string]string{"If-Match": strconv.FormatInt(asset.Revision, 10)}, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode, body)
	var receipt api.PhotoAsset
	require.NoError(t, json.Unmarshal([]byte(body), &receipt))
}

func TestPhotoRoutesCreatePromoteAndConcurrentRevisionWinner(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	hash, size, err := fixture.Blobs.WriteContext(t.Context(), strings.NewReader("raw"))
	require.NoError(t, err)
	node, err := fixture.CreateFile(t.Context(), fixture.RootID(), "capture.bin", hash, size, "application/octet-stream")
	require.NoError(t, err)

	resp, body := do(t, ts, http.MethodPost, "/api/v1/photos/assets", nil,
		map[string]any{"node_id": node.ID, "role": "raw"})
	assert.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var created api.PhotoAsset
	require.NoError(t, json.Unmarshal([]byte(body), &created))
	inspected, err := fixture.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	assert.Equal(t, inspected.Agreement, created.Agreement)
	assert.NotEmpty(t, created.CreatedAt)
	assert.NotEmpty(t, created.UpdatedAt)
	assert.Equal(t, strconv.Quote("1"), resp.Header.Get("ETag"))

	excluded, body := do(t, ts, http.MethodPost, "/api/v1/photos/assets/"+created.ID+"/exclude",
		map[string]string{"If-Match": strconv.Quote("1")}, map[string]bool{"excluded": true})
	assert.Equal(t, http.StatusOK, excluded.StatusCode, body)
	var excludedAsset api.PhotoAsset
	require.NoError(t, json.Unmarshal([]byte(body), &excludedAsset))

	missing, body := do(t, ts, http.MethodPost, "/api/v1/photos/nodes/"+strconv.FormatInt(node.ID, 10)+"/promote", nil,
		map[string]string{"role": "raw"})
	assert.Equal(t, http.StatusPreconditionFailed, missing.StatusCode, body)
	assert.Equal(t, "stale_revision", decodeProblem(t, body).Code)

	promoted, body := do(t, ts, http.MethodPost, "/api/v1/photos/nodes/"+strconv.FormatInt(node.ID, 10)+"/promote",
		map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(excludedAsset.Revision, 10))},
		map[string]string{"role": "raw"})
	assert.Equal(t, http.StatusOK, promoted.StatusCode, body)
	var promotedAsset api.PhotoAsset
	require.NoError(t, json.Unmarshal([]byte(body), &promotedAsset))
	assert.NotEmpty(t, promotedAsset.CreatedAt)
	assert.NotEmpty(t, promotedAsset.UpdatedAt)
	assert.Nil(t, promotedAsset.ExcludedAt)

	secondHash, secondSize, err := fixture.Blobs.WriteContext(t.Context(), strings.NewReader("second raw"))
	require.NoError(t, err)
	secondNode, err := fixture.CreateFile(t.Context(), fixture.RootID(), "second.bin", secondHash, secondSize, "application/octet-stream")
	require.NoError(t, err)
	secondResp, secondBody := do(t, ts, http.MethodPost, "/api/v1/photos/nodes/"+strconv.FormatInt(secondNode.ID, 10)+"/promote", nil,
		map[string]any{"role": "raw"})
	assert.Equal(t, http.StatusOK, secondResp.StatusCode, secondBody)
	var secondAsset api.PhotoAsset
	require.NoError(t, json.Unmarshal([]byte(secondBody), &secondAsset))

	path := "/api/v1/photos/assets/" + secondAsset.ID + "/exclude"
	header := map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(secondAsset.Revision, 10))}
	var wait sync.WaitGroup
	results := make(chan int, 2)
	wait.Add(2)
	for range 2 {
		go func() {
			defer wait.Done()
			response, _, requestErr := try(t, ts, http.MethodPost, path, header, map[string]bool{"excluded": true})
			if requestErr != nil {
				results <- 0
				return
			}
			results <- response.StatusCode
		}()
	}
	wait.Wait()
	close(results)
	statuses := []int{}
	for status := range results {
		statuses = append(statuses, status)
	}
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusPreconditionFailed}, statuses)
}

func TestPhotoRoutesAndClientTraversal(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	hash, size, err := fixture.Blobs.WriteContext(t.Context(), strings.NewReader("jpeg"))
	require.NoError(t, err)
	node, err := fixture.CreateFile(t.Context(), fixture.RootID(), "photo.jpg", hash, size, "image/jpeg")
	require.NoError(t, err)
	asset, err := fixture.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	client := daemonconn.New(ts.URL, testAPIKey)

	resp, body := get(t, ts, "/api/v1/photos/assets/"+asset.ID, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, strconv.Quote(strconv.FormatInt(asset.Revision, 10)), resp.Header.Get("ETag"))

	byNode, err := client.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	assert.Equal(t, asset.ID, byNode.ID)
	assert.Equal(t, asset.Revision, byNode.Revision)
}

func TestTrashEmptyReportsPhotoHeldRoots(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	rawHash, rawSize, err := fixture.Blobs.WriteContext(t.Context(), strings.NewReader("synthetic raw"))
	require.NoError(t, err)
	raw, err := fixture.CreateFile(t.Context(), fixture.RootID(), "capture.raw", rawHash, rawSize, "application/octet-stream")
	require.NoError(t, err)
	jpegHash, jpegSize, err := fixture.Blobs.WriteContext(t.Context(), strings.NewReader("synthetic jpeg"))
	require.NoError(t, err)
	jpeg, err := fixture.CreateFile(t.Context(), fixture.RootID(), "capture.jpg", jpegHash, jpegSize, "image/jpeg")
	require.NoError(t, err)
	auto, err := fixture.PhotoAssetForNode(t.Context(), jpeg.ID)
	require.NoError(t, err)
	_, err = fixture.DetachPhotoFile(t.Context(), auto.ID, auto.Revision, auto.Files[0].ID, store.PhotoDetachOptions{})
	require.NoError(t, err)
	asset, err := fixture.CreatePhotoAsset(t.Context(), raw.ID, store.PhotoRoleRAW, store.PhotoKindPhoto)
	require.NoError(t, err)
	_, err = fixture.AttachPhotoFile(t.Context(), asset.ID, asset.Revision, jpeg.ID, store.PhotoRoleImage, nil)
	require.NoError(t, err)
	_, _, err = fixture.Trash(t.Context(), raw.ID, store.UnconditionalRev)
	require.NoError(t, err)

	resp, body := do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil, map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.TrashEmptyReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, api.TrashEmptyReport{HeldRoots: 1, Run: true}, report)
}

func TestPhotoStackGroupRouteBoundsExplicitIDs(t *testing.T) {
	t.Parallel()
	// A full Cull run must fit the body bound: price one ID on the wire and
	// scale it to the schema's ID cap.
	doc := api.NewOfflineServer().API().OpenAPI()
	schema := doc.Components.Schemas.Map()["GroupPhotoStacksRequest"]
	require.NotNil(t, schema)
	maxIDs := *schema.Properties["asset_ids"].MaxItems
	require.Equal(t, store.MaxPhotoStackGroupIDs, maxIDs)
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		}
		return out
	}
	sample, err := json.Marshal(ids(1000))
	require.NoError(t, err)
	perID := int64(len(sample)) / 1000
	// The route's own bound, with no override, fits a full request. The response
	// repeats each ID once, beside fixed framing and, in the worst case of all
	// pairs, three bytes of brackets and comma per group, and fits it too.
	const framing = 256
	bound := doc.Paths["/api/v1/photos/stacks/group"].Post.MaxBodyBytes
	require.LessOrEqual(t, int64(maxIDs)*perID+framing, bound)
	require.LessOrEqual(t, int64(maxIDs)*perID+int64(maxIDs/2)*3+framing, bound)

	// The route enforces its body bound at that price: 50 IDs fit a bound sized
	// for 50, and a 51st does not.
	const smallIDs = 50
	limit := smallIDs*perID + 24 // the request framing, `{"asset_ids":[]}`, is 16
	ts, _ := newTestServer(t, func(d *api.Deps) { d.PhotoGroupBodyBytes = limit })
	browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	res, body := do(t, ts, http.MethodPost, "/api/v1/photos/stacks/group", browser, map[string]any{"asset_ids": ids(smallIDs)})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.LessOrEqual(t, int64(len(body)), smallIDs*perID+framing)
	var grouped api.GroupPhotoStacksResponse
	require.NoError(t, json.Unmarshal([]byte(body), &grouped))
	require.Empty(t, grouped.Groups)
	require.Len(t, grouped.UnavailableIDs, smallIDs)
	res, _ = do(t, ts, http.MethodPost, "/api/v1/photos/stacks/group", browser, map[string]any{"asset_ids": ids(smallIDs + 1)})
	require.Equal(t, http.StatusRequestEntityTooLarge, res.StatusCode)
	// Repeats are rejected without echoing the run back once per repeat.
	repeat := ids(1)
	res, body = do(t, ts, http.MethodPost, "/api/v1/photos/stacks/group", browser, map[string]any{"asset_ids": []string{repeat[0], repeat[0]}})
	require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode)
	require.Equal(t, "invalid_photo_asset", decodeProblem(t, body).Code)
}

func TestPhotoStackGroupAcceptsSlowBody(t *testing.T) {
	t.Parallel()
	_, catalog := newTestServer(t, nil)
	run := make([]string, 2)
	for i := range run {
		run[i] = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
	}
	payload, err := json.Marshal(map[string]any{"asset_ids": run})
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, catalog.Server.Handler())
		reader, writer := io.Pipe()
		written := make(chan error, 1)
		go func() {
			// A slow link delivers the run in two halves, six seconds apart.
			half := len(payload) / 2
			_, err := writer.Write(payload[:half])
			if err == nil {
				time.Sleep(6 * time.Second)
				_, err = writer.Write(payload[half:])
			}
			written <- writer.CloseWithError(err)
		}()
		client := server.Client() // Client starts the server and sets URL.
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/photos/stacks/group", reader)
		require.NoError(t, err)
		// The simulated network uses a synthetic non-loopback authority.
		request.Host = "localhost"
		request.Header.Set("X-Api-Key", testAPIKey)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode, string(body[:min(len(body), 512)]))
		var grouped api.GroupPhotoStacksResponse
		require.NoError(t, json.Unmarshal(body, &grouped))
		require.Len(t, grouped.UnavailableIDs, len(run))
		require.NoError(t, <-written)
	})
}

func TestPhotoSettingsAPIPermissionsAndPreconditions(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	_, err := s.SetPhotoSettings(t.Context(), 1, store.PhotoSettingsUpdate{Preference: new("image")})
	require.NoError(t, err)
	headers := map[string]string{"If-Match": `"2"`}
	invalid, invalidBody := do(t, ts, http.MethodPut, "/api/v1/photos/settings", headers, map[string]any{"preference": nil, "burst_gap_seconds": 5})
	require.Equal(t, http.StatusUnprocessableEntity, invalid.StatusCode, invalidBody)
	invalid, invalidBody = do(t, ts, http.MethodPut, "/api/v1/photos/settings", headers, map[string]any{"preference": "raw", "reset_preference": true, "burst_gap_seconds": 5})
	require.Equal(t, http.StatusUnprocessableEntity, invalid.StatusCode, invalidBody)
	browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts), "If-Match": `"2"`}
	res, body := do(t, ts, http.MethodPut, "/api/v1/photos/settings", browser, map[string]any{"hidden_unlock_lifetime_seconds": 900})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	headers["If-Match"] = `"3"`
	// Backup schedule overrides belong to /api/v1/backup/schedule.
	for _, field := range []string{"backup_repo", "backup_interval_seconds"} {
		res, body = do(t, ts, http.MethodPut, "/api/v1/photos/settings", headers, map[string]any{field: 3600})
		require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
	}
	settings, err := s.PhotoSettings(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(3), settings.Revision)
	res, body = do(t, ts, http.MethodPut, "/api/v1/photos/settings", headers, map[string]any{"hidden_unlock_lifetime_seconds": 1800})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.Contains(t, body, `"hidden_unlock_lifetime_seconds":1800`)
	headers["If-Match"] = `"4"`

	stale, staleBody := do(t, ts, http.MethodPut, "/api/v1/photos/settings", map[string]string{"If-Match": `"1"`}, map[string]any{"burst_gap_seconds": 5})
	require.Equal(t, http.StatusPreconditionFailed, stale.StatusCode, staleBody)
	res, body = do(t, ts, http.MethodPut, "/api/v1/photos/settings", headers, map[string]any{"burst_gap_seconds": 5})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.Equal(t, `"5"`, res.Header.Get("ETag"))
	// A preference change inside an audited tree reports the audit conflict.
	plan, err := s.PreviewInitialAudit(t.Context(), s.RootID(), "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	res, body = do(t, ts, http.MethodPut, "/api/v1/photos/settings", map[string]string{"If-Match": `"5"`}, map[string]any{"preference": "raw", "burst_gap_seconds": 5})
	require.Equal(t, http.StatusConflict, res.StatusCode, body)
	require.Equal(t, "audit_mutation_unsupported", decodeProblem(t, body).Code)
}
