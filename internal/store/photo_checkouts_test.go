package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestPhotoCheckoutSelections(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	var assets []photostore.PhotoAsset
	for _, v := range []struct {
		name, date string
		size       int64
	}{{"first.jpg", "2024-01-01", 10}, {"last.jpg", "2025-12-31", 20}, {"outside.jpg", "2026-01-01", 40}} {
		n := mustFile(t, s, s.RootID(), v.name, browseHash(v.name), v.size, "image/jpeg")
		asset := mustAssetOf(t, s, n.ID)
		if v.name == "first.jpg" {
			run := mustIngestRun(t, s, "photo-import", t.TempDir())
			group := photoImportTestGroup(
				photoImportTestMember("first.ARW", photostore.PhotoRoleRAW, browseHash("raw"), "image/x-sony-arw"),
				photoImportTestMember("first.jpg", photostore.PhotoRoleImage, browseHash(v.name), "image/jpeg"),
				photoImportTestMember("first.ARW.XMP", photostore.PhotoRoleSidecar, browseHash("xmp"), "application/rdf+xml"))
			group.Members[0].Size = v.size + 1
			group.Members[1].Size = v.size
			group.Members[2].Size = v.size + 2
			result := mustIngestGroup(t, s, run, group)
			asset = result.Asset
			n = mustNode(t, s, fileByRole(asset.Files, photostore.PhotoRoleRAW).NodeID)
		}
		assets = append(assets, asset)
		browsePhotoMetadata(t, s, n, v.date, photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp(v.date, v.date, document.SourceMetadataPrecisionDate, document.SourceMetadataTimezoneOmitted, "")))
	}
	a, b, c := assets[0], assets[1], assets[2]
	set := mustCreatePhotoSet(t, s, "Trip")
	mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{a.ID, b.ID}})
	for _, test := range []struct {
		selection            photostore.PhotoCheckoutSelection
		assets, files, bytes int64
		selected             []photostore.PhotoAsset
	}{
		{photostore.PhotoCheckoutSelection{All: true}, 3, 5, 93, []photostore.PhotoAsset{a, b, c}},
		{photostore.PhotoCheckoutSelection{AssetIDs: []string{a.ID, a.ID}}, 1, 3, 33, []photostore.PhotoAsset{a}},
		{photostore.PhotoCheckoutSelection{AlbumIDs: []string{set.ID}}, 2, 4, 53, []photostore.PhotoAsset{a, b}},
		{photostore.PhotoCheckoutSelection{Years: &photostore.PhotoCheckoutYears{From: 2024, To: 2025}}, 2, 4, 53, []photostore.PhotoAsset{a, b}},
		{photostore.PhotoCheckoutSelection{AssetIDs: []string{c.ID}, AlbumIDs: []string{set.ID}, Years: &photostore.PhotoCheckoutYears{From: 2024, To: 2025}}, 3, 5, 93, []photostore.PhotoAsset{a, b, c}},
	} {
		estimate, err := s.EstimatePhotoCheckout(ctx, test.selection)
		require.NoError(t, err)
		require.Equal(t, test.assets, estimate.Assets)
		require.Equal(t, test.files, estimate.Files)
		require.Equal(t, test.bytes, estimate.Bytes)
		checkout := mustCheckout(t, s, test.selection, t.TempDir(), "", test.bytes)
		entries := mustCheckoutEntries(t, s, checkout.ID)
		expectedVersions := make(map[string]string)
		for _, asset := range test.selected {
			for _, file := range asset.Files {
				node := mustNode(t, s, file.NodeID)
				expectedVersions[file.ID] = node.CurrentVersionID
			}
		}
		actualVersions := make(map[string]string)
		for _, entry := range entries {
			actualVersions[entry.FileID] = entry.VersionID
		}
		require.Len(t, entries, len(expectedVersions))
		require.Equal(t, expectedVersions, actualVersions)
	}
	mustExclude(t, s, c.ID, c.Revision)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	mustHideAsset(t, s, b.ID, b.Revision, true)
	var eligibleFiles []string
	for _, file := range a.Files {
		eligibleFiles = append(eligibleFiles, file.ID)
	}
	for _, selection := range []photostore.PhotoCheckoutSelection{
		{AssetIDs: []string{a.ID, b.ID, c.ID}, AlbumIDs: []string{set.ID}},
		{All: true},
		{Years: &photostore.PhotoCheckoutYears{From: 2024, To: 2025}},
	} {
		estimate, err := s.EstimatePhotoCheckout(ctx, selection)
		require.NoError(t, err)
		require.Equal(t, photostore.PhotoCheckoutEstimate{Assets: 1, Files: 3, Bytes: 33}, estimate)
		checkout := mustCheckout(t, s, selection, t.TempDir(), "", estimate.Bytes)
		entries := mustCheckoutEntries(t, s, checkout.ID)
		var selectedFiles []string
		for _, entry := range entries {
			selectedFiles = append(selectedFiles, entry.FileID)
		}
		require.ElementsMatch(t, eligibleFiles, selectedFiles)
	}
}

