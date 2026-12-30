package photostore_test

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoFaceMetadataRoundTripAndInvalidReferences(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	face := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	require.NoError(t, s.ValidateMetadata(ctx))
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	faces, _ := storetest.MustFacesOf(t, target, node.CurrentVersionID)
	require.Equal(t, []processingstore.PhotoFace{face}, faces)
	var roundtrip bytes.Buffer
	require.NoError(t, target.ExportMetadata(ctx, &roundtrip))
	require.Equal(t, exported.String(), roundtrip.String())
	for _, field := range []string{"content_version_id", "assertion_id"} {
		t.Run(field, func(t *testing.T) {
			lines := strings.Split(exported.String(), "\n")
			for i, line := range lines {
				if strings.Contains(line, `"type":"photo_face"`) {
					var record map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &record))
					record[field] = "11111111-1111-4111-8111-111111111111"
					raw, err := json.Marshal(record)
					require.NoError(t, err)
					lines[i] = string(raw)
				}
			}
			invalid := storetest.New(t)
			require.ErrorIs(t, invalid.ImportMetadata(ctx, strings.NewReader(strings.Join(lines, "\n"))), processingstore.ErrInvalidPhotoFace)
		})
	}
}

func TestPhotoFaceWholePhotoMarkIsIdempotent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	first := storetest.MustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	before := metadataExport(t, s)
	var epoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state`).Scan(&epoch))
	repeated := storetest.MustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	require.Equal(t, first, repeated)
	require.Equal(t, before, metadataExport(t, s))
	var unchanged int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state`).Scan(&unchanged))
	require.Equal(t, epoch, unchanged)
	require.NoError(t, s.ValidateMetadata(ctx))
}

func TestPhotoFaceRestoreBoundsAndSemanticReferences(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	face := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
	other := storetest.MustFile(t, s, s.RootID(), "other.jpg", storetest.FakeHash("b2"), 4, "image/jpeg")
	wrongVersion := storetest.MustMarkPerson(t, s, other.CurrentVersionID, person.PersonID, "")
	wrongRole := storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1})
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	for _, assertion := range []photostore.PersonDocumentAssertion{wrongVersion, wrongRole} {
		// Mutate only the face row, preserving the assertion rows and immutable receipts.
		lines := strings.Split(exported.String(), "\n")
		for i, line := range lines {
			if strings.Contains(line, `"type":"photo_face"`) {
				lines[i] = strings.Replace(line, face.AssertionID, assertion.AssertionID, 1)
			}
		}
		invalid := strings.Join(lines, "\n")
		require.ErrorIs(t, storetest.New(t).ImportMetadata(ctx, strings.NewReader(invalid)), processingstore.ErrInvalidPhotoFace)
	}
	var row map[string]any
	for line := range strings.SplitSeq(exported.String(), "\n") {
		if strings.Contains(line, `"type":"photo_face"`) {
			require.NoError(t, json.Unmarshal([]byte(line), &row))
		}
	}
	var bounded strings.Builder
	bounded.WriteString(exported.String())
	for range document.MaxPhotoRecordsPerVersion - 1 {
		id := uuid.NewString()
		row["face_id"] = id
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		bounded.Write(raw)
		bounded.WriteByte('\n')
	}
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(ctx, strings.NewReader(bounded.String())))
	replayed := storetest.MustPhotoFace(t, target, node.CurrentVersionID, face.FaceID, face.Box, person.PersonID)
	require.Equal(t, face, replayed)
	_, _, err := target.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), face.Box, "")
	require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
	id := uuid.NewString()
	row["face_id"] = id
	raw, err := json.Marshal(row)
	require.NoError(t, err)
	bounded.Write(raw)
	bounded.WriteByte('\n')
	require.ErrorIs(t, storetest.New(t).ImportMetadata(ctx, strings.NewReader(bounded.String())), processingstore.ErrInvalidPhotoFace)
}

