package storetest

import (
	"database/sql"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func CopyStoreCatalogFixture(t *testing.T, source *store.Store, setup *sql.DB, tables []string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, source.ValidateMetadata(ctx))
	from, err := source.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = from.Rollback() }()
	to, err := setup.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = to.Rollback() }()
	_, err = to.ExecContext(ctx, `SET LOCAL search_path=documents,pg_catalog`)
	require.NoError(t, err)
	for _, table := range slices.Backward(tables) {
		_, err := to.ExecContext(ctx, "DELETE FROM "+table)
		require.NoError(t, err)
	}
	for _, table := range tables {
		query := "SELECT * FROM " + table
		if table == "nodes" {
			// A moved node may have a newer parent. Copy parents first to
			// satisfy the immediate parent foreign key on the destination.
			query = `WITH RECURSIVE tree(id,depth) AS (
    SELECT id,0 FROM nodes WHERE parent_id IS NULL
    UNION ALL SELECT n.id,t.depth+1 FROM nodes n JOIN tree t ON n.parent_id=t.id
   ) SELECT n.* FROM tree t JOIN nodes n ON n.id=t.id ORDER BY t.depth,t.id`
		}
		rows, err := from.QueryContext(ctx, query)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		columns, err := rows.Columns()
		require.NoError(t, err)
		values, destinations := make([]any, len(columns)), make([]any, len(columns))

		for i := range columns {
			destinations[i] = &values[i]
		}
		override := ""
		if table == "extracted_text" || table == "photo_hidden_failures" {
			override = " OVERRIDING SYSTEM VALUE"
		}
		snapshotMember := table == "collection_snapshot_members"
		if snapshotMember {
			columns = append(columns, "source_collection_ids_json")
		}
		faceReceipt := table == "photo_change_receipts"
		if faceReceipt {
			columns = append(columns, "face_version_id", "query_json")
		}
		packageReceipt := table == "package_import_receipts"
		if packageReceipt {
			columns = append(columns, "query_json")
		}
		savedQuery := table == "saved_queries"
		if savedQuery {
			columns = append(columns, "photo_scope")
		}
		processingProfile := table == "processing_profiles"
		if processingProfile {
			columns = append(columns, "embedding_bindings_json")
		}
		mailboxJob := table == "mailbox_jobs"
		if mailboxJob {
			columns = append(columns, "query_json")
		}
		mediaInput := table == "media_input_artifacts"
		if mediaInput {
			columns = append(columns, "input_binding_json")
		}
		mediaReceipt := table == "media_operations"
		if mediaReceipt {
			columns = append(columns, "receipt_source_version_id", "receipt_operation_state")
		}

		searchable := table == "extracted_text" || table == "rendition_lexical_index"
		if searchable {
			columns = append(columns, "search_text")
		}
		sourceMetadata := table == "source_metadata_generations"
		if sourceMetadata {
			columns = append(columns, "pdf_query_facts")
		}
		contentVersion := table == "content_versions"
		if contentVersion {
			columns = append(columns, "query_mime_family")
		}
		insert := "INSERT INTO " + table + "(" + strings.Join(columns, ",") + ")" + override + " VALUES(" + corestore.NumberedPlaceholders(len(columns), 0) + ")"
		for rows.Next() {
			require.NoError(t, rows.Scan(destinations...))
			for _, column := range BackendByteStringColumns[table] {
				position := slices.Index(columns, column)
				if values[position] != nil {
					value, ok := values[position].(string)
					require.True(t, ok)
					values[position] = []byte(value)
				}
			}

			args := values
			if contentVersion {
				var mediaType *string
				if raw := values[slices.Index(columns, "mime_type")]; raw != nil {
					mimeBytes, ok := raw.([]byte)
					require.True(t, ok)
					mediaType = new(string(mimeBytes))
				}
				args = append(slices.Clone(values), corestore.PostgresMIMEFamily(mediaType))
			}
			if sourceMetadata {
				raw, ok := values[slices.Index(columns, "canonical_json")].([]byte)
				require.True(t, ok)
				metadata, _, err := document.DecodeSourceMetadataV1(raw)
				require.NoError(t, err)
				facts, err := querystore.EncodePDFQueryFacts(metadata)
				require.NoError(t, err)
				args = append(slices.Clone(values), facts)
			}
			if searchable {
				text := ""
				if raw := values[slices.Index(columns, "text")]; raw != nil {
					bytes, ok := raw.([]byte)
					require.True(t, ok)
					text = string(bytes)
				}
				args = append(slices.Clone(values), querystore.LexicalSearchText(text))
			}
			if snapshotMember {
				raw, ok := values[slices.Index(columns, "canonical_json")].([]byte)
				require.True(t, ok)
				var member querystore.CollectionSnapshotMember
				require.NoError(t, json.Unmarshal(raw, &member))
				encoded, err := json.Marshal(member.SourceCollectionIDs)
				require.NoError(t, err)
				args = append(slices.Clone(values), string(encoded))
			}
			if packageReceipt {
				raw, ok := values[slices.Index(columns, "receipt_json")].([]byte)
				require.True(t, ok)
				lookup, err := productionstore.PackageImportQueryJSON(raw)
				require.NoError(t, err)
				args = append(slices.Clone(values), lookup)
			}
			if savedQuery {
				kind, ok := values[slices.Index(columns, "kind")].(string)
				require.True(t, ok)
				payload, ok := values[slices.Index(columns, "payload")].([]byte)
				require.True(t, ok)
				scope, err := querystore.SavedQueryPhotoScope(kind, payload)
				require.NoError(t, err)
				args = append(slices.Clone(values), scope)
			}
			if processingProfile {
				raw, ok := values[slices.Index(columns, "canonical_profile")].(string)
				require.True(t, ok)
				bindings, err := processingstore.ProcessingProfileBindingsJSON([]byte(raw))
				require.NoError(t, err)
				args = append(slices.Clone(values), bindings)
			}
			if mailboxJob {
				raw, ok := values[slices.Index(columns, "job_json")].([]byte)
				require.True(t, ok)
				var job productionstore.MailboxJob
				require.NoError(t, json.Unmarshal(raw, &job))
				query, err := productionstore.MailboxJobQueryJSON(job)
				require.NoError(t, err)
				args = append(slices.Clone(values), query)
			}
			if faceReceipt {
				operation, ok := values[slices.Index(columns, "operation")].(string)
				require.True(t, ok)
				before, ok := values[slices.Index(columns, "before_json")].(string)
				require.True(t, ok)
				version, err := photostore.PhotoReceiptFaceVersion(operation, before)
				require.NoError(t, err)
				after, ok := values[slices.Index(columns, "after_json")].(string)
				require.True(t, ok)
				query, err := photostore.PhotoReceiptQueryJSON(operation, after)
				require.NoError(t, err)
				args = append(slices.Clone(values), photostore.NullableString(version), query)
			}
			if mediaReceipt {
				raw, ok := values[slices.Index(columns, "receipt_json")].(string)
				require.True(t, ok)
				version, state, err := processingstore.MediaReceiptQueryKeys(raw)
				require.NoError(t, err)
				args = append(slices.Clone(values), []byte(version), []byte(state))
			}

			if mediaInput {
				id, ok := values[slices.Index(columns, "input_id")].([]byte)
				require.True(t, ok)
				raw, err := json.Marshal(string(id))
				require.NoError(t, err)
				args = append(slices.Clone(values), string(raw))
			}

			_, err := to.ExecContext(ctx, insert, args...)
			require.NoError(t, err)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		if table == "photo_hidden_failures" {
			_, err = to.ExecContext(ctx, `SELECT setval(pg_get_serial_sequence($1,'failure_id'), COALESCE(MAX(failure_id),1), COUNT(*)>0) FROM photo_hidden_failures`, table)
			require.NoError(t, err)
		}
		if table == "extracted_text" || table == "photo_suggestions" {
			_, err = to.ExecContext(ctx, `SELECT setval(pg_get_serial_sequence($1,'id'), COALESCE(MAX(id),1), COUNT(*)>0) FROM `+table, table)
			require.NoError(t, err)
		}
	}
	var highWater int64
	require.NoError(t, from.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name='nodes'`).Scan(&highWater))
	_, err = to.ExecContext(ctx, `UPDATE node_allocation SET high_water=$1 WHERE singleton=1`, highWater)
	require.NoError(t, err)
	require.NoError(t, to.Commit())
}