func TestPhotoCheckoutMetadata(t *testing.T) {
	t.Parallel()
	type fixture struct {
		asset, second photostore.PhotoAsset
		checkout      photostore.PhotoCheckout
		entries       []photostore.PhotoCheckoutEntry
		snapshot      []byte
	}
	makeFixture := func(t *testing.T, s *Store) fixture {
		t.Helper()
		a := albumAsset(t, s, "photo.jpg")
		second := albumAsset(t, s, "second.jpg")
		dir := mustDir(t, s, s.RootID(), "duplicate")
		node := mustFile(t, s, dir.ID, "second.jpg", browseHash("duplicate"), 20, "image/jpeg")
		duplicate := mustAssetOf(t, s, node.ID)
		mustDetach(t, s, duplicate.ID, duplicate.Revision, duplicate.Files[0].ID, photostore.PhotoDetachOptions{})
		second = mustAttach(t, s, second.ID, second.Revision, node.ID, photostore.PhotoRoleImage, nil)
		c := mustCheckout(t, s, photostore.PhotoCheckoutSelection{AssetIDs: []string{a.ID, second.ID}}, "machine-local-checkout", "", 100)
		require.EqualValues(t, 1, c.SkippedPhotoCount)
		require.Len(t, c.SkippedPhotos, 1)
		entries := mustCheckoutEntries(t, s, c.ID)
		require.NoError(t, s.PublishPhotoCheckoutEntry(t.Context(), entries[0], func() (bool, error) { return true, nil }))
		require.NoError(t, s.FinishPhotoCheckout(t.Context(), c.ID, c.OperationID, StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour)))
		var exported bytes.Buffer
		require.NoError(t, s.ExportMetadata(t.Context(), &exported))
		return fixture{a, second, c, entries, exported.Bytes()}
	}
	for _, driver := range v090UpgradeDrivers() {
		t.Run(driver.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driver.driver)
			f := makeFixture(t, s)
			require.NotContains(t, string(f.snapshot), "machine-local-")
			restored := newTestStoreWithDriver(t, driver.driver)
			require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(f.snapshot)))
			actual, err := restored.PhotoCheckout(t.Context(), f.checkout.ID)
			require.NoError(t, err)
			require.Equal(t, f.checkout.Selection, actual.Selection)
			require.Equal(t, f.checkout.ByteLimit, actual.ByteLimit)
			require.EqualValues(t, 1, actual.SkippedPhotoCount)
			require.Equal(t, f.checkout.SkippedPhotos, actual.SkippedPhotos)
			require.Equal(t, "unbound", actual.State)
			require.Empty(t, actual.Destination)
			require.Empty(t, actual.OperationID)
			require.Empty(t, actual.Error)
			actualEntries := mustCheckoutEntries(t, restored, f.checkout.ID)
			require.Equal(t, f.entries, actualEntries)
			var roundtrip bytes.Buffer
			require.NoError(t, restored.ExportMetadata(t.Context(), &roundtrip))
			require.Equal(t, string(f.snapshot), roundtrip.String())
			t.Run("committed receipt survives scan and restore", func(t *testing.T) {
				original := f.entries[0]
				c, commit, err := s.PreparePhotoCheckoutOperation(t.Context(), photostore.PhotoCheckoutInspection{CheckoutID: f.checkout.ID}, processingstore.StorageOperationKindPhotoCheckoutCommit)
				require.NoError(t, err)
				_, err = s.ClaimStorageOperation(t.Context(), commit.ID)
				require.NoError(t, err)
				hash := browseHash("committed edit")
				require.NoError(t, s.CommitPhotoCheckoutEntry(t.Context(), c, original, hash, 23, "image/png", corestore.BlobPhysical{Encoding: "raw", StoredBytes: 23}))
				require.NoError(t, s.FinishPhotoCheckoutOperation(t.Context(), c, StorageOperationCompleted, `{"files":1}`, ""))
				scan, _, err := s.PreparePhotoCheckoutOperation(t.Context(), photostore.PhotoCheckoutInspection{CheckoutID: c.ID}, processingstore.StorageOperationKindPhotoCheckoutScan)
				require.NoError(t, err)
				_, err = s.ClaimStorageOperation(t.Context(), scan.LastOperationID)
				require.NoError(t, err)
				require.NoError(t, s.FinishPhotoCheckoutOperation(t.Context(), scan, StorageOperationCompleted, `{"files":1}`, ""))
				status, err := s.PhotoCheckoutStatus(t.Context(), c.ID, "", 100)
				require.NoError(t, err)
				require.NotEqual(t, commit.ID, status.Checkout.LastOperationID)
				require.Equal(t, scan.LastOperationID, status.Checkout.LastOperationID)
				_, err = s.CheckPhotoCheckoutCommitEntry(t.Context(), status.Checkout, status.Entries[0])
				require.ErrorIs(t, err, corestore.ErrStaleRevision, "a scan cannot authorize a commit")
				committed, err := s.CheckPhotoCheckoutCommitEntry(t.Context(), c, original)
				require.NoError(t, err)
				require.True(t, committed, "a later scan must preserve the earlier commit receipt")
				var snapshot bytes.Buffer
				require.NoError(t, s.ExportMetadata(t.Context(), &snapshot))
				require.Contains(t, snapshot.String(), `"operation":"checkout_commit"`)
				require.NotContains(t, snapshot.String(), `"observed_hash"`)
				require.NotContains(t, snapshot.String(), c.Destination)
				restored := newTestStoreWithDriver(t, driver.driver)
				require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(snapshot.Bytes())))
				actual, err := restored.PhotoCheckout(t.Context(), c.ID)
				require.NoError(t, err)
				require.Equal(t, "unbound", actual.State)
				require.Empty(t, actual.LastOperationID)
				actualEntries := mustCheckoutEntries(t, restored, c.ID)
				require.Len(t, actualEntries, 1)
				require.Equal(t, status.Entries[0].VersionID, actualEntries[0].VersionID)
				receiptFound, err := restored.CheckPhotoCheckoutCommitEntry(t.Context(), c, original)
				require.NoError(t, err)
				require.True(t, receiptFound, "restore preserves the receipt used to recognize a committed entry")
				t.Run("reject dangling commit receipt references", func(t *testing.T) {
					for _, tc := range []struct {
						name           string
						removeCheckout bool
					}{
						{name: "checkout", removeCheckout: true},
						{name: "entry"},
					} {
						t.Run(tc.name, func(t *testing.T) {
							var lines [][]byte
							for line := range bytes.SplitSeq(snapshot.Bytes(), []byte{'\n'}) {
								if len(line) == 0 {
									continue
								}
								var record struct {
									Type string `json:"type"`
								}
								require.NoError(t, json.Unmarshal(line, &record))
								if record.Type == "photo_checkout_entry" || tc.removeCheckout && record.Type == "photo_checkout" {
									continue
								}
								lines = append(lines, line)
							}
							invalid := newTestStoreWithDriver(t, driver.driver)
							require.ErrorIs(t, invalid.ImportMetadata(t.Context(), bytes.NewReader(bytes.Join(lines, []byte{'\n'}))), photostore.ErrInvalidPhotoCheckout)
						})
					}
				})
				for _, field := range []string{"before_json", "after_json"} {
					lines := strings.Split(snapshot.String(), "\n")
					corrupted := false
					for i, line := range lines {
						if !strings.Contains(line, `"operation":"checkout_commit"`) {
							continue
						}
						var receipt map[string]jsontext.Value
						require.NoError(t, json.Unmarshal([]byte(line), &receipt))
						var stateJSON string
						require.NoError(t, json.Unmarshal(receipt[field], &stateJSON))
						var state map[string]any
						require.NoError(t, json.Unmarshal([]byte(stateJSON), &state))
						state["future_member"] = true
						encoded, err := json.Marshal(state)
						require.NoError(t, err)
						receipt[field], err = json.Marshal(string(encoded))
						require.NoError(t, err)
						encoded, err = json.Marshal(receipt)
						require.NoError(t, err)
						lines[i] = string(encoded)
						corrupted = true
					}
					require.True(t, corrupted)
					invalid := newTestStoreWithDriver(t, driver.driver)
					require.ErrorContains(t, invalid.ImportMetadata(t.Context(), strings.NewReader(strings.Join(lines, "\n"))), `unknown object member name "future_member"`)
				}
				lines := bytes.Split(snapshot.Bytes(), []byte{'\n'})
				corrupted := false
				for i, line := range lines {
					if !bytes.Contains(line, []byte(`"operation":"checkout_commit"`)) {
						continue
					}
					var receipt photostore.MetadataPhotoReceipt
					require.NoError(t, json.Unmarshal(line, &receipt))
					var after photostore.CheckoutCommitState
					require.NoError(t, json.Unmarshal([]byte(receipt.AfterJSON), &after))
					after.FileID = ""
					encoded, err := json.Marshal(after)
					require.NoError(t, err)
					receipt.AfterJSON = string(encoded)
					lines[i], err = json.Marshal(receipt)
					require.NoError(t, err)
					corrupted = true
				}
				require.True(t, corrupted)
				invalid := newTestStoreWithDriver(t, driver.driver)
				require.ErrorIs(t, invalid.ImportMetadata(t.Context(), bytes.NewReader(bytes.Join(lines, []byte{'\n'}))), photostore.ErrInvalidPhotoCheckout)
			})
			t.Run("retired checkout round trip", func(t *testing.T) {
				retired, err := s.RetirePhotoCheckout(t.Context(), f.checkout.ID)
				require.NoError(t, err)
				var retiredSnapshot bytes.Buffer
				require.NoError(t, s.ExportMetadata(t.Context(), &retiredSnapshot))
				retiredRestored := newTestStoreWithDriver(t, driver.driver)
				require.NoError(t, retiredRestored.ImportMetadata(t.Context(), bytes.NewReader(retiredSnapshot.Bytes())))
				actualRetired, err := retiredRestored.PhotoCheckout(t.Context(), f.checkout.ID)
				require.NoError(t, err)
				require.Equal(t, retired.RetiredAt, actualRetired.RetiredAt)
				require.True(t, actualRetired.RetentionReleased)
			})
		})
	}
	t.Run("restore colon filename on Windows", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("Windows filename compatibility")
		}
		f := makeFixture(t, newTestStore(t))
		colonPath := "undated/" + f.asset.ID + "/Trip: Day 1.jpg"
		portableLines := bytes.Split(f.snapshot, []byte{'\n'})
		for i, line := range portableLines {
			if !bytes.Contains(line, []byte(`"type":"photo_checkout_entry"`)) {
				continue
			}
			var entry photostore.MetadataPhotoCheckoutEntry
			require.NoError(t, json.Unmarshal(line, &entry))
			entry.Path = colonPath
			encoded, err := json.Marshal(entry)
			portableLines[i] = encoded
			require.NoError(t, err)
		}
		windowsRestored := newTestStore(t)
		require.NoError(t, windowsRestored.ImportMetadata(t.Context(), bytes.NewReader(bytes.Join(portableLines, []byte{'\n'}))))
		actual, err := windowsRestored.PhotoCheckout(t.Context(), f.checkout.ID)
		require.NoError(t, err)
		require.Equal(t, "unbound", actual.State)
		actualEntries := mustCheckoutEntries(t, windowsRestored, f.checkout.ID)
		require.Equal(t, colonPath, actualEntries[0].Path)
		require.NoError(t, windowsRestored.ExportMetadata(t.Context(), &bytes.Buffer{}))
	})
	for _, bad := range []struct {
		name   string
		mutate func(*photostore.MetadataPhotoCheckoutEntry, fixture)
		path   bool
	}{
		{"unsafe-path", func(entry *photostore.MetadataPhotoCheckoutEntry, _ fixture) { entry.Path = "../photo.jpg" }, true},
		{"size", func(entry *photostore.MetadataPhotoCheckoutEntry, _ fixture) { entry.Size++ }, false},
		{"file", func(entry *photostore.MetadataPhotoCheckoutEntry, f fixture) { entry.FileID = f.second.Files[0].ID }, false},
		{"asset", func(entry *photostore.MetadataPhotoCheckoutEntry, _ fixture) {
			entry.AssetID = "00000000-0000-4000-8000-000000000001"
		}, false},
	} {
		t.Run("invalid frozen entry "+bad.name, func(t *testing.T) {
			f := makeFixture(t, newTestStore(t))
			lines := bytes.Split(f.snapshot, []byte{'\n'})
			changed := false
			for i, line := range lines {
				if len(line) == 0 {
					continue
				}
				var entry photostore.MetadataPhotoCheckoutEntry
				require.NoError(t, json.Unmarshal(line, &entry))
				if entry.Type == "photo_checkout_entry" {
					bad.mutate(&entry, f)
					encoded, err := json.Marshal(entry)
					lines[i] = encoded
					require.NoError(t, err)
					changed = true
				}
			}
			require.True(t, changed, bad.name)
			invalid := newTestStore(t)
			err := invalid.ImportMetadata(t.Context(), bytes.NewReader(bytes.Join(lines, []byte{'\n'})))
			if bad.path {
				require.ErrorIs(t, err, photostore.ErrInvalidPhotoCheckout)
			} else {
				require.ErrorContains(t, err, "photo checkout frozen bases do not match content versions")
			}
		})
	}
}