func TestPhotoFaceRetryAndPeoplePublication(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	otherPerson := storetest.MustPerson(t, s, "Grace", "operator")
	box := document.FaceBox{Width: 0.2, Height: 0.2}
	var epoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state`).Scan(&epoch))
	for _, personID := range []string{"", person.PersonID} {
		id := uuid.New().String()
		face, assertion, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, id, box, personID)
		require.NoError(t, err)
		before := metadataExport(t, s)
		replayed, saved, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, id, box, personID)
		require.NoError(t, err)
		require.Equal(t, face, replayed)
		require.Equal(t, assertion, saved)
		require.Equal(t, before, metadataExport(t, s))
		var actual int64
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state`).Scan(&actual))
		require.Equal(t, epoch, actual)

		changed := box
		changed.X = 0.5
		_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, id, changed, personID)
		require.ErrorIs(t, err, corestore.ErrExists)
		_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, id, box, otherPerson.PersonID)
		require.ErrorIs(t, err, corestore.ErrExists)
		other := storetest.BrowsePhotoNode(t, s, id+".jpg", storetest.FakeHash("b2"), "image/jpeg")
		_, _, err = s.CreatePhotoFace(ctx, other.CurrentVersionID, id, box, personID)
		require.ErrorIs(t, err, corestore.ErrExists)
	}
	target := storetest.RequireDocumentEventTarget(t, s, node.CurrentVersionID)
	record := storetest.DocumentEventRecord(t, s.VaultID(), node.CurrentVersionID, "a1")
	record.DocumentKind = querystore.DocumentEventKindForMIMEType(target.MIMEType)
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	inputsSHA := storetest.RequireDocumentEventInputsSHA256(t, s, target)
	_, err = s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, inputsSHA, raw)
	require.NoError(t, err)
	publication := storetest.DocumentPeoplePublicationForInput(t, storetest.MustPeopleInputs(t, s, node.CurrentVersionID))
	storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, otherPerson.PersonID)
	_, err = s.PublishDocumentPeople(ctx, publication)
	require.ErrorIs(t, err, peoplestore.ErrPeopleInputsChanged)
}

func TestPhotoFacePurgeAndPruneRestoreReferences(t *testing.T) {
	t.Parallel()
	for _, remove := range []string{"purge", "prune"} {
		t.Run(remove, func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			ctx := t.Context()
			node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
			person := storetest.MustPerson(t, s, "Ada", "operator")
			storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
			var err error
			if remove == "purge" {
				storetest.MustTrash(t, s, node.ID, node.Revision)
				_, err = s.TrashEmpty(ctx, 0, true)
			} else {
				updated, _, replaceErr := s.ReplaceContent(ctx, node.ID, node.Revision, storetest.FakeHash("b2"), 20, "image/jpeg")
				require.NoError(t, replaceErr)
				_, err = s.PruneContentVersions(ctx, node.ID, updated.Revision, store.VersionPruneSelector{VersionIDs: []string{node.CurrentVersionID}}, true)
			}
			require.NoError(t, err)
			var count int64
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_faces`).Scan(&count))
			require.Zero(t, count)
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM person_document_assertions`).Scan(&count))
			require.Zero(t, count)
			target := restoredFromExport(t, s)
			require.NoError(t, target.ValidateMetadata(ctx))
		})
	}
}

