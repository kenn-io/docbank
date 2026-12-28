package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
)

func TestPackageBrowseRoutesPreserveScopedAuthority(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	received, rowID, raw := seedBrowseReceivedPackage(t, catalog, false)
	produced := seedBrowseProducedPackage(t, catalog)

	list := srv.get(t, "/api/v1/packages?limit=1")
	first := decodeRecorded[api.PackagePage](t, http.StatusOK, list)
	require.Len(t, first.Items, 1)
	require.NotEmpty(t, first.NextAfter)
	second := srv.get(t, "/api/v1/packages?limit=1&after="+first.NextAfter)
	remaining := decodeRecorded[api.PackagePage](t, http.StatusOK, second)
	require.Len(t, remaining.Items, 1)
	assert.ElementsMatch(t, []string{received.PackageID, produced.PackageID},
		[]string{first.Items[0].PackageID, remaining.Items[0].PackageID})

	detail := srv.get(t, "/api/v1/packages/by-id/"+received.PackageID)
	packageDetail := decodeRecorded[productionstore.Package](t, http.StatusOK, detail)
	assert.Equal(t, received.PackageID, packageDetail.PackageID)
	assert.Equal(t, "received", packageDetail.Direction)

	members := srv.get(t, "/api/v1/packages/by-id/"+produced.PackageID+"/members?limit=1")
	memberPage := decodeRecorded[api.PackageMemberPage](t, http.StatusOK, members)
	require.Len(t, memberPage.Items, 1)
	assert.Equal(t, 1, memberPage.Items[0].Ordinal)
	assert.Equal(t, "produced.txt", memberPage.Items[0].DisplayName)

	labels := srv.get(t, "/api/v1/packages/label-candidates?label=EXT000001&package_id="+
		received.PackageID+"&label_set=sender&provenance=received&limit=1")
	labelPage := decodeRecorded[api.PackageLabelCandidatePage](t, http.StatusOK, labels)
	require.Len(t, labelPage.Items, 1)
	assert.Equal(t, received.PackageID, labelPage.Items[0].PackageID)
	assert.Equal(t, "EXT000001", labelPage.Items[0].Label)
	assert.Empty(t, labelPage.NextCursor)

	timeline := srv.get(t, "/api/v1/packages/by-id/"+received.PackageID+"/timeline-inputs?limit=1")
	timelinePage := decodeRecorded[api.PackageTimelineInputPage](t, http.StatusOK, timeline)
	require.Len(t, timelinePage.Items, 1)
	assert.Equal(t, rowID, timelinePage.Items[0].RowID)
	assert.Equal(t, raw, timelinePage.Items[0].RawJSON)
	assert.Equal(t, "UTC", timelinePage.Items[0].DeclaredTimezone)

	record := srv.get(t, "/api/v1/packages/by-id/"+received.PackageID+"/records/"+rowID)
	recordDetail := decodeRecorded[api.PackageRecord](t, http.StatusOK, record)
	assert.Equal(t, rowID, recordDetail.RowID)
	assert.Equal(t, raw, recordDetail.RawJSON)
	assert.Equal(t, "VOL001/DATA/received.dat", recordDetail.LoadFile)

	catalogResponse := srv.get(t, "/api/v1/packages/field-catalog")
	fieldCatalog := decodeRecorded[api.PackageFieldCatalog](t, http.StatusOK, catalogResponse)
	assert.NotEmpty(t, fieldCatalog.Fields)
	assert.Contains(t, fieldCatalog.Fields, loadfile.CatalogEntry{
		Canonical: "loadfile.label.begin", Aliases: []string{"BEGBATES", "BEGDOC", "Begin Doc"},
	})
}