type checkoutRejectedCase struct {
	name                                       string
	limit                                      int64
	withAsset, explicitSelection, auditRefusal bool
	setSelection, overflow                     bool
	selection                                  photostore.PhotoCheckoutSelection
	expectedErr                                error
	errorText                                  string
}

func TestPhotoCheckoutCreateInputValidation(t *testing.T) {
	t.Parallel()
	checkPhotoCheckoutRejected(t, newTestStore, []checkoutRejectedCase{
		{name: "all with assets", limit: 100, setSelection: true, selection: photostore.PhotoCheckoutSelection{All: true, AssetIDs: []string{"00000000-0000-4000-8000-000000000001"}}, errorText: "all cannot be combined"},
		{name: "empty selection", limit: 100, setSelection: true, errorText: "select assets, albums, years, or all"},
		{name: "invalid asset ID", limit: 100, setSelection: true, selection: photostore.PhotoCheckoutSelection{AssetIDs: []string{"bad"}}},
		{name: "invalid album ID", limit: 100, setSelection: true, selection: photostore.PhotoCheckoutSelection{AlbumIDs: []string{"bad"}}},
		{name: "invalid year start", limit: 100, setSelection: true, selection: photostore.PhotoCheckoutSelection{Years: &photostore.PhotoCheckoutYears{From: 0, To: 2024}}},
		{name: "invalid year range", limit: 100, setSelection: true, selection: photostore.PhotoCheckoutSelection{Years: &photostore.PhotoCheckoutYears{From: 2025, To: 2024}}},
		{name: "invalid year end", limit: 100, setSelection: true, selection: photostore.PhotoCheckoutSelection{Years: &photostore.PhotoCheckoutYears{From: 2024, To: 10000}}},
		{name: "negative limit", limit: -1, withAsset: true, explicitSelection: true, errorText: "byte_limit must be nonnegative"},
		{name: "all without limit", withAsset: true, errorText: "all requires a positive byte_limit"},
	})
}

func checkPhotoCheckoutCreateValidation(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	checkPhotoCheckoutRejected(t, newStore, []checkoutRejectedCase{
		{name: "empty all", limit: 100, errorText: "selection contains no files"},
		{name: "empty years", withAsset: true, setSelection: true, selection: photostore.PhotoCheckoutSelection{Years: &photostore.PhotoCheckoutYears{From: 1900, To: 1900}}, errorText: "selection contains no files"},
		{name: "unknown asset ID", limit: 100, setSelection: true, selection: photostore.PhotoCheckoutSelection{AssetIDs: []string{"00000000-0000-4000-8000-000000000001"}}, expectedErr: corestore.ErrNotFound},
		{name: "byte overflow", limit: 100, withAsset: true, overflow: true},
		{name: "audit refusal", limit: 100, withAsset: true, explicitSelection: true, auditRefusal: true},
		{name: "insufficient limit", limit: 19, withAsset: true, errorText: "selected bytes exceed byte_limit"},
	})
}

func checkPhotoCheckoutRejected(t *testing.T, newStore func(*testing.T) *Store, cases []checkoutRejectedCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			selection := photostore.PhotoCheckoutSelection{All: true}
			if tc.setSelection {
				selection = tc.selection
			}
			expectedErr := tc.expectedErr
			if expectedErr == nil {
				expectedErr = photostore.ErrInvalidPhotoCheckout
			}
			var asset photostore.PhotoAsset
			if tc.withAsset {
				asset = albumAsset(t, s, "photo.jpg")
				if tc.explicitSelection {
					selection = photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}
				}
				if tc.auditRefusal {
					seedInitialAuditAuthority(t, s, s.RootID())
					expectedErr = corestore.ErrAuditMutationUnsupported
				}
			}
			if tc.overflow {
				mustFile(t, s, s.RootID(), "large.jpg", browseHash("large"), math.MaxInt64, "image/jpeg")
			}
			_, _, _, err := s.CreatePhotoCheckout(t.Context(), selection, "checkout", "", tc.limit)
			require.ErrorIs(t, err, expectedErr)
			if tc.errorText != "" {
				require.ErrorContains(t, err, tc.errorText)
			}
			checkouts, err := s.ListPhotoCheckouts(t.Context())
			require.NoError(t, err)
			require.Empty(t, checkouts)
			operations, err := s.StorageOperations(t.Context(), 10)
			require.NoError(t, err)
			require.Empty(t, operations)
		})
	}
}

func TestPhotoCheckoutOperationEligibility(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"queued", "running", "unbound", "retired", "retirement pending"} {
		c := photostore.PhotoCheckout{Destination: "checkout", State: "completed", DestinationReserved: true}
		require.NoError(t, photostore.ValidatePhotoCheckoutScanOrCommit(c, processingstore.StorageOperationKindPhotoCheckoutScan))
		require.NoError(t, photostore.ValidatePhotoCheckoutScanOrCommit(c, processingstore.StorageOperationKindPhotoCheckoutCommit))
		switch state {
		case "queued", "running":
			c.LastOperationState = state
		case "unbound":
			c.State, c.Destination = state, ""
		case "retired":
			c.RetiredAt = new("2026-01-01T00:00:00Z")
		case "retirement pending":
			c.RetirementRequested = true
		}
		for _, operation := range []struct{ kind, name string }{
			{processingstore.StorageOperationKindPhotoCheckoutScan, "scan"},
			{processingstore.StorageOperationKindPhotoCheckoutCommit, "commit"},
			{processingstore.StorageOperationKindPhotoCheckoutRebind, "rebind"},
		} {
			if state == "unbound" && operation.name == "rebind" {
				continue
			}
			t.Run(state+"/"+operation.name, func(t *testing.T) {
				var err error
				if operation.name == "rebind" {
					err = photostore.ValidatePhotoCheckoutRebind(c, "")
				} else {
					err = photostore.ValidatePhotoCheckoutScanOrCommit(c, operation.kind)
				}
				require.ErrorIs(t, err, photostore.ErrInvalidPhotoCheckout)
				require.ErrorContains(t, err, "before "+operation.name)
			})
		}
	}
}

