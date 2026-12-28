package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"

	"github.com/sqlc-dev/meyer/lexer"
	"github.com/sqlc-dev/meyer/token"
)

type schemaIndexStmt struct {
	Name string
	SQL  string
}

type ParsedSchema struct {
	criticalGroups   []string
	NonUniqueIndexes []schemaIndexStmt
}

var parsedSchemaCache struct {
	mu     sync.Mutex
	source string
	parsed ParsedSchema
}

func CurrentParsedSchema() ParsedSchema {
	parsedSchemaCache.mu.Lock()
	defer parsedSchemaCache.mu.Unlock()
	if parsedSchemaCache.source != SchemaSQL {
		parsedSchemaCache.parsed = splitSchemaSQL(SchemaSQL)
		parsedSchemaCache.source = SchemaSQL
	}
	return parsedSchemaCache.parsed
}

// synchronousNonUniqueIndexes lists non-unique indexes that must exist before
// queries run on an existing vault: indexes named in SQLite INDEXED BY hints
// (which error with "no such index" when absent) and indexes replacing an index
// dropped synchronously in schema.sql.
var synchronousNonUniqueIndexes = map[string]bool{
	"blob_packs_dead_scan":               true,
	"blob_packs_live_scan":               true,
	"content_versions_blob":              true,
	"content_versions_photo_media_type":  true,
	"content_versions_photo_size":        true,
	"embedding_jobs_vector_state_ready":  true,
	"embedding_sets_content_version":     true,
	"embedding_sets_vector_set":          true,
	"node_tags_tag_node":                 true,
	"nodes_live_modified":                true,
	"nodes_live_oversized_file_names":    true,
	"nodes_parent_name_id":               true,
	"nodes_photo_import":                 true,
	"nodes_photo_name":                   true,
	"photo_change_receipts_face_version": true,
	"photo_change_receipts_xmp_file":     true,
	"photo_change_receipts_xmp_sidecar":  true,
	"photo_timeline_folder":              true,
	"photo_timeline_sort_key":            true,
	"provenance_source_path":             true,
}

// splitSchemaSQL separates deferrable non-unique CREATE INDEX statements from
// tables, views, triggers, unique indexes, hinted indexes, and other critical
// schema DDL. On an existing current-schema database, deferrable non-unique
// indexes can be built incrementally in the background without blocking daemon
// startup.
func splitSchemaSQL(src string) ParsedSchema {
	tokens := lexer.Lex(src)
	var criticalStmts []string
	var indexes []schemaIndexStmt

	stmtStartIdx := 0
	depth := 0
	inTrigger := false

	flush := func(endTokenIdx int) {
		if stmtStartIdx >= endTokenIdx {
			stmtStartIdx = endTokenIdx + 1
			inTrigger = false
			depth = 0
			return
		}
		stmtTokens := tokens[stmtStartIdx:endTokenIdx]
		if len(stmtTokens) == 0 {
			stmtStartIdx = endTokenIdx + 1
			inTrigger = false
			depth = 0
			return
		}
		startByte := stmtTokens[0].Pos
		endByte := stmtTokens[len(stmtTokens)-1].End
		if endTokenIdx < len(tokens) && tokens[endTokenIdx].Kind == token.SEMI {
			endByte = tokens[endTokenIdx].End
		}
		stmtSQL := strings.TrimSpace(src[startByte:endByte])
		if stmtSQL != "" {
			if name, ok := nonUniqueIndexName(src, stmtTokens); ok && !synchronousNonUniqueIndexes[name] {
				indexes = append(indexes, schemaIndexStmt{Name: name, SQL: stmtSQL})
			} else {
				criticalStmts = append(criticalStmts, stmtSQL)
			}
		}
		stmtStartIdx = endTokenIdx + 1
		inTrigger = false
		depth = 0
	}

	for i, tok := range tokens {
		switch tok.Kind {
		case token.EOF:
			flush(i)
		case token.TRIGGER:
			if i == stmtStartIdx+1 && tokens[stmtStartIdx].Kind == token.CREATE {
				inTrigger = true
			}
		case token.BEGIN:
			if inTrigger {
				depth++
			}
		case token.CASE:
			depth++
		case token.END:
			if depth > 0 {
				depth--
			}
		case token.SEMI:
			if depth == 0 {
				flush(i)
			}
		default:
		}
	}

	const groupSize = 16
	groups := make([]string, 0, (len(criticalStmts)+groupSize-1)/groupSize)
	for start := 0; start < len(criticalStmts); start += groupSize {
		end := min(start+groupSize, len(criticalStmts))
		groups = append(groups, strings.Join(criticalStmts[start:end], "\n"))
	}
	return ParsedSchema{
		criticalGroups:   groups,
		NonUniqueIndexes: indexes,
	}
}