func TestPackageRecordRouteWithholdsSensitiveRowsFromBrowserSessions(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	received, rowID, raw := seedBrowseReceivedPackage(t, catalog, true)

	path := "/api/v1/packages/by-id/" + received.PackageID + "/records/" + rowID
	master := srv.get(t, path)
	full := decodeRecorded[api.PackageRecord](t, http.StatusOK, master)
	assert.Equal(t, raw, full.RawJSON)

	browser := srv.call(t, http.MethodGet, path, "",
		map[string]string{"X-Api-Key": "", api.WebSessionHeader: packageBrowserToken(t, srv)})
	redacted := decodeRecorded[api.PackageRecord](t, http.StatusOK, browser)
	assert.True(t, redacted.Sensitive)
	assert.Empty(t, redacted.RawJSON)
}

func TestPackageBrowseRoutesEnforceBoundsAndIdentity(t *testing.T) {
	t.Parallel()
	srv, _ := newPackageTestServer(t)
	for _, path := range []string{
		"/api/v1/packages?limit=251",
		"/api/v1/packages/by-id/" + uuid.NewString() + "/members?after_ordinal=-1",
		"/api/v1/packages/label-candidates",
		"/api/v1/packages/label-candidates?label=EXT000001&limit=0",
		"/api/v1/packages/by-id/" + uuid.NewString() + "/timeline-inputs?limit=251",
		"/api/v1/packages/by-id/" + uuid.NewString() + "/records/not-a-record-id",
	} {
		response := srv.get(t, path)
		assert.Equal(t, http.StatusUnprocessableEntity, response.Code, "%s: %s", path, response.Body.String())
	}
	missing := srv.get(t, "/api/v1/packages/by-id/"+uuid.NewString())
	assert.Equal(t, http.StatusNotFound, missing.Code, missing.Body.String())
}

func TestPackageCustodianAndPeopleRoutesReturnCandidatesBeforeExactMutation(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	pkg, rowID, _ := seedBrowseReceivedPackage(t, catalog, false)
	person, err := catalog.CreatePerson(t.Context(), "Synthetic Custodian", "operator")
	require.NoError(t, err)
	assignment, err := catalog.SetCustodian(t.Context(), peoplestore.CustodianRequest{
		Scope:    peoplestore.CustodianScope{Kind: "package", PackageID: pkg.PackageID, PackageRecordID: rowID, HasPackageRecordID: true},
		RawLabel: "Sender Owner", Rank: "primary", Basis: "package_column", SourceRef: "CUSTODIAN", IfMatchRevision: 1,
	})
	require.NoError(t, err)
	packageDefault, err := catalog.SetCustodian(t.Context(), peoplestore.CustodianRequest{
		Scope:    peoplestore.CustodianScope{Kind: "package", PackageID: pkg.PackageID},
		RawLabel: "Package Default", Rank: "primary", Basis: "transfer_record", SourceRef: "receipt", IfMatchRevision: 1,
	})
	require.NoError(t, err)

	people := srv.get(t, "/api/v1/people?query=synthetic&limit=10")
	peoplePage := decodeRecorded[api.PersonPage](t, http.StatusOK, people)
	require.Len(t, peoplePage.Items, 1)
	assert.Equal(t, person.PersonID, peoplePage.Items[0].PersonID)

	custodians := srv.get(t, "/api/v1/packages/by-id/"+pkg.PackageID+"/custodians?row_id="+rowID+"&unresolved_only=true&limit=10")
	custodianPage := decodeRecorded[api.CustodianPage](t, http.StatusOK, custodians)
	require.Len(t, custodianPage.Items, 1)
	assert.Equal(t, assignment.AssignmentID, custodianPage.Items[0].AssignmentID)
	defaults := srv.get(t, "/api/v1/packages/by-id/"+pkg.PackageID+"/custodians?limit=10")
	require.Equal(t, http.StatusOK, defaults.Code, defaults.Body.String())
	require.NoError(t, json.Unmarshal(defaults.Body.Bytes(), &custodianPage))
	require.Len(t, custodianPage.Items, 1)
	assert.Equal(t, packageDefault.AssignmentID, custodianPage.Items[0].AssignmentID)

	resolved := srv.call(t, http.MethodPost, "/api/v1/packages/custodians/"+assignment.AssignmentID+"/resolve",
		mustPackageJSON(t, api.CustodianResolveRequest{PersonID: person.PersonID, IfMatchRevision: assignment.Revision}), nil)
	linked := decodeRecorded[api.CustodianAssignment](t, http.StatusOK, resolved)
	assert.Equal(t, person.PersonID, linked.PersonID)
	assert.Equal(t, "Sender Owner", linked.RawLabel)

	operator := srv.call(t, http.MethodPut, "/api/v1/packages/by-id/"+pkg.PackageID+"/custodian",
		mustPackageJSON(t, api.PackageCustodianRequest{RowID: new(rowID), RawLabel: "Operator", IfMatchRevision: 1}), nil)
	assert.Equal(t, http.StatusConflict, operator.Code, operator.Body.String())
}