func checkPhotoCheckoutStatusTracksOperationAcrossPauseAndFinish(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	albumAsset(t, s, "photo.jpg")
	checkout, op, _, err := s.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{All: true}, "checkout", "", 20)
	require.NoError(t, err)
	require.Equal(t, processingstore.StorageOperationKindPhotoCheckout, op.Kind)
	require.Equal(t, op.ID, checkout.OperationID)
	require.Equal(t, int64(1), op.TotalObjects)
	status, err := s.PhotoCheckoutStatus(t.Context(), checkout.ID, "", 100)
	require.NoError(t, err)
	require.Equal(t, checkout, status.Checkout)
	require.Equal(t, int64(1), status.Files)
	require.Equal(t, int64(20), status.Bytes)
	_, err = s.ClaimStorageOperation(t.Context(), op.ID)
	require.NoError(t, err)
	require.NoError(t, s.ClaimPhotoCheckout(t.Context(), checkout.ID, op.ID))
	require.NoError(t, s.DeferStorageOperation(t.Context(), op.ID, errors.New("waiting for readable lane controls")))
	paused, err := s.PhotoCheckout(t.Context(), checkout.ID)
	require.NoError(t, err)
	require.Equal(t, "queued", paused.State)
	require.Contains(t, paused.Error, "lane controls")
	list, err := s.ListPhotoCheckouts(t.Context())
	require.NoError(t, err)
	require.Equal(t, paused, list[0])
	_, err = s.ClaimStorageOperation(t.Context(), op.ID)
	require.NoError(t, err)
	resumed, err := s.PhotoCheckout(t.Context(), checkout.ID)
	require.NoError(t, err)
	require.Equal(t, "running", resumed.State)
	require.Empty(t, resumed.Error)
	entries := mustCheckoutEntries(t, s, checkout.ID)
	require.NoError(t, s.PublishPhotoCheckoutEntry(t.Context(), entries[0], func() (bool, error) { return true, nil }))
	status, err = s.PhotoCheckoutStatus(t.Context(), checkout.ID, "", 100)
	require.NoError(t, err)
	require.Equal(t, resumed, status.Checkout)
	require.Equal(t, int64(1), status.PublishedFiles)
	require.Equal(t, int64(20), status.PublishedBytes)
	pending, err := s.RetirePhotoCheckout(t.Context(), checkout.ID)
	require.NoError(t, err)
	require.True(t, pending.RetirementRequested)
	require.Nil(t, pending.RetiredAt)
	require.NoError(t, s.FinishStorageOperation(t.Context(), op.ID, StorageOperationFailed, "{}", "terminal error", time.Now().Add(time.Hour)))
	finished, err := s.PhotoCheckout(t.Context(), checkout.ID)
	require.NoError(t, err)
	require.Equal(t, string(StorageOperationFailed), finished.State)
	require.Equal(t, "terminal error", finished.Error)
	retired, err := s.RetirePhotoCheckout(t.Context(), checkout.ID)
	require.NoError(t, err)
	require.NotNil(t, retired.RetiredAt)
	finished.RetentionReleased = true
	finished.DestinationReserved = false
	finished.RetirementRequested = true
	finished.RetiredAt = retired.RetiredAt
	require.Equal(t, finished, retired)
	again, err := s.RetirePhotoCheckout(t.Context(), checkout.ID)
	require.NoError(t, err)
	require.Equal(t, retired, again)
	t.Run("status paging", func(t *testing.T) {
		albumAsset(t, s, "second.jpg")
		checkout := mustCheckout(t, s, photostore.PhotoCheckoutSelection{All: true}, "paged-checkout", "", 40)
		first, err := s.PhotoCheckoutStatus(t.Context(), checkout.ID, "", 1)
		require.NoError(t, err)
		require.Len(t, first.Entries, 1)
		require.Equal(t, int64(2), first.Files)
		require.Equal(t, first.Entries[0].FileID, first.NextAfter)
		last, err := s.PhotoCheckoutStatus(t.Context(), checkout.ID, first.NextAfter, 1)
		require.NoError(t, err)
		require.Len(t, last.Entries, 1)
		require.Empty(t, last.NextAfter)
		require.Greater(t, last.Entries[0].FileID, first.Entries[0].FileID)
	})
	t.Run("child operations preserve lifecycle", func(t *testing.T) {
		s := newStore(t)
		albumAsset(t, s, "partial.jpg")
		c, op, _, err := s.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{All: true}, "checkout", "identity", 20)
		require.NoError(t, err)
		require.NoError(t, s.ClaimPhotoCheckout(t.Context(), c.ID, op.ID))
		require.NoError(t, s.FinishPhotoCheckout(t.Context(), c.ID, op.ID, StorageOperationFailed, "{}", "partial", time.Now().Add(time.Hour)))
		c, op, err = s.PreparePhotoCheckoutOperation(t.Context(), photostore.PhotoCheckoutInspection{CheckoutID: c.ID}, processingstore.StorageOperationKindPhotoCheckoutRebind)
		require.NoError(t, err)
		require.NoError(t, s.BindPhotoCheckout(t.Context(), c.ID, "checkout", "identity", op.ID, nil))
		require.NoError(t, s.FinishPhotoCheckoutOperation(t.Context(), c, StorageOperationCompleted, "{}", ""))
		for _, creationState := range []string{"failed", "completed"} {
			outcome, operationError, wantError := StorageOperationCompleted, "", "partial"
			if creationState == "completed" {
				s = newStore(t)
				albumAsset(t, s, "photo.jpg")
				c, op, _, err = s.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{All: true}, "checkout", "identity", 100)
				require.NoError(t, err)
				require.NoError(t, s.FinishPhotoCheckout(t.Context(), c.ID, op.ID, StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour)))
				outcome, operationError, wantError = StorageOperationFailed, "working file changed", "working file changed"
			}
			for _, kind := range []string{processingstore.StorageOperationKindPhotoCheckoutScan, processingstore.StorageOperationKindPhotoCheckoutCommit} {
				c, op, err = s.PreparePhotoCheckoutOperation(t.Context(), photostore.PhotoCheckoutInspection{CheckoutID: c.ID}, kind)
				require.NoError(t, err)
				_, err = s.ClaimStorageOperation(t.Context(), op.ID)
				require.NoError(t, err)
				err = s.FinishPhotoCheckoutOperation(t.Context(), c, outcome, "{}", operationError)
				require.NoError(t, err)
				status, err := s.PhotoCheckoutStatus(t.Context(), c.ID, "", 100)
				require.NoError(t, err)
				require.Equal(t, creationState, status.Checkout.State, kind)
				require.Equal(t, wantError, status.Checkout.Error, kind)
				require.Equal(t, string(outcome), status.Checkout.LastOperationState)
				require.Equal(t, kind, status.Checkout.LastOperationKind)
			}
		}
	})
}

