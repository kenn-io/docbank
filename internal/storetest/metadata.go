package storetest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const MetadataHashCurrent = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

const MetadataHashTrashed = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

const MetadataHashVersion = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

const MetadataVersionCurrent = "11111111-1111-4111-8111-111111111111"

const MetadataVersionOld = "22222222-2222-4222-8222-222222222222"

const metadataVersionTrashed = "33333333-3333-4333-8333-333333333333"

const MetadataIngestID = "44444444-4444-4444-8444-444444444444"

const MetadataTagID = "55555555-5555-4555-8555-555555555555"

func SeedMetadataRoundTrip(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	originalMTime := "2025-12-31T23:00:00.12Z"
	provenanceID, err := corestore.ProvenanceIdentity(corestore.MetadataProvenance{
		Type: vaultrecord.MetadataProvenanceType, NodeID: 10, IngestID: MetadataIngestID,
		OriginalPath: "/source/report.txt", OriginalMTime: &originalMTime,
	})
	require.NoError(t, err)
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		statements := []string{
			`UPDATE nodes SET created_at='2026-01-01T00:00:00.000000000Z', modified_at='2026-01-02T00:00:00.000000000Z' WHERE id=1`,
			`INSERT INTO blobs(hash,size,created_at) VALUES
			 ('` + MetadataHashCurrent + `',12,'2026-01-03T00:00:00.000000000Z'),
			 ('` + MetadataHashTrashed + `',5,'2026-01-04T00:00:00.000000000Z'),
			 ('` + MetadataHashVersion + `',9,'2026-01-05T00:00:00.000000000Z')`,
			`INSERT INTO blob_locations(
				blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
			)
			SELECT '` + MetadataHashTrashed + `',store_id,
			       '40000000-0000-4000-8000-000000000001','loose','raw',5,1
			FROM blob_stores WHERE role='primary'
			UNION ALL
			SELECT '` + MetadataHashVersion + `',store_id,
			       '40000000-0000-4000-8000-000000000002','loose','raw',9,1
			FROM blob_stores WHERE role='primary'`,
			`INSERT INTO nodes(id,parent_id,name,kind,created_at,modified_at) VALUES
			 (7,1,'Projects','dir','2026-01-06T00:00:00.000000000Z','2026-01-07T00:00:00.000000000Z')`,
			`INSERT INTO nodes(id,parent_id,name,kind,created_at,modified_at) VALUES
			 (12,1,'Empty','dir','2026-01-06T00:00:00.000000000Z','2026-01-07T00:00:00.000000000Z')`,
			`INSERT INTO nodes(id,parent_id,name,kind,current_version_id,revision,created_at,modified_at)
			 VALUES(10,7,'report.txt','file','` + MetadataVersionCurrent + `',3,
			 '2026-01-08T00:00:00.000000000Z','2026-01-09T00:00:00.000000000Z')`,
			`INSERT INTO nodes(id,parent_id,name,kind,current_version_id,revision,created_at,modified_at,trashed_at,trash_parent,trash_name)
			 VALUES(11,1,'old.bin','file','` + metadataVersionTrashed + `',2,
			 '2026-01-10T00:00:00.000000000Z','2026-01-11T00:00:00.000000000Z',
			 '2026-01-12T00:00:00.000000000Z',7,'old.bin')`,
			`INSERT INTO content_versions(
				version_id,node_id,blob_hash,size,mime_type,recorded_at,node_revision,
				introduced_operation_id,transition_kind,source_version_id
			) VALUES
			 ('` + MetadataVersionOld + `',10,'` + MetadataHashVersion + `',9,'text/plain',
			  '2026-01-08T00:00:00.000000000Z',1,'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa','content_create',NULL),
			 ('` + MetadataVersionCurrent + `',10,'` + MetadataHashCurrent + `',12,'text/plain',
			  '2026-01-09T00:00:00.000000000Z',2,'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb','content_replace',NULL),
			 ('` + metadataVersionTrashed + `',11,'` + MetadataHashTrashed + `',5,'application/octet-stream',
			  '2026-01-10T00:00:00.000000000Z',1,'cccccccc-cccc-4ccc-8ccc-cccccccccccc','content_create',NULL)`,
			`INSERT INTO ingests(id,started_at,source_kind,source_desc)
				 VALUES('` + MetadataIngestID + `','2026-01-08T00:00:00.000000000Z','filesystem','dropbox')`,
			`INSERT INTO provenance(identity,node_id,ingest_id,original_path,original_mtime,supersedes)
				 VALUES('` + provenanceID + `',10,'` + MetadataIngestID + `','/source/report.txt','` + originalMTime + `',NULL)`,
			`INSERT INTO tags(id,name,revision,assignment_count) VALUES('` + MetadataTagID + `','important',7,1)`,
			`INSERT INTO node_tags(node_id,tag_id) VALUES(10,'` + MetadataTagID + `')`,
			`INSERT INTO extracted_text(blob_hash,extractor,extractor_version,status,error,attempts,text,extracted_at)
			 VALUES('` + MetadataHashCurrent + `','plain',2,'ok',NULL,1,'line one\nline two','2026-01-13T00:00:00.000000000Z')`,
			`INSERT INTO blob_packs(store_id,pack_id,entry_count,stored_bytes,created_at)
			 SELECT store_id,'metadata-pack',1,12,'2026-01-14T00:00:00.000000000Z'
			 FROM blob_stores WHERE role='primary'`,
			`INSERT INTO blob_locations(
				blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
			)
			SELECT '` + MetadataHashCurrent + `',store_id,
			       '40000000-0000-4000-8000-000000000003','packed',NULL,12,1
			FROM blob_stores WHERE role='primary'`,
			`INSERT INTO blob_pack_entries(
				blob_hash,store_id,pack_id,pack_offset,stored_len,raw_len,flags,crc32c
			)
			SELECT '` + MetadataHashCurrent + `',store_id,'metadata-pack',16,12,12,0,42
			FROM blob_stores WHERE role='primary'`,
			`INSERT INTO nodes(id,parent_id,name,kind,created_at,modified_at)
			 VALUES(50,1,'historical-high-water','dir','2026-01-15T00:00:00.000000000Z','2026-01-15T00:00:00.000000000Z')`,
			`DELETE FROM nodes WHERE id=50`,
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		return nil
	}))
}