func TestPackageCustodianResolveRejectsOtherScopes(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	pkg, _, _ := seedBrowseReceivedPackage(t, catalog, false)
	run, err := catalog.BeginIngest(t.Context(), "manual", "synthetic collection")
	require.NoError(t, err)
	hash, size, err := catalog.Blobs.WriteContext(t.Context(), strings.NewReader("synthetic document"))
	require.NoError(t, err)
	node, err := catalog.IngestFileExact(t.Context(), run, catalog.RootID(), "ordinary.txt",
		hash, size, "text/plain", "ordinary.txt", "")
	require.NoError(t, err)
	original, err := catalog.CreatePerson(t.Context(), "Synthetic Original", "operator")
	require.NoError(t, err)
	replacement, err := catalog.CreatePerson(t.Context(), "Synthetic Replacement", "operator")
	require.NoError(t, err)

	for _, scope := range []peoplestore.CustodianScope{
		{Kind: "package", PackageID: pkg.PackageID},
		{Kind: "collection", IngestID: run.ID()},
		{Kind: "document", NodeID: node.ID, ContentVersionID: node.CurrentVersionID},
	} {
		t.Run(scope.Kind, func(t *testing.T) {
			assignment, err := catalog.SetCustodian(t.Context(), peoplestore.CustodianRequest{
				Scope: scope, PersonID: original.PersonID, RawLabel: "Synthetic claim",
				Rank: "primary", Basis: "operator_assigned", SourceRef: "synthetic", IfMatchRevision: 1,
			})
			require.NoError(t, err)
			response := srv.call(t, http.MethodPost,
				"/api/v1/packages/custodians/"+assignment.AssignmentID+"/resolve",
				mustPackageJSON(t, api.CustodianResolveRequest{
					PersonID: replacement.PersonID, IfMatchRevision: assignment.Revision,
				}), nil)
			after, _, err := catalog.Custodians(t.Context(), scope, false, 10, 0)
			require.NoError(t, err)
			require.Len(t, after, 1)
			require.NotNil(t, after[0].PersonID)
			if scope.Kind == "package" {
				assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
				assert.Equal(t, replacement.PersonID, *after[0].PersonID)
				assert.Equal(t, assignment.Revision+1, after[0].Revision)
			} else {
				assert.Equal(t, http.StatusNotFound, response.Code, response.Body.String())
				assert.Equal(t, original.PersonID, *after[0].PersonID)
				assert.Equal(t, assignment.Revision, after[0].Revision)
			}
		})
	}
}

func TestPeopleCursorRejectsChangedQuery(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	for _, name := range []string{"Ada One", "Ada Two", "Beth Three"} {
		_, err := catalog.CreatePerson(t.Context(), name, "operator")
		require.NoError(t, err)
	}
	for _, query := range []string{"", "Ada"} {
		t.Run("query="+query, func(t *testing.T) {
			path := "/api/v1/people?query=" + url.QueryEscape(query)
			response := srv.get(t, path+"&limit=1")
			first := decodeRecorded[api.PersonPage](t, http.StatusOK, response)
			require.Len(t, first.Items, 1)
			require.Equal(t, "Ada One", first.Items[0].DisplayName)
			require.NotEmpty(t, first.NextCursor)
			response = srv.get(t, path+"&limit=10&cursor="+first.NextCursor)
			remaining := decodeRecorded[api.PersonPage](t, http.StatusOK, response)
			require.NotEmpty(t, remaining.Items)
			require.Equal(t, "Ada Two", remaining.Items[0].DisplayName)
			require.Empty(t, remaining.NextCursor)
			for _, changed := range []string{"", "Ada", "Beth"} {
				if changed == query {
					continue
				}
				response := srv.get(t, "/api/v1/people?query="+url.QueryEscape(changed)+"&cursor="+first.NextCursor)
				assert.Equal(t, http.StatusUnprocessableEntity, response.Code, "query=%q: %s", changed, response.Body.String())
			}
		})
	}
}