func checkPhotoCheckoutConflictsAndEntryPaths(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, tc := range []struct {
		name, sidecar, trashRole, captureDate string
		multipleSidecars                      bool
		paths                                 map[string]string
	}{
		{name: "separate ingests", sidecar: "IMG.ARW.XMP", captureDate: "2024-06-15", paths: map[string]string{"raw": "2024/06/15/%s/IMG.ARW", "jpeg": "2024/06/15/%s/IMG.JPG", "sidecar": "2024/06/15/%s/IMG.ARW.XMP"}},
		{name: "trashed target", sidecar: "IMG.ARW.XMP", trashRole: photostore.PhotoRoleRAW, paths: map[string]string{"jpeg": "undated/%s/IMG.JPG"}},
		{name: "explicit differently named sidecar", sidecar: "unrelated.XMP", paths: map[string]string{"raw": "undated/%s/IMG.ARW", "jpeg": "undated/%s/IMG.JPG", "sidecar": "undated/%s/unrelated.XMP"}},
		{name: "trashed conflicting sidecar", sidecar: "unrelated.XMP", trashRole: photostore.PhotoRoleSidecar, paths: map[string]string{"raw": "undated/%s/IMG.ARW", "jpeg": "undated/%s/IMG.JPG"}},
		{name: "multiple sidecars", multipleSidecars: true, paths: map[string]string{"raw": "undated/%s/IMG.ARW", "jpeg": "undated/%s/IMG.JPG", "first sidecar": "undated/%s/IMG.XMP", "second sidecar": "undated/%s/RENAMED.ARW.XMP"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)

			source := t.TempDir()
			run := mustIngestRun(t, s, "photo-import", source)
			members := []photostore.PhotoImportMember{
				photoImportTestMember(filepath.Join(source, "IMG.ARW"), photostore.PhotoRoleRAW, browseHash("raw"), "image/x-sony-arw"),
				photoImportTestMember(filepath.Join(source, "IMG.JPG"), photostore.PhotoRoleImage, browseHash("jpeg"), "image/jpeg"),
			}
			if tc.multipleSidecars {
				members = append(members, photoImportTestMember(filepath.Join(source, "IMG.XMP"), photostore.PhotoRoleSidecar, browseHash("first sidecar"), "application/rdf+xml"))
			}
			result := mustIngestGroup(t, s, run, photoImportTestGroup(members...))
			if tc.multipleSidecars {
				// An import adds a copy to the one sidecar, so a second sidecar is attached.
				run = mustIngestRun(t, s, "photo-import", source)
				node := mustIngestExact(t, s, run, s.RootID(), "RENAMED.ARW.XMP", browseHash("second sidecar"), 20, "application/rdf+xml", filepath.Join(source, "RENAMED.ARW.XMP"), "")
				target := fileByRole(result.Asset.Files, photostore.PhotoRoleRAW).ID
				result.Asset = mustAttach(t, s, result.Asset.ID, result.Asset.Revision, node.ID, photostore.PhotoRoleSidecar, &target)
			} else {
				run = mustIngestRun(t, s, "photo-import", source)
				node := mustIngestExact(t, s, run, s.RootID(), tc.sidecar, browseHash("sidecar"), 20, "application/rdf+xml", filepath.Join(source, tc.sidecar), "")
				target := fileByRole(result.Asset.Files, photostore.PhotoRoleRAW).ID
				result.Asset = mustAttach(t, s, result.Asset.ID, result.Asset.Revision, node.ID, photostore.PhotoRoleSidecar, &target)
				for i, file := range result.Asset.Files {
					node := mustNode(t, s, file.NodeID)
					node = mustMove(t, s, node.ID, s.RootID(), fmt.Sprintf("virtual-%d.dat", i), node.Revision)
					if file.Role == tc.trashRole {
						mustTrash(t, s, node.ID, node.Revision)
					}
				}
			}
			if tc.captureDate != "" {
				node := mustNode(t, s, fileByRole(result.Asset.Files, photostore.PhotoRoleRAW).NodeID)
				browsePhotoMetadata(t, s, node, tc.captureDate, photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp(tc.captureDate, tc.captureDate, document.SourceMetadataPrecisionDate, document.SourceMetadataTimezoneOmitted, "")))
			}
			checkout := mustCheckout(t, s, photostore.PhotoCheckoutSelection{AssetIDs: []string{result.Asset.ID}}, "checkout", "", 0)
			entries := mustCheckoutEntries(t, s, checkout.ID)
			expected := make(map[string]string, len(tc.paths))
			for _, file := range result.Asset.Files {
				node := mustNode(t, s, file.NodeID)
				for hash, template := range tc.paths {
					if node.BlobHash == browseHash(hash) {
						expected[file.ID] = fmt.Sprintf(template, result.Asset.ID)
					}
				}
			}
			require.Len(t, expected, len(tc.paths))
			actual := make(map[string]string, len(entries))
			for _, entry := range entries {
				actual[entry.FileID] = entry.Path
			}
			require.Equal(t, expected, actual)
		})
	}
	t.Run("first observation after replacement pruning and rename", func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		run := mustIngestRun(t, s, "photo-import", t.TempDir())
		source := filepath.Join(t.TempDir(), "camera")
		result := mustIngestGroup(t, s, run, photoImportTestGroup(
			photoImportTestMember(filepath.Join(source, "IMG.ARW"), photostore.PhotoRoleRAW, browseHash("raw"), "image/x-sony-arw"),
			photoImportTestMember(filepath.Join(source, "IMG.JPG"), photostore.PhotoRoleImage, browseHash("jpeg"), "image/jpeg"),
		))
		sidecarRun := mustIngestRun(t, s, "photo-import", source)
		sidecar := mustIngestExact(t, s, sidecarRun, s.RootID(), "IMG.ARW.XMP", browseHash("xmp"), 4, "application/rdf+xml", filepath.Join(source, "IMG.ARW.XMP"), "")
		target := fileByRole(result.Asset.Files, photostore.PhotoRoleRAW).ID
		result.Asset = mustAttach(t, s, result.Asset.ID, result.Asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &target)
		laterRun := mustIngestRun(t, s, "photo-import", "renamed duplicates")
		for _, observation := range []struct {
			run  photostore.IngestRun
			name string
		}{{run, "AAA"}, {laterRun, "RENAMED"}} {
			members := []photostore.PhotoImportMember{
				photoImportTestMember(filepath.Join(source, observation.name+".ARW"), photostore.PhotoRoleRAW, browseHash("raw"), "image/x-sony-arw"),
				photoImportTestMember(filepath.Join(source, observation.name+".JPG"), photostore.PhotoRoleImage, browseHash("jpeg"), "image/jpeg"),
			}
			if observation.name == "RENAMED" {
				members = append(members, photoImportTestMember(filepath.Join(source, "RENAMED.ARW.XMP"), photostore.PhotoRoleSidecar, browseHash("xmp"), "application/rdf+xml"))
			}
			duplicate := mustIngestGroup(t, s, observation.run, photoImportTestGroup(members...))
			require.Equal(t, result.Asset.ID, duplicate.Asset.ID)
		}
		raw := fileByRole(result.Asset.Files, photostore.PhotoRoleRAW)
		rawNode := mustNode(t, s, raw.NodeID)
		originalRAWVersion := rawNode.CurrentVersionID
		rawNode, _ = mustReplace(t, s, rawNode.ID, rawNode.Revision, browseHash("replacement raw"), 20, "image/x-sony-arw")
		pruned := mustPrune(t, s, rawNode.ID, rawNode.Revision, VersionPruneSelector{AllPrior: true})
		require.Zero(t, pruned.DeletedVersions)
		require.Len(t, pruned.DependencyRetained, 1)
		require.Equal(t, originalRAWVersion, pruned.DependencyRetained[0].ID)
		retained, err := s.ContentVersionByID(ctx, originalRAWVersion)
		require.NoError(t, err)
		require.Equal(t, originalRAWVersion, retained.ID)
		for i, node := range result.Nodes {
			node = mustNode(t, s, node.ID)
			mustMove(t, s, node.ID, s.RootID(), fmt.Sprintf("virtual-%d.%s", i, strings.TrimPrefix(filepath.Ext(node.Name), ".")), node.Revision)
		}
		checkout := mustCheckout(t, s, photostore.PhotoCheckoutSelection{AssetIDs: []string{result.Asset.ID}}, "checkout", "", 0)
		entries := mustCheckoutEntries(t, s, checkout.ID)
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, filepath.Base(entry.Path))
		}
		require.ElementsMatch(t, []string{"IMG.ARW", "IMG.JPG", "IMG.ARW.XMP"}, names)
	})
	for _, tc := range []struct{ name, sourcePath, basename string }{
		{"Windows source path", `C:\camera\capture.JPG`, "capture.JPG"},
		{"UNC source path", `\\camera\photos\capture.JPG`, "capture.JPG"},
		{"Unix source path with backslash", `/camera/foo\bar.JPG`, `foo\bar.JPG`},
		{"Unix source path with colon", `/camera/Trip: Day 1.jpg`, "Trip: Day 1.jpg"},
		{"node name fallback", "", "fallback.jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.HasPrefix(tc.sourcePath, "/camera/") {
				t.Skip("source basename is incompatible with Windows filenames")
			}
			s := newStore(t)
			ctx := t.Context()
			var asset photostore.PhotoAsset
			if tc.sourcePath == "" {
				asset = albumAsset(t, s, tc.basename)
				node := mustNode(t, s, asset.Files[0].NodeID)
				_, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent", SourceDescription: "synthetic", OriginalPath: filepath.Join(t.TempDir(), "ignored.jpg")})
				require.NoError(t, err)
			} else {
				run := mustIngestRun(t, s, "photo-import", t.TempDir())
				member := photoImportTestMember(tc.sourcePath, photostore.PhotoRoleImage, browseHash("capture"), "image/jpeg")
				member.Name = "renamed.JPG"
				result := mustIngestGroup(t, s, run, photoImportTestGroup(member))
				asset = result.Asset
			}
			checkout := mustCheckout(t, s, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
			entries := mustCheckoutEntries(t, s, checkout.ID)
			require.Len(t, entries, 1)
			require.Equal(t, "undated/"+asset.ID+"/"+tc.basename, entries[0].Path)
		})
	}
}

func checkPhotoCheckoutPreservesNodeBasenameWithoutProvenance(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("node basename is incompatible with Windows filenames")
	}
	s := newStore(t)

	asset := albumAsset(t, s, `C:\capture.jpg`)
	checkout := mustCheckout(t, s, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
	entries := mustCheckoutEntries(t, s, checkout.ID)
	require.Len(t, entries, 1)
	require.Equal(t, "undated/"+asset.ID+`/C:\capture.jpg`, entries[0].Path)
}

func checkPhotoCheckoutSkipsNamesTooLongForTheDestination(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	kept := albumAsset(t, s, "kept.jpg")
	tooLong := albumAsset(t, s, strings.Repeat("a", 252)+".jpg")
	// 404 UTF-8 bytes but 204 UTF-16 units, as a Windows source can record.
	wide := albumAsset(t, s, strings.Repeat("é", 200)+".jpg")
	checkout, _, estimate, err := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{kept.ID, tooLong.ID, wide.ID}}, "checkout", "", 0)
	require.NoError(t, err)
	skipped := map[string]string{}
	for _, skip := range checkout.SkippedPhotos {
		skipped[skip.AssetID] = skip.Reason
	}
	require.Contains(t, skipped[tooLong.ID], "too long")
	if runtime.GOOS == "windows" {
		require.NotContains(t, skipped, wide.ID)
		require.EqualValues(t, 2, estimate.Assets)
	} else {
		require.Contains(t, skipped[wide.ID], "too long")
		require.EqualValues(t, 1, estimate.Assets)
	}
	require.NotContains(t, skipped, kept.ID)
}