func AppendMetadataRecords(t *testing.T, input []byte, records ...any) []byte {
	t.Helper()
	result := bytes.Clone(input)
	for _, record := range records {
		encoded, err := json.Marshal(record)
		require.NoError(t, err)
		result = append(result, encoded...)
		result = append(result, '\n')
	}
	return result
}

func SeedProcessingMetadataCatalog(
	t *testing.T, s *store.Store,
) ([]string, []processingstore.ProcessingProfileRecord, processingstore.RenditionBuildRecord) {
	t.Helper()
	versions := SeedRenditionCatalogVersions(t, s)
	profiles := []processingstore.ProcessingProfileRecord{
		CatalogProcessingProfile(t, false), CatalogProcessingProfile(t, true),
	}
	build := CatalogRenditionBuild(s, profiles[0])
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachments := []processingstore.RenditionAttachmentRecord{
		{ID: CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
			BuildID: build.ID, Profile: profiles[0], AttachedAt: "2026-08-22T10:00:00.000000000Z"},
		{ID: CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[1],
			BuildID: build.ID, Profile: profiles[1], AttachedAt: "2026-08-22T10:01:00.000000000Z"},
	}
	for index, attachment := range attachments {
		require.NoError(t, PublishRenditionForTest(
			t, s, attachment,
			time.Date(2026, time.August, 22, 10, 2+index, 0, 0, time.UTC).Format(corestore.TimestampLayout),
			FakeHash("c9"),
		))
	}
	return versions, profiles, build
}

func MutateFirstProcessingMetadataRecord(
	t *testing.T, input []byte, kind string, mutate func(map[string]jsontext.Value),
) []byte {
	t.Helper()
	return EditMetadataRecord(t, input, kind, func(fields *map[string]jsontext.Value) { mutate(*fields) })
}