func TestPackageLabelCursorContinuesWithMaximumFilters(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	pkg, rowID, _ := seedBrowseReceivedPackage(t, catalog, false)
	occurrenceID := productionstore.PackageOccurrenceID(pkg.PackageID, rowID)
	received, err := catalog.PackageLabels(t.Context(), pkg.PackageID, occurrenceID)
	require.NoError(t, err)
	require.Len(t, received, 1)
	label, labelSet := strings.Repeat("\x01", 256), strings.Repeat("\x02", 256)
	assigned := make([]productionstore.PackageLabelRow, 0, 2)
	for _, endpoint := range []string{"begin", "end"} {
		assigned = append(assigned, productionstore.PackageLabelRow{
			PackageID: pkg.PackageID, Provenance: "assigned", LabelSet: labelSet,
			Label: label, OccurrenceID: occurrenceID,
			ContentVersionID: received[0].ContentVersionID, PageState: "unknown", Endpoint: endpoint,
		})
	}
	require.NoError(t, catalog.AssignPackageLabels(t.Context(), pkg.PackageID, occurrenceID,
		received[0].ContentVersionID, assigned))
	path := "/api/v1/packages/label-candidates?label=" + url.QueryEscape(label) +
		"&package_id=" + pkg.PackageID + "&label_set=" + url.QueryEscape(labelSet) + "&provenance=assigned"
	response := srv.get(t, path+"&limit=1")
	first := decodeRecorded[api.PackageLabelCandidatePage](t, http.StatusOK, response)
	require.Len(t, first.Items, 1)
	require.Equal(t, "begin", first.Items[0].Endpoint)
	require.NotEmpty(t, first.NextCursor)
	response = srv.get(t, path+"&limit=10&cursor="+first.NextCursor)
	require.Equal(t, http.StatusOK, response.Code, "cursor bytes=%d: %s", len(first.NextCursor), response.Body.String())
	var last api.PackageLabelCandidatePage
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &last))
	require.Len(t, last.Items, 1)
	require.Equal(t, "end", last.Items[0].Endpoint)
	require.Empty(t, last.NextCursor)
}

func TestPackageCustodianCursorRejectsChangedFilters(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	pkg, rowID, _ := seedBrowseReceivedPackage(t, catalog, false)
	person, err := catalog.CreatePerson(t.Context(), "Synthetic Resolved Owner", "operator")
	require.NoError(t, err)
	for _, label := range []string{"Owner A", "Owner B", "Owner C"} {
		personID := ""
		if label == "Owner C" {
			personID = person.PersonID
		}
		_, err := catalog.SetCustodian(t.Context(), peoplestore.CustodianRequest{
			Scope:    peoplestore.CustodianScope{Kind: "package", PackageID: pkg.PackageID},
			PersonID: personID, RawLabel: label, Rank: "additional", Basis: "package_column",
			SourceRef: "CUSTODIAN", IfMatchRevision: 1,
		})
		require.NoError(t, err)
	}
	base := "/api/v1/packages/by-id/" + pkg.PackageID + "/custodians"
	for _, unresolved := range []string{"false", "true"} {
		t.Run("unresolved="+unresolved, func(t *testing.T) {
			path := base + "?unresolved_only=" + unresolved
			response := srv.get(t, path+"&limit=1")
			first := decodeRecorded[api.CustodianPage](t, http.StatusOK, response)
			require.Len(t, first.Items, 1)
			require.NotEmpty(t, first.NextCursor)
			response = srv.get(t, path+"&limit=10&cursor="+first.NextCursor)
			remaining := decodeRecorded[api.CustodianPage](t, http.StatusOK, response)
			labels := []string{first.Items[0].RawLabel}
			for _, item := range remaining.Items {
				labels = append(labels, item.RawLabel)
			}
			want := []string{"Owner A", "Owner B"}
			if unresolved == "false" {
				want = append(want, "Owner C")
			}
			require.ElementsMatch(t, want, labels)
			require.Empty(t, remaining.NextCursor)
			changed := "false"
			if unresolved == "false" {
				changed = "true"
			}
			response = srv.get(t, base+"?unresolved_only="+changed+"&cursor="+first.NextCursor)
			assert.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
			response = srv.get(t, path+"&row_id="+rowID+"&cursor="+first.NextCursor)
			assert.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
		})
	}
}