func checkPhotoCheckoutNamesURLImportsByDocument(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	source := "https://example.com/download?id=7&sig=" + strings.Repeat("a", 300)
	fetch := fmt.Sprintf(`{"version":1,"requested_url":%q,"final_url":"https://example.com/filing.png","fetched_at":"2026-10-01T12:34:56Z"}`, source)
	run := mustIngestRun(t, s, "url", fetch)
	node, _, err := s.IngestFile(ctx, run, s.RootID(), "filing.png", browseHash("png"), 20, "image/png", source, "")
	require.NoError(t, err)
	asset := mustAssetOf(t, s, node.ID)
	checkout := mustCheckout(t, s, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
	require.Empty(t, checkout.SkippedPhotos)
	entries := mustCheckoutEntries(t, s, checkout.ID)
	require.Len(t, entries, 1)
	require.Equal(t, "filing.png", path.Base(entries[0].Path))
}

func checkPhotoCheckoutEntryRequiresFrozenEligibleSource(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, mutation := range []string{"trashed", "retargeted", "unpublished", "detached own file"} {
		t.Run(mutation, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			source := t.TempDir()
			run := mustIngestRun(t, s, "photo-import", source)
			result := mustIngestGroup(t, s, run, photoImportTestGroup(
				photoImportTestMember(filepath.Join(source, "IMG.ARW"), photostore.PhotoRoleRAW, browseHash("raw"), "image/x-sony-arw"),
				photoImportTestMember(filepath.Join(source, "IMG.JPG"), photostore.PhotoRoleImage, browseHash("jpeg"), "image/jpeg"),
				photoImportTestMember(filepath.Join(source, "IMG.ARW.XMP"), photostore.PhotoRoleSidecar, browseHash("xmp"), "application/rdf+xml")))
			asset := result.Asset
			asset = mustSetDisplay(t, s, asset.ID, asset.Revision, new(fileByRole(asset.Files, photostore.PhotoRoleImage).ID))
			checkout := mustCheckout(t, s, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
			entries := mustCheckoutEntries(t, s, checkout.ID)
			sidecar := fileByRole(asset.Files, photostore.PhotoRoleSidecar)
			raw := fileByRole(asset.Files, photostore.PhotoRoleRAW)
			var err error
			if mutation == "detached own file" {
				mustDetach(t, s, asset.ID, asset.Revision, raw.ID, photostore.PhotoDetachOptions{ClearDependentSidecars: true})
				after := mustCheckoutEntries(t, s, checkout.ID)
				require.Equal(t, entries, after)
				for _, entry := range entries {
					if entry.FileID == raw.ID {
						err = s.PublishPhotoCheckoutEntry(ctx, entry, func() (bool, error) { t.Fatal("detached source installed"); return false, nil })
						require.ErrorIs(t, err, photostore.ErrPhotoCheckoutSourceUnavailable)
						return
					}
				}
				t.Fatal("frozen RAW entry missing")
			}
			var entry photostore.PhotoCheckoutEntry
			for _, e := range entries {
				if e.FileID == sidecar.ID {
					entry = e
				}
				if e.FileID == raw.ID && mutation != "unpublished" {
					require.NoError(t, s.PublishPhotoCheckoutEntry(ctx, e, func() (bool, error) { return true, nil }))
				}
			}
			require.Equal(t, new(raw.ID), entry.SidecarOfID)
			switch mutation {
			case "trashed":
				node, lookupErr := s.NodeByID(ctx, raw.NodeID)
				require.NoError(t, lookupErr)
				_, _, err = s.Trash(ctx, node.ID, node.Revision)
			case "retargeted":
				asset = mustDetach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoDetachOptions{})
				_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecar.NodeID, photostore.PhotoRoleSidecar, new(fileByRole(asset.Files, photostore.PhotoRoleImage).ID))
			}
			require.NoError(t, err)
			called := false
			err = s.PublishPhotoCheckoutEntry(ctx, entry, func() (bool, error) { called = true; return true, nil })
			require.ErrorIs(t, err, photostore.ErrPhotoCheckoutSourceUnavailable)
			require.False(t, called)
		})
	}
}

func TestPhotoCheckoutBackupRetentionAcrossLifecycleStates(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, state                           string
		published, uncertain, legacy, expired bool
	}{
		{name: "queued", state: "queued"},
		{name: "completed", state: "completed", published: true}, {name: "failed published", state: "failed", published: true},
		{name: "legacy export", state: "failed", published: true, legacy: true},
		{name: "failed unpublished", state: "failed"},
		{name: "running uncertain", state: "running", uncertain: true},
		{name: "expired cancelled uncertain", state: "cancelled", uncertain: true, expired: true},
	}
	for _, driver := range v090UpgradeDrivers() {
		t.Run(driver.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					s := newTestStoreWithDriver(t, driver.driver)
					ctx := t.Context()
					asset := albumAsset(t, s, "published.jpg")
					second := albumAsset(t, s, "unpublished.jpg")
					node := mustNode(t, s, asset.Files[0].NodeID)
					checkout, op, _, err := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID, second.ID}}, "checkout", "", 0)
					require.NoError(t, err)
					require.NoError(t, s.ClaimPhotoCheckout(ctx, checkout.ID, op.ID))
					entries := mustCheckoutEntries(t, s, checkout.ID)
					for _, entry := range entries {
						if entry.AssetID != asset.ID {
							continue
						}
						if tc.published {
							require.NoError(t, s.PublishPhotoCheckoutEntry(ctx, entry, func() (bool, error) { return true, nil }))
						}
						if tc.uncertain {
							require.NoError(t, s.AdvanceStorageOperation(ctx, op.ID, entry.FileID, 0, 0, 0, "{}"))
						}
					}
					retainUntil := time.Now().Add(time.Hour)
					if tc.expired {
						retainUntil = time.Now().Add(-time.Hour)
					}
					switch tc.state {
					case "queued":
						require.NoError(t, s.DeferStorageOperation(ctx, op.ID, errors.New("waiting")))
					case "completed", "failed", "cancelled":
						require.NoError(t, s.FinishPhotoCheckout(ctx, checkout.ID, op.ID, photostore.StorageOperationState(tc.state), "{}", "result", retainUntil))
					}
					updated, _ := mustReplace(t, s, node.ID, node.Revision, browseHash("replacement"), 30, "image/jpeg")
					unpublished := mustNode(t, s, second.Files[0].NodeID)
					unpublishedUpdated, _ := mustReplace(t, s, unpublished.ID, unpublished.Revision, browseHash("unpublished replacement"), 30, "image/jpeg")
					unpublishedSelector := VersionPruneSelector{VersionIDs: []string{unpublished.CurrentVersionID}}
					prunedUnpublished := tc.state == "failed"
					if prunedUnpublished {
						result := mustPrune(t, s, unpublished.ID, unpublishedUpdated.Revision, unpublishedSelector)
						require.Equal(t, 1, result.DeletedVersions)
					}
					if tc.expired {
						_, err = s.PruneExpiredStorageOperations(ctx, time.Now())
						require.NoError(t, err)
						_, err = s.StorageOperation(ctx, op.ID)
						require.NoError(t, err)
						held := mustPrune(t, s, node.ID, updated.Revision, VersionPruneSelector{VersionIDs: []string{node.CurrentVersionID}})
						require.Zero(t, held.DeletedVersions)
						require.Len(t, held.DependencyRetained, 1)
					}
					var exported bytes.Buffer
					require.NoError(t, s.ExportMetadata(ctx, &exported))
					if tc.legacy {
						require.Contains(t, exported.String(), `"base_held":true,`)
						legacy := strings.ReplaceAll(exported.String(), `"base_held":true,`, "")
						require.NotContains(t, legacy, `"base_held"`)
						exported.Reset()
						_, err := exported.WriteString(legacy)
						require.NoError(t, err)
					}
					restored := newTestStoreWithDriver(t, driver.driver)
					require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
					released := tc.legacy || !tc.published && !tc.uncertain
					if !prunedUnpublished && !tc.published {
						result := mustPrune(t, restored, unpublished.ID, unpublishedUpdated.Revision, unpublishedSelector)
						require.Equal(t, 1, result.DeletedVersions)
					}
					selector := VersionPruneSelector{VersionIDs: []string{node.CurrentVersionID}}
					pruned := mustPrune(t, restored, node.ID, updated.Revision, selector)
					if released {
						require.Equal(t, 1, pruned.DeletedVersions)
					} else {
						require.Zero(t, pruned.DeletedVersions)
						require.Len(t, pruned.DependencyRetained, 1)
						_, err = restored.RetirePhotoCheckout(ctx, checkout.ID)
						require.NoError(t, err)
						if tc.expired {
							_, err = s.RetirePhotoCheckout(ctx, checkout.ID)
							require.NoError(t, err)
							_, err = s.PruneExpiredStorageOperations(ctx, time.Now())
							require.NoError(t, err)
							_, err = s.StorageOperation(ctx, op.ID)
							require.ErrorIs(t, err, corestore.ErrNotFound)
						}
						pruned = mustPrune(t, restored, node.ID, updated.Revision, selector)
						require.Equal(t, 1, pruned.DeletedVersions)
					}
				})
			}
		})
	}
}