func TestPhotoFaceAssertionCapacityAndRestore(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"capacity and restore", func(t *testing.T) {
			t.Helper()
			s := storetest.New(t)
			ctx := t.Context()
			node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
			storetest.SeedFaceAssertionSlots(t, s, node.CurrentVersionID, document.MaxPhotoRecordsPerVersion-1)
			person := storetest.MustPerson(t, s, "Ada", "operator")
			marked := storetest.MustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
			repeated := storetest.MustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
			require.Equal(t, marked, repeated)
			box := document.FaceBox{Width: 0.2, Height: 0.2}
			storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), box, person.PersonID)
			overflow := storetest.MustPerson(t, s, "Grace", "operator")
			_, err := s.MarkPersonInPhoto(ctx, node.CurrentVersionID, overflow.PersonID, "")
			require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
			_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), box, overflow.PersonID)
			require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
			overflowAssertion := photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: overflow.PersonID, Role: "depicted", Action: "assert", Revision: 1}
			_, err = s.AssertDocumentPerson(ctx, overflowAssertion)
			require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
			overflowAssertion.Role = "author"
			storetest.MustAssertPerson(t, s, overflowAssertion)
			_, assertions := storetest.MustFacesOf(t, s, node.CurrentVersionID)
			require.Len(t, assertions, document.MaxPhotoRecordsPerVersion)
			var exported bytes.Buffer
			require.NoError(t, s.ExportMetadata(ctx, &exported))
			require.NoError(t, storetest.New(t).ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
			record := peoplestore.MetadataPersonDocumentAssertion{Type: peoplestore.MetadataPersonAssertionType, AssertionID: uuid.New().String(), ContentVersionID: node.CurrentVersionID, PersonID: overflow.PersonID, Role: "depicted", Action: "suppress", Revision: 1, RecordedAt: corestore.NowRFC3339()}
			raw, err := json.Marshal(record)
			require.NoError(t, err)
			exported.Write(raw)
			exported.WriteByte('\n')
			require.ErrorIs(t, storetest.New(t).ImportMetadata(ctx, bytes.NewReader(exported.Bytes())), processingstore.ErrInvalidPhotoFace)
		}},
		{"unreferenced withdrawal", func(t *testing.T) {
			t.Helper()
			s := storetest.New(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			n, f := storetest.FaceForDecisionTest(t, s, "")
			storetest.SeedFaceAssertionSlots(t, s, n.CurrentVersionID, 1000)
			storetest.MustExec(t, s.DB, `UPDATE person_document_assertions SET action='withdrawn' WHERE content_version_id=$1`, n.CurrentVersionID)
			storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "name")
			_, assertions := storetest.MustFacesOf(t, s, n.CurrentVersionID)
			require.Len(t, assertions, 1)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
		{"referenced withdrawal", func(t *testing.T) {
			t.Helper()
			s := storetest.New(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			n, _ := storetest.FaceForDecisionTest(t, s, p.PersonID)
			storetest.SeedFaceAssertionSlots(t, s, n.CurrentVersionID, 999)
			rows := storetest.MustAssertions(t, s, n.CurrentVersionID)
			var withdrawn photostore.PersonDocumentAssertion
			for _, a := range rows {
				if a.PersonID == p.PersonID {
					withdrawn = a
				}
			}
			withdrawn.Action = "withdrawn"
			withdrawn = storetest.MustAssertPerson(t, s, withdrawn)
			other := storetest.MustPerson(t, s, "Grace", "operator")
			_, err := s.MarkPersonInPhoto(ctx, n.CurrentVersionID, other.PersonID, "")
			require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
			withdrawn.Action = "assert"
			storetest.MustAssertPerson(t, s, withdrawn)
			_, assertions := storetest.MustFacesOf(t, s, n.CurrentVersionID)
			require.Len(t, assertions, 1000)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
		{"undo rename", func(t *testing.T) {
			t.Helper()
			s := storetest.New(t)
			ctx := t.Context()
			a := storetest.MustPerson(t, s, "Ada", "operator")
			b := storetest.MustPerson(t, s, "Grace", "operator")
			n, f := storetest.FaceForDecisionTest(t, s, a.PersonID)
			storetest.SeedFaceAssertionSlots(t, s, n.CurrentVersionID, 999)
			receipt := storetest.DecideFaceForTest(t, s, n, f.FaceID, b.PersonID, "name")
			storetest.MustUndoFace(t, s, receipt.ReceiptID)
			faces, assertions := storetest.MustFacesOf(t, s, n.CurrentVersionID)
			require.Len(t, assertions, 1000)
			require.Equal(t, f.AssertionID, faces[0].AssertionID)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
	} {
		t.Run(test.name, test.run)
	}
}