func seedBrowseReceivedPackage(t *testing.T, catalog *testStore, sensitive bool) (productionstore.Package, string, []byte) {
	t.Helper()
	profile, err := loadfile.ReadProfile("dat-concordance-v1")
	require.NoError(t, err)
	profile.DeclaredTimezone = "UTC"
	profileJSON, err := canonical.Marshal(profile)
	require.NoError(t, err)
	profileDigest := sha256.Sum256(profileJSON)
	mappingJSON := []byte("{}")
	mappingDigest := sha256.Sum256(mappingJSON)
	manifestHash, manifestSize, err := catalog.Blobs.WriteContext(t.Context(), strings.NewReader("synthetic received manifest"))
	require.NoError(t, err)
	require.NoError(t, catalog.RecordBlob(t.Context(), manifestHash, manifestSize,
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: manifestSize}))
	run, err := catalog.BeginIngest(t.Context(), "package:loadfile", "synthetic received package")
	require.NoError(t, err)
	body := []byte("synthetic received document")
	bodyDigest := sha256.Sum256(body)
	node, err := catalog.IngestFileExact(t.Context(), run, catalog.RootID(), "received.txt",
		hex.EncodeToString(bodyDigest[:]), int64(len(body)), "text/plain", "received.txt", "")
	require.NoError(t, err)
	request := productionstore.PackageRequest{
		PackageID: uuid.NewString(), Direction: "received", PackageName: "received-001",
		PartyLabel: "Synthetic sender", ProfileJSON: string(profileJSON),
		ProfileSHA256: hex.EncodeToString(profileDigest[:]), MappingJSON: string(mappingJSON),
		MappingSHA256: hex.EncodeToString(mappingDigest[:]), ManifestSHA256: manifestHash,
		ManifestBlobSHA256: manifestHash, IngestID: run.ID(), ProducedOn: "2026-09-21T00:00:00Z",
		State: "importing", Volumes: []productionstore.PackageVolume{{Ordinal: 1, VolumeName: "VOL001",
			DeclaredRoot: "VOL001", MappedRoot: "VOL001", ResolvedRootSHA256: testHash("received-root")}},
	}
	preflightID := uuid.NewString()
	owner := "synthetic-operator"
	_, err = catalog.PutPackagePreflight(t.Context(), productionstore.PackagePreflightRecord{
		PreflightID: preflightID, Owner: owner, SourceKind: "root", SourceRef: "synthetic-root-digest",
		SourceLocator: "synthetic-root", ProfileJSON: request.ProfileJSON, MappingJSON: request.MappingJSON,
		ProfileSHA256: request.ProfileSHA256, MappingSHA256: request.MappingSHA256,
		ManifestSHA256: request.ManifestSHA256, ManifestBlobSHA256: request.ManifestBlobSHA256,
		CanonicalJSON: []byte(`{}`), DiagnosticsJSON: []byte(`[]`),
	})
	require.NoError(t, err)
	_, err = catalog.AdmitPackageImport(t.Context(), run, request, productionstore.PackageImportJobRequest{
		ID: uuid.NewString(), Owner: owner, OperationID: uuid.NewString(), RequestSHA256: testHash("synthetic import"),
		PreflightID: preflightID, PackageID: request.PackageID,
		JobJSON: []byte(`{"source_kind":"root","source_locator":"synthetic-root"}`),
	})
	require.NoError(t, err)
	pkg, err := catalog.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	job, err := catalog.ClaimPackageImportJob(t.Context(), "browse-worker", time.Minute)
	require.NoError(t, err)
	rowID, err := productionstore.PackageRecordKey("VOL001/DATA/received.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrenceID := productionstore.PackageOccurrenceID(pkg.PackageID, rowID)
	raw := []byte(`{"BEGBATES":"EXT000001","DOCDATE":"2026-09-21"}`)
	rawDigest := sha256.Sum256(raw)
	_, err = catalog.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, productionstore.PackageRecordRow{
		PackageID: pkg.PackageID, RowID: rowID, LoadFile: "VOL001/DATA/received.dat", RowOrdinal: 1,
		OccurrenceID: occurrenceID, RawJSON: raw, RawSHA256: hex.EncodeToString(rawDigest[:]), Sensitive: sensitive,
	}, []productionstore.PackageLabelRow{{
		PackageID: pkg.PackageID, Provenance: "received", LabelSet: "sender", Label: "EXT000001",
		OccurrenceID:     occurrenceID,
		ContentVersionID: node.CurrentVersionID, PageState: "unknown", Endpoint: "begin",
	}}, productionstore.PackageImportReceipt{
		ReceiptID: uuid.NewString(), PackageID: pkg.PackageID, RecordKey: rowID, OccurrenceID: occurrenceID,
		ContentVersionID: node.CurrentVersionID, State: "committed", ReceiptJSON: []byte("{}"),
	})
	require.NoError(t, err)
	return pkg, rowID, raw
}