func TestPhotoCheckoutPublicationOrdersEligibilityMutationsAndRecordsCancellation(t *testing.T) {
	t.Parallel()
	for _, mutation := range []string{"hide", "exclude", "photo trash", "node trash", "path trash"} {
		t.Run(mutation, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			asset := albumAsset(t, s, "photo.jpg")
			other := albumAsset(t, s, "other.jpg")
			require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
			checkout, _, _, err := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
			require.NoError(t, err)
			entries, err := s.PhotoCheckoutEntries(ctx, checkout.ID)
			require.NoError(t, err)
			folder, err := s.MkdirAll(ctx, "/photos-to-trash")
			require.NoError(t, err)
			if mutation == "path trash" {
				node, err := s.NodeByID(ctx, asset.Files[0].NodeID)
				require.NoError(t, err)
				_, _, err = s.Move(ctx, node.ID, folder.ID, node.Name, node.Revision)
				require.NoError(t, err)
			}
			exercise := func(t *testing.T, ctx context.Context, waitSynchronously bool) {
				t.Helper()
				started, release := make(chan struct{}), make(chan struct{})
				var once sync.Once
				releaseInstall := func() { once.Do(func() { close(release) }) }
				defer releaseInstall()
				published := make(chan error, 1)
				go func() {
					published <- s.PublishPhotoCheckoutEntry(ctx, entries[0], func() (bool, error) { close(started); <-release; return true, nil })
				}()
				<-started
				changed := make(chan error, 1)
				attempting := make(chan struct{})
				go func() {
					close(attempting)
					var err error
					switch mutation {
					case "hide":
						_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
					case "exclude":
						_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
					case "photo trash":
						_, err = s.TrashPhotoAsset(ctx, asset.ID, asset.Revision)
					case "node trash":
						_, _, err = s.Trash(ctx, asset.Files[0].NodeID, corestore.UnconditionalRev)
					case "path trash":
						_, _, err = s.TrashPath(ctx, "/photos-to-trash")
					}
					changed <- err
				}()
				<-attempting
				if waitSynchronously {
					synctest.Wait()
					select {
					case err := <-changed:
						t.Fatalf("eligibility changed during installation: %v", err)
					default:
					}
				} else {
					// Trash waits on the tree RWMutex, which synctest cannot see
					// as durably blocked. A queued writer makes TryRLock fail.
					for s.PhotoPublicationTreeMu.TryRLock() {
						s.PhotoPublicationTreeMu.RUnlock()
						select {
						case err := <-changed:
							t.Fatalf("eligibility changed during installation: %v", err)
						default:
						}
						runtime.Gosched()
					}
				}
				_, err := s.SetPhotoAssetExcluded(ctx, other.ID, other.Revision, true)
				require.NoError(t, err)
				releaseInstall()
				require.NoError(t, <-published)
				require.NoError(t, <-changed)
				err = s.PublishPhotoCheckoutEntry(ctx, entries[0], func() (bool, error) { t.Fatal("ineligible source installed"); return false, nil })
				require.ErrorIs(t, err, photostore.ErrPhotoCheckoutSourceUnavailable)
			}
			if mutation == "node trash" || mutation == "path trash" {
				exercise(t, t.Context(), false)
			} else {
				synctest.Test(t, func(t *testing.T) { exercise(t, t.Context(), true) })
			}
		})
	}
	t.Run("cancelled installation stays published", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		asset := albumAsset(t, s, "photo.jpg")
		checkout := mustCheckout(t, s, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
		entries := mustCheckoutEntries(t, s, checkout.ID)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := s.PublishPhotoCheckoutEntry(ctx, entries[0], func() (bool, error) { cancel(); return true, context.Canceled })
		require.ErrorIs(t, err, context.Canceled)
		status, err := s.PhotoCheckoutStatus(t.Context(), checkout.ID, "", 100)
		require.NoError(t, err)
		require.Equal(t, int64(1), status.PublishedFiles)
	})
}

// Recovery must retain an uncertain copy's base after reconciliation clears
// the durable publication intent, even when publication was never recorded.
func checkPreserveUncertainPhotoCheckoutHoldsSurvivesClearedPublication(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "photo.jpg")
	node := mustNode(t, s, asset.Files[0].NodeID)
	checkout, op, _, err := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
	require.NoError(t, err)
	require.NoError(t, s.ClaimPhotoCheckout(ctx, checkout.ID, op.ID))
	entries := mustCheckoutEntries(t, s, checkout.ID)
	// Interrupt at the external-copy boundary, after intent is committed but
	// before completion can set published or base_held. Recovery sees this
	// same state if the process stops after installing the working copy.
	require.PanicsWithValue(t, "copy interrupted", func() {
		_ = s.PublishPhotoCheckoutEntry(ctx, entries[0], func() (bool, error) { panic("copy interrupted") })
	})

	require.NoError(t, s.PreserveUncertainPhotoCheckoutHolds(ctx, checkout.ID, op.ID))
	require.NoError(t, s.ObservePhotoCheckout(ctx, checkout.ID, op.ID, nil))
	require.NoError(t, s.FinishPhotoCheckout(ctx, checkout.ID, op.ID, StorageOperationFailed, "{}", "destination unreachable", time.Now().Add(time.Hour)))

	entries = mustCheckoutEntries(t, s, checkout.ID)
	require.False(t, entries[0].Published, "publication can no longer be confirmed")

	updated, _ := mustReplace(t, s, node.ID, node.Revision, browseHash("replacement"), 30, "image/jpeg")
	selector := VersionPruneSelector{VersionIDs: []string{node.CurrentVersionID}}
	pruned := mustPrune(t, s, node.ID, updated.Revision, selector)
	require.Zero(t, pruned.DeletedVersions, "an uncertain copy must keep its source base until retirement")
	require.Len(t, pruned.DependencyRetained, 1)

	_, err = s.RetirePhotoCheckout(ctx, checkout.ID)
	require.NoError(t, err)
	pruned = mustPrune(t, s, node.ID, updated.Revision, selector)
	require.Equal(t, 1, pruned.DeletedVersions, "retirement releases the hold")
}

func checkPhotoCheckoutRetireAfterAuditActivation(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "photo.jpg")
	checkout, operation, _, err := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
	require.NoError(t, err)
	require.NoError(t, s.FinishPhotoCheckout(ctx, checkout.ID, operation.ID, StorageOperationCompleted, "{}", "", time.Time{}))
	seedInitialAuditAuthority(t, s, s.RootID())
	retired, err := s.RetirePhotoCheckout(ctx, checkout.ID)
	require.NoError(t, err)
	require.NotNil(t, retired.RetiredAt)
	require.True(t, retired.RetentionReleased)
	persisted, err := s.PhotoCheckout(ctx, checkout.ID)
	require.NoError(t, err)
	require.Equal(t, retired, persisted)
}

func checkPhotoCheckoutYearFolderUsesTimelineDay(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	run := mustIngestRun(t, s, "photo-import", t.TempDir())
	node := mustIngestExact(t, s, run, s.RootID(), "photo.jpg", browseHash("mtime-photo"), 1, "image/jpeg", "photo.jpg", "2026-03-14T12:00:00Z")
	asset := mustAssetOf(t, s, node.ID)
	checkout := mustCheckout(t, s, photostore.PhotoCheckoutSelection{Years: &photostore.PhotoCheckoutYears{From: 2026, To: 2026}}, t.TempDir(), "", 0)
	entries := mustCheckoutEntries(t, s, checkout.ID)
	require.Len(t, entries, 1)
	require.Equal(t, "2026/03/14/"+asset.ID+"/photo.jpg", entries[0].Path)
}

