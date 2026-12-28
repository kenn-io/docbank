package store

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func watchPhotoChanges(t *testing.T, s *Store) <-chan struct{} {
	t.Helper()
	events, stop := s.SubscribePhotoEvents()
	t.Cleanup(stop)
	return events
}

// requirePhotoSignal consumes the pending signal.
func requirePhotoSignal(t *testing.T, ch <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-ch:
	default:
		t.Fatalf("missing photo change signal: %s", message)
	}
}

func execStorageTx(t *testing.T, s *Store, statement string, args ...any) {
	t.Helper()
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), statement, args...)
		return err
	}))
}

func TestPhotoEventsOneSignalPerCommit(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	browsePhotoNode(t, s, "photo.jpg", catalogSourceHash, "image/jpeg")
	ch := watchPhotoChanges(t, s)
	rejected := errors.New("rollback")
	write := func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE photo_files SET caption='River',revision=revision+1`)
		return err
	}
	require.ErrorIs(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error { require.NoError(t, write(tx)); return rejected }), rejected)
	require.Empty(t, ch, "a rolled-back write publishes nothing")
	require.NoError(t, s.WithStorageTx(t.Context(), write))
	requirePhotoSignal(t, ch, "the first committed write")
	require.NoError(t, s.WithStorageTx(t.Context(), write))
	require.NoError(t, s.WithStorageTx(t.Context(), write))
	requirePhotoSignal(t, ch, "two unread commits merge")
	for _, statement := range []string{`UPDATE photo_files SET caption='Absent' WHERE 0`, `SELECT 1`} {
		execStorageTx(t, s, statement)
		require.Empty(t, ch, statement)
	}
}

func TestPhotoEventsDropTriggersWithLastSubscriber(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	node := browsePhotoNode(t, s, "photo.jpg", catalogSourceHash, "image/jpeg")
	installed := func() int {
		conn, err := s.WriteDB.Conn(t.Context())
		require.NoError(t, err)
		defer func() { require.NoError(t, conn.Close()) }()
		var count int
		require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_temp_master WHERE name LIKE 'photo\_dirty%' ESCAPE '\'`).Scan(&count))
		return count
	}
	touch := func() {
		execStorageTx(t, s, `UPDATE photo_files SET caption='River',revision=revision+1 WHERE node_id=?`, node.ID)
	}
	_, stopFirst := s.SubscribePhotoEvents()
	_, stopSecond := s.SubscribePhotoEvents()
	touch()
	require.NotZero(t, installed())
	stopFirst()
	touch()
	require.NotZero(t, installed(), "another stream still watches")
	stopSecond()
	touch()
	require.Zero(t, installed(), "the last stream took the triggers with it")
	watchPhotoChanges(t, s)
	touch()
	require.NotZero(t, installed(), "a later subscriber gets them back")
}

func TestPhotoEventsTellSubscriberJoiningMidWrite(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	node := browsePhotoNode(t, s, "photo.jpg", catalogSourceHash, "image/jpeg")
	var events <-chan struct{}
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		events = watchPhotoChanges(t, s)
		_, err := tx.ExecContext(t.Context(), `UPDATE nodes SET name='committed.jpg',revision=revision+1 WHERE id=?`, node.ID)
		return err
	}))
	requirePhotoSignal(t, events, "triggers were not armed for this write")
}

// publishRenditionHead stages a build and its lexical generation, then publishes the head on its own.
// Staging commits signal too, so they are drained and only the publication can satisfy the caller.
func publishRenditionHead(t *testing.T, s *Store, events <-chan struct{}, node corestore.Node, profile processingstore.ProcessingProfileRecord) {
	t.Helper()
	build := catalogRenditionBuild(s, profile)
	build.ID = testSHA256([]byte(node.CurrentVersionID + "complete"))
	build.SourceSHA256 = node.BlobHash
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: testSHA256([]byte(node.CurrentVersionID + profile.Fingerprint)), VaultID: s.VaultID(),
		ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
	}
	generation, err := s.StageLexicalGeneration(t.Context(), lexicalReplacementGenerationIDForTest(t, s))
	require.NoError(t, err)
	select {
	case <-events:
	default:
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment, corestore.RenditionHeadRecord{
		ContentVersionID:             node.CurrentVersionID,
		ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID:                 attachment.ID,
		PublishedAt:                  corestore.NowRFC3339(),
	}, generation.ID))
}