func seedBrowseProducedPackage(t *testing.T, catalog *testStore) productionstore.Package {
	t.Helper()
	body := "synthetic produced document"
	hash, size, err := catalog.Blobs.WriteContext(t.Context(), strings.NewReader(body))
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "produced.txt", hash, size, "text/plain")
	require.NoError(t, err)
	snapshotID := uuid.NewString()
	occurrenceID := strings.Repeat("a", 32)
	_, err = catalog.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{
		SnapshotID: snapshotID, Members: []querystore.CollectionSnapshotMember{{
			Ordinal: 1, OccurrenceID: occurrenceID, NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
			BlobSHA256: hash, Size: size, FamilyID: occurrenceID, FamilyOrder: 1,
			DisplayName: "produced.txt", FrozenFieldsJSON: "{}", DocumentKind: "other",
		}},
	})
	require.NoError(t, err)
	manifestHash, manifestSize, err := catalog.Blobs.WriteContext(t.Context(), strings.NewReader("synthetic produced manifest"))
	require.NoError(t, err)
	require.NoError(t, catalog.RecordBlob(t.Context(), manifestHash, manifestSize,
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: manifestSize}))
	profileJSON := []byte("{}")
	profileDigest := sha256.Sum256(profileJSON)
	request := productionstore.PackageRequest{
		PackageID: uuid.NewString(), SnapshotID: snapshotID, Direction: "produced", PackageName: "produced-001",
		PartyLabel: "Synthetic recipient", ProfileJSON: string(profileJSON),
		ProfileSHA256: hex.EncodeToString(profileDigest[:]), MappingJSON: string(profileJSON),
		MappingSHA256: hex.EncodeToString(profileDigest[:]), ManifestSHA256: manifestHash,
		ManifestBlobSHA256: manifestHash, State: "sealed", Volumes: []productionstore.PackageVolume{{Ordinal: 1,
			VolumeName: "VOL001", DeclaredRoot: "VOL001", MappedRoot: "VOL001",
			ResolvedRootSHA256: testHash("produced-root")}},
	}
	pkg, err := catalog.CreatePackage(t.Context(), request)
	require.NoError(t, err)
	return pkg
}
