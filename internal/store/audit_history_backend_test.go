package store

import (
	"database/sql"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
)

func checkAuditHistoryPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source, reader, publish, scopeID, child, outside := newAuditHistoryPostgresFixture(t)
	publish()
	ctx := t.Context()

	tx, err := reader.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	mustExec(t, tx, `SET LOCAL enable_seqscan=off; SET LOCAL enable_bitmapscan=off`)
	for _, tc := range []struct {
		query, index string
		args         []any
	}{
		{auditstore.AuditScopeHistoryPageSQL, "audit_record_event_scope", []any{scopeID, 3}},
		{auditstore.AuditScopeHistoryCursorPageSQL, "audit_record_event_scope", []any{scopeID, 2, 0, fakeHash("a720"), 3}},
		{auditstore.AuditNodeHistoryPageSQL, "audit_record_event_node", []any{child.ID, 3}},
		{auditstore.AuditNodeHistoryCursorPageSQL, "audit_record_event_node", []any{child.ID, 2, 0, fakeHash("a720"), 3}},
	} {
		rows, err := tx.QueryContext(ctx, "EXPLAIN "+tc.query, tc.args...)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var lines []string
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			lines = append(lines, line)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		plan := strings.Join(lines, "\n")
		require.Contains(t, plan, "Index Scan Backward using "+tc.index)
		require.NotContains(t, plan, "Sort")
	}
	require.NoError(t, tx.Rollback())

	first, err := reader.AuditHistory(ctx, child.ID, 2, "")
	require.NoError(t, err)
	require.Equal(t, "/Documents/renamed", first.Path)
	require.Equal(t, 3, first.Total)
	require.Len(t, first.Items, 2)
	require.Equal(t, "node_path", first.Items[0].Kind)
	require.Equal(t, "node_create", first.Items[1].Kind)
	require.NotNil(t, first.Items[0].OldPath)
	require.Equal(t, "/Documents/original", first.Items[0].OldPath.Path)
	require.NotEmpty(t, first.NextCursor)
	second, err := reader.AuditHistory(ctx, child.ID, 2, first.NextCursor)
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	require.Equal(t, "audit_inherit", second.Items[0].Kind)
	require.Empty(t, second.NextCursor)
	byPath, err := reader.AuditHistoryPath(ctx, first.Path, 2, "")
	require.NoError(t, err)
	require.Equal(t, first, byPath)
	_, err = reader.AuditHistory(ctx, outside.ID, 2, "")
	require.ErrorIs(t, err, corestore.ErrAuditNotEnrolled)

	// Pages cross both operation and event-ordinal boundaries. Compare with
	// history generated and read by the native SQLite store, including the
	// scope's baseline, chain head, member count and all canonical event fields.
	cursor := ""
	for page, kinds := range [][]string{{"node_path", "node_create"}, {"audit_inherit", "audit_enroll"}} {
		want, err := source.AuditScopeHistory(ctx, scopeID, 2, cursor)
		require.NoError(t, err)
		got, err := reader.AuditScopeHistory(ctx, scopeID, 2, cursor)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, 4, got.Total)
		require.Len(t, got.Items, 2)
		require.Equal(t, kinds[0], got.Items[0].Kind)
		require.Equal(t, kinds[1], got.Items[1].Kind)
		cursor = got.NextCursor
		if page == 0 {
			require.NotEmpty(t, cursor)
		}
	}
	require.Empty(t, cursor)
	_, err = reader.AuditScopeHistory(ctx, "11111111-1111-4111-8111-111111111111", 2, "")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkAuditHistorySnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, method := range []string{"node", "path", "scope"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			source, reader, publish, scopeID, child, _ := newAuditHistoryPostgresFixture(t)
			publish()
			read := func(s *Store) (any, error) {
				switch method {
				case "node":
					return s.AuditHistory(t.Context(), child.ID, 2, "")
				case "path":
					return s.AuditHistoryPath(t.Context(), "/Documents/renamed", 2, "")
				default:
					return s.AuditScopeHistory(t.Context(), scopeID, 2, "")
				}
			}
			before, err := read(reader)
			require.NoError(t, err)

			conn, err := reader.DB.Conn(t.Context())
			require.NoError(t, err)
			var config *pgx.ConnConfig
			err = conn.Raw(func(driverConn any) error {
				pgConn, ok := driverConn.(interface{ Conn() *pgx.Conn })
				require.True(t, ok)
				config = pgConn.Conn().Config().Copy()
				return nil
			})
			require.NoError(t, conn.Close())
			require.NoError(t, err)
			config.Tracer = &afterFirstSelect{run: func() {
				// Restore the queried path after two real renames, so each
				// entry point can read both the old and the new history.
				moved := mustMove(t, source, child.ID, *child.ParentID, "temporary", child.Revision)
				mustMove(t, source, child.ID, *child.ParentID, child.Name, moved.Revision)
				publish()
			}}
			db := stdlib.OpenDB(*config)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			snapshot := New(&corestore.Core{DB: db, Root: reader.RootID(), PostgresSchema: reader.PostgresSchema})
			during, err := read(snapshot)
			require.NoError(t, err)
			require.Equal(t, before, during)
			after, err := read(reader)
			require.NoError(t, err)
			require.NotEqual(t, before, after)
			want, err := read(source)
			require.NoError(t, err)
			require.Equal(t, want, after)
		})
	}
}

// Build a reachable directory-only history through normal operations, then
// copy its catalogs to canonical PostgreSQL DDL. This is a read fixture, not
// a production import path or a replacement for full metadata validation.
func newAuditHistoryPostgresFixture(t *testing.T) (*Store, *Store, func(), string, corestore.Node, corestore.Node) {
	t.Helper()
	setup, owner, login := newTemplateDatabase(t)
	reader := openPostgresStore(t, owner, login)
	source := newTestStore(t)
	require.NoError(t, reader.DB.QueryRowContext(t.Context(), `SELECT vault_uid FROM vault_metadata`).Scan(&source.Vault))
	_, err := source.WriteDB.ExecContext(t.Context(), `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	directory := mustDir(t, source, source.RootID(), "Documents")
	outside := mustDir(t, source, source.RootID(), "Outside")
	plan, err := source.PreviewInitialAudit(t.Context(), directory.ID, "cli", nil)
	require.NoError(t, err)
	status, err := source.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	child := mustDir(t, source, directory.ID, "original")
	child = mustMove(t, source, child.ID, directory.ID, "renamed", child.Revision)
	return source, reader, func() { copyAuditHistoryFixture(t, source, setup) }, status.Scopes[0].ID, child, outside
}

func copyAuditHistoryFixture(t *testing.T, source *Store, setup *sql.DB) {
	t.Helper()
	copyStoreCatalogFixture(t, source, setup, []string{"nodes", "audit_records", "audit_authority", "audit_scopes", "audit_baselines", "audit_memberships"})
}

func copyStoreCatalogFixture(t *testing.T, source *Store, setup *sql.DB, tables []string) {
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
			for _, column := range backendByteStringColumns[table] {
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