func TestPhotoEventsSignalWhatPhotosRead(t *testing.T) {
	t.Parallel()
	s, _, documents, profile := collectionCoverageFixture(t, 2)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "photo.jpg", catalogSourceHash, "image/jpeg")
	asset := mustAssetOf(t, s, node.ID)
	sidecar := mustFile(t, s, s.RootID(), "photo.xmp", browseHash("sidecar-text"), 20, "text/plain")
	mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &asset.Files[0].ID)
	proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A harbor."})
	// The head exists before the subscriber arrives, so the case below moves it.
	collectionCoveragePublish(t, s, documents[0], profile, "complete")
	events := watchPhotoChanges(t, s)
	for _, change := range []struct {
		name string
		do   func() error
	}{
		{"detected face", func() error {
			return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				return s.PublishFaceDetectionTx(ctx, tx, node.CurrentVersionID, fakeHash("b1"), document.FaceDetection{Faces: []document.FaceObservation{{Box: document.FaceBox{Width: .2, Height: .3}}}}, time.Now())
			})
		}},
		{"caption edit", func() error {
			_, err := editPhotoAuthored(ctx, s, []photostore.PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: asset.Files[0].Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("River")}}})
			return err
		}},
		{"node rename", func() error {
			_, _, err := s.Move(ctx, node.ID, s.RootID(), "renamed.jpg", corestore.UnconditionalRev)
			return err
		}},
		{"keyword create", func() error { _, err := s.CreateTag(ctx, "Harbor"); return err }},
		{"suggestion dismissal", func() error {
			_, err := s.RespondPhotoSuggestion(ctx, proposal.ID, dismissalOf(ctx, t, s, proposal))
			return err
		}},
		{"sidecar text", func() error {
			return s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: sidecar.BlobHash, Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "River"})
		}},
		// A document build moves the shared search generation, which changes which photos a text query matches.
		{"unrelated rendition head move", func() error {
			publishRenditionHead(t, s, events, documents[1], profile)
			return nil
		}},
	} {
		require.NoError(t, change.do(), change.name)
		requirePhotoSignal(t, events, change.name)
	}
	vectorStore, _, source := newPublishedVectorIndexFixture(t)
	now := time.Now().UTC()
	claim, claimed, err := vectorStore.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID,
		source.ManifestChecksum, "photo-events-worker", now, time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	generation := stageVectorIndexForTest(t, vectorStore, claim, source, now, vectorIndexPublish{})
	vectorEvents := watchPhotoChanges(t, vectorStore)
	_, err = vectorStore.PublishVectorIndexGeneration(t.Context(), claim, generation.GenerationID, now)
	require.NoError(t, err)
	requirePhotoSignal(t, vectorEvents, "vector index publication")
}

func TestPhotoEventsIgnoreBookkeeping(t *testing.T) {
	t.Parallel()
	s, _, source := newPublishedVectorIndexFixture(t)
	now := time.Now().UTC()
	node := browsePhotoNode(t, s, "portrait.jpg", catalogSourceHash, "image/jpeg")
	publishVectorIndexForTest(t, s, source.VectorSpaceID, now, vectorIndexPublish{})
	execStorageTx(t, s, `INSERT OR IGNORE INTO text_extraction_queue(blob_hash,next_attempt_at) SELECT hash,'2026-01-01T00:00:00Z' FROM blobs LIMIT 1`)
	events := watchPhotoChanges(t, s)
	for name, write := range map[string]func(){
		"empty face scan": func() {
			require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
				return s.PublishFaceDetectionTx(t.Context(), tx, node.CurrentVersionID, fakeHash("b1"), document.FaceDetection{}, now)
			}))
		},
		"queue tick": func() {
			execStorageTx(t, s, `UPDATE text_extraction_queue SET next_attempt_at='2026-01-02T00:00:00Z'`)
		},
		"reader lease": func() {
			_, err := s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "reader", now, time.Minute)
			require.NoError(t, err)
		},
		"storage operations": func() {
			execStorageTx(t, s, `INSERT INTO storage_operations(operation_id,kind,request_version,request_digest,request_json,plan_json,state,created_at,updated_at) VALUES('op','copy',1,'digest','{}','{}','queued','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
		},
	} {
		write()
		require.Empty(t, events, name)
	}
}

// A claim heartbeat moves the job's update time, which ranks which attempt a photo's coverage reports.
func TestPhotoEventsSignalRenditionHeartbeat(t *testing.T) {
	t.Parallel()
	s, _ := newRenditionCatalogFixture(t)
	node := browsePhotoNode(t, s, "portrait.jpg", catalogSourceHash, "image/jpeg")
	request := renditionJobTestRequest(node.CurrentVersionID, catalogProcessingProfile(t, false))
	grantRenditionJobConsent(t, s, request)
	job, _ := mustEnqueueRendition(t, s, request)
	at := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "photo-worker", at, time.Minute, nil)
	require.NoError(t, err)
	events := watchPhotoChanges(t, s)
	_, err = s.RenewRenditionJobClaim(t.Context(), claim, at.Add(time.Second), time.Minute)
	require.NoError(t, err)
	requirePhotoSignal(t, events, "a heartbeat")
}