// Creation resolves the selection without the write lock. A base purged
// before the lock must not be frozen into a checkout.
func checkPhotoCheckoutCreationRejectsSelectionPurgedBeforeCommit(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	kept := albumAsset(t, s, "kept.jpg")
	purged := albumAsset(t, s, "purged.jpg")
	selection := photostore.PhotoCheckoutSelection{AssetIDs: []string{kept.ID, purged.ID}}
	var entries []photostore.PhotoCheckoutEntry
	var estimate photostore.PhotoCheckoutEstimate
	require.NoError(t, s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		entries, estimate, err = s.CheckoutEntriesTx(ctx, tx, selection)
		return err
	}))
	require.Len(t, entries, 2)
	node := mustNode(t, s, purged.Files[0].NodeID)
	mustTrash(t, s, node.ID, node.Revision)
	_, err := s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)

	checkout, operation, _, err := s.insertPhotoCheckout(ctx, selection, "checkout", "", 0, func(*sql.Tx) ([]photostore.PhotoCheckoutEntry, photostore.PhotoCheckoutEstimate, error) {
		return entries, estimate, nil
	})
	require.ErrorIs(t, err, photostore.ErrPhotoCheckoutSelectionStale)
	_, err = s.PhotoCheckout(ctx, checkout.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.StorageOperation(ctx, operation.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	checkouts, err := s.ListPhotoCheckouts(ctx)
	require.NoError(t, err)
	require.Empty(t, checkouts)

	checkout, operation, createdEstimate, err := s.CreatePhotoCheckout(ctx, selection, "checkout", "", 0)
	require.NoError(t, err)
	require.NotEmpty(t, operation.ID)
	require.Equal(t, int64(1), createdEstimate.Files)
	frozen := mustCheckoutEntries(t, s, checkout.ID)
	require.Len(t, frozen, 1)
	require.Equal(t, kept.Files[0].ID, frozen[0].FileID)
}

func checkPhotoCheckoutSkipsDuplicateNamesWithBoundedDetails(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	good := albumAsset(t, s, "good.jpg")
	duplicateAssets := map[string][]string{}
	for i := range 25 {
		var assets []photostore.PhotoAsset
		for _, folder := range []string{"first", "second"} {
			name := fmt.Sprintf("%s-%d", folder, i)
			dir := mustDir(t, s, s.RootID(), name)
			node := mustFile(t, s, dir.ID, "photo.jpg", browseHash(name), 20, "image/jpeg")
			asset := mustAssetOf(t, s, node.ID)
			assets = append(assets, asset)
		}
		first, second := assets[0], assets[1]
		mustDetach(t, s, second.ID, second.Revision, second.Files[0].ID, photostore.PhotoDetachOptions{})
		first = mustAttach(t, s, first.ID, first.Revision, second.Files[0].NodeID, photostore.PhotoRoleImage, nil)
		duplicateAssets[first.ID] = []string{first.Files[0].ID, first.Files[1].ID}
	}
	selection := photostore.PhotoCheckoutSelection{All: true}
	estimate, err := s.EstimatePhotoCheckout(t.Context(), selection)
	require.NoError(t, err)
	require.Equal(t, int64(1), estimate.Assets)
	require.Equal(t, int64(1), estimate.Files)
	require.Equal(t, int64(20), estimate.Bytes)
	require.Equal(t, int64(25), estimate.SkippedPhotoCount)
	require.Len(t, estimate.SkippedPhotos, 20)
	for _, skip := range estimate.SkippedPhotos {
		require.Contains(t, duplicateAssets[skip.AssetID], skip.FileID)
		require.Equal(t, "photo.jpg", skip.Name)
		require.Contains(t, skip.Reason, "has the same name")
	}
	checkout, _, createdEstimate, err := s.CreatePhotoCheckout(t.Context(), selection, "checkout", "", 20)
	require.NoError(t, err)
	require.Equal(t, estimate, createdEstimate)
	require.Equal(t, int64(25), checkout.SkippedPhotoCount)
	require.Equal(t, estimate.SkippedPhotos, checkout.SkippedPhotos)
	persisted, err := s.PhotoCheckout(ctx, checkout.ID)
	require.NoError(t, err)
	require.Equal(t, checkout.SkippedPhotoCount, persisted.SkippedPhotoCount)
	require.Equal(t, checkout.SkippedPhotos, persisted.SkippedPhotos)

	status, err := s.PhotoCheckoutStatus(ctx, checkout.ID, "", 100)
	require.NoError(t, err)
	listed, err := s.ListPhotoCheckouts(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	for _, actual := range []photostore.PhotoCheckout{status.Checkout, listed[0]} {
		require.Equal(t, int64(25), actual.SkippedPhotoCount)
		require.Equal(t, estimate.SkippedPhotos, actual.SkippedPhotos)
	}

	entries := mustCheckoutEntries(t, s, checkout.ID)
	require.Len(t, entries, 1)
	require.Equal(t, good.ID, entries[0].AssetID)
	var duplicateIDs []string
	for id := range duplicateAssets {
		duplicateIDs = append(duplicateIDs, id)
	}
	for _, test := range []struct {
		name      string
		selection photostore.PhotoCheckoutSelection
		skips     []photostore.PhotoCheckoutSkip
	}{
		{"one skipped photo", photostore.PhotoCheckoutSelection{AssetIDs: []string{estimate.SkippedPhotos[0].AssetID}}, estimate.SkippedPhotos[:1]},
		{"all skipped photos", photostore.PhotoCheckoutSelection{AssetIDs: duplicateIDs}, estimate.SkippedPhotos},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, estimateErr := s.EstimatePhotoCheckout(ctx, test.selection)
			checkout, _, _, createErr := s.CreatePhotoCheckout(ctx, test.selection, "checkout", "", 0)
			require.Empty(t, checkout.ID)
			require.ErrorIs(t, createErr, photostore.ErrInvalidPhotoCheckout)
			require.ErrorIs(t, estimateErr, photostore.ErrInvalidPhotoCheckout)
			require.Equal(t, len(test.skips), strings.Count(estimateErr.Error(), "has the same name"))
			for _, skip := range test.skips {
				require.ErrorContains(t, estimateErr, skip.AssetID)
				require.ErrorContains(t, estimateErr, skip.FileID)
				require.ErrorContains(t, estimateErr, "photo.jpg")
				require.ErrorContains(t, estimateErr, skip.Reason)
			}
		})
	}
	t.Run("invalid Windows filenames", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("Windows filename policy")
		}
		s := newStore(t)
		albumAsset(t, s, "first?.jpg")
		for _, name := range []string{"second:.jpg", "valid.jpg"} {
			mustFile(t, s, s.RootID(), name, browseHash(name), 10, "image/jpeg")
		}
		selection := photostore.PhotoCheckoutSelection{All: true}
		estimate, err := s.EstimatePhotoCheckout(t.Context(), selection)
		require.NoError(t, err)
		require.Equal(t, int64(2), estimate.SkippedPhotoCount)
		var skippedNames []string
		for _, skipped := range estimate.SkippedPhotos {
			skippedNames = append(skippedNames, skipped.Name)
		}
		require.ElementsMatch(t, []string{"first?.jpg", "second:.jpg"}, skippedNames)
		checkout, _, createdEstimate, err := s.CreatePhotoCheckout(t.Context(), selection, "checkout", "", 100)
		require.NoError(t, err)
		require.Equal(t, estimate, createdEstimate)
		entries := mustCheckoutEntries(t, s, checkout.ID)
		require.Len(t, entries, 1)
		require.Equal(t, "valid.jpg", filepath.Base(entries[0].Path))
	})
}

func TestPhotoCheckoutObservationBatchesKeepSummaryAndRollback(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for i := range 258 {
		albumAsset(t, s, fmt.Sprintf("photo-%03d.jpg", i))
	}
	c := mustCheckout(t, s, photostore.PhotoCheckoutSelection{All: true}, "checkout", "identity", 1<<30)
	entries := mustCheckoutEntries(t, s, c.ID)
	require.Len(t, entries, 258)
	observations := make([]photostore.PhotoCheckoutObservation, 0, len(entries))
	for i, e := range entries {
		observation := photostore.PhotoCheckoutObservation{FileID: e.FileID, State: "missing"}
		if i < 129 {
			observation.Identity, observation.Hash, observation.Size, observation.State = "file-identity", e.Hash, e.Size, "edited"
		}
		observations = append(observations, observation)
	}
	// Without statistics, SQLite must drive the join from the small batch,
	// seeking each entry by its complete key instead of scanning the checkout.
	batch, err := json.Marshal(observations[:256])
	require.NoError(t, err)
	rows, err := s.DB.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+s.PhotoCheckoutObservationsSQL(false), string(batch), c.ID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Regexp(t, `SEARCH matched .*\(checkout_id=\? AND file_id=\?\)`, strings.Join(plan, "\n"))
	require.NoError(t, s.ObservePhotoCheckoutEntries(t.Context(), c.ID, "identity", observations))
	counts, paths, err := s.PhotoCheckoutWorkingSummary(t.Context(), c.ID, 10)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"clean": 129, "missing": 129}, counts)
	require.Len(t, paths, 10)
	for i, path := range paths {
		require.Equal(t, entries[129+i].Path, path.Path)
		require.Equal(t, "missing", path.WorkingState)
	}
	observations[0].Hash, observations[0].State = "", "pending"
	// Refuse an update in the second batch after the first batch changed a row.
	mustExec(t, s.DB, fmt.Sprintf(`CREATE TRIGGER fail_checkout_observation BEFORE UPDATE ON photo_checkout_entries WHEN NEW.file_id='%s' BEGIN SELECT RAISE(ABORT, 'observation write refused'); END`, entries[257].FileID))
	require.ErrorContains(t, s.ObservePhotoCheckoutEntries(t.Context(), c.ID, "identity", observations), "observation write refused")
	counts, _, err = s.PhotoCheckoutWorkingSummary(t.Context(), c.ID, 10)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"clean": 129, "missing": 129}, counts)
	mustExec(t, s.DB, `DROP TRIGGER fail_checkout_observation`)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.ObservePhotoCheckoutEntries(ctx, c.ID, "identity", observations), context.Canceled)
	counts, _, err = s.PhotoCheckoutWorkingSummary(t.Context(), c.ID, 10)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"clean": 129, "missing": 129}, counts)
}

func checkPhotoCheckoutScanOrCommitRequiresReservation(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, kind := range []string{processingstore.StorageOperationKindPhotoCheckoutScan, processingstore.StorageOperationKindPhotoCheckoutCommit} {
		t.Run(kind, func(t *testing.T) {
			s := newStore(t)
			albumAsset(t, s, "photo.jpg")
			c, op, _, err := s.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{All: true}, "checkout", "identity", 100)
			require.NoError(t, err)
			require.NoError(t, s.FinishPhotoCheckout(t.Context(), c.ID, op.ID, StorageOperationCancelled, "{}", "cancelled", time.Now().Add(time.Hour)))
			_, _, err = s.PreparePhotoCheckoutOperation(t.Context(), photostore.PhotoCheckoutInspection{CheckoutID: c.ID}, kind)
			require.ErrorIs(t, err, photostore.ErrInvalidPhotoCheckout)
		})
	}
}