func nonUniqueIndexName(src string, stmtTokens []token.Token) (string, bool) {
	if len(stmtTokens) < 3 || stmtTokens[0].Kind != token.CREATE || stmtTokens[1].Kind != token.INDEX {
		return "", false
	}
	idx := 2
	if idx+3 <= len(stmtTokens) &&
		stmtTokens[idx].Kind == token.IF &&
		stmtTokens[idx+1].Kind == token.NOT &&
		stmtTokens[idx+2].Kind == token.EXISTS {
		idx += 3
	}
	if idx >= len(stmtTokens) {
		return "", false
	}
	name := unquoteSQLiteIdent(stmtTokens[idx].Text(src))
	if name == "" {
		return "", false
	}
	return name, true
}

func unquoteSQLiteIdent(raw string) string {
	if len(raw) >= 2 {
		switch {
		case raw[0] == '"' && raw[len(raw)-1] == '"':
			return strings.ReplaceAll(raw[1:len(raw)-1], `""`, `"`)
		case raw[0] == '`' && raw[len(raw)-1] == '`':
			return strings.ReplaceAll(raw[1:len(raw)-1], "``", "`")
		case raw[0] == '[' && raw[len(raw)-1] == ']':
			return raw[1 : len(raw)-1]
		}
	}
	return raw
}

func ApplyCriticalSchema(ctx context.Context, tx *sql.Tx) error {
	parsed := CurrentParsedSchema()
	for _, group := range parsed.criticalGroups {
		if _, err := tx.ExecContext(ctx, group); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) missingNonUniqueIndexStmts(ctx context.Context) ([]schemaIndexStmt, error) {
	if s.PostgresSchema != "" {
		return nil, nil
	}
	parsed := CurrentParsedSchema()
	if len(parsed.NonUniqueIndexes) == 0 {
		return nil, nil
	}
	existing := make(map[string]struct{}, len(parsed.NonUniqueIndexes))
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='index'`)
		if err != nil {
			return fmt.Errorf("reading existing sqlite indexes: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return fmt.Errorf("scanning existing sqlite index: %w", err)
			}
			existing[name] = struct{}{}
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	var missing []schemaIndexStmt
	for _, idx := range parsed.NonUniqueIndexes {
		if _, ok := existing[idx.Name]; !ok {
			missing = append(missing, idx)
		}
	}
	return missing, nil
}

// MissingNonUniqueIndexes reports non-unique indexes declared in schema.sql
// that are not yet present in SQLite.
func (s *Store) MissingNonUniqueIndexes(ctx context.Context) ([]string, error) {
	missing, err := s.missingNonUniqueIndexStmts(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(missing))
	for _, idx := range missing {
		names = append(names, idx.Name)
	}
	return names, nil
}

// CleanupStaleUpgradeFiles removes leftover released-schema upgrade staging
// files beside a current-schema SQLite database.
func (s *Store) CleanupStaleUpgradeFiles() error {
	if s.PostgresSchema != "" || s.DBPath == "" {
		return nil
	}
	return cleanupStaleUpgradeFiles(s.DBPath)
}

// EnsureNonUniqueIndexes builds any missing non-unique SQLite indexes from
// schema.sql, one index per storage transaction, passing each write through
// mutate when non-nil. Already-present indexes do not take a write transaction.
func (s *Store) EnsureNonUniqueIndexes(
	ctx context.Context, mutate func(context.Context, func() error) error,
) (int, error) {
	missing, err := s.missingNonUniqueIndexStmts(ctx)
	if err != nil || len(missing) == 0 {
		return 0, err
	}
	if mutate == nil {
		mutate = func(_ context.Context, fn func() error) error { return fn() }
	}
	created := 0
	for _, idx := range missing {
		if err := ctx.Err(); err != nil {
			return created, err
		}
		if err := mutate(ctx, func() error {
			return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				if _, execErr := tx.ExecContext(ctx, idx.SQL); execErr != nil {
					return fmt.Errorf("creating index %s: %w", idx.Name, execErr)
				}
				return nil
			})
		}); err != nil {
			return created, err
		}
		created++
	}
	return created, nil
}
