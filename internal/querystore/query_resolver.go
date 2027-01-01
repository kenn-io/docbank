package querystore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/search/textmatch"
)

// QueryResolver uses the caller's read view. Snapshot execution must pass its
// own transaction here rather than resolving against a second connection.
type QueryResolver struct {
	Q        corestore.RowQuerier
	Postgres bool
}

func (r QueryResolver) checkPath(ctx context.Context, path string) error {
	segments := corestore.SplitPath(path)
	encoded, err := json.Marshal(segments)
	if err != nil {
		return err
	}
	var found bool
	if err := r.Q.QueryRowContext(ctx, corestore.LivePathCTE(r.Postgres)+`
		SELECT EXISTS (SELECT 1 FROM resolved WHERE depth = $2)`, string(encoded), len(segments)).Scan(&found); err != nil {
		return fmt.Errorf("checking query path: %w", err)
	}
	if !found {
		return query.ErrUnknownReference
	}
	return nil
}

func (r QueryResolver) PhotoMetadataHeadsFirst(ctx context.Context, value string) (bool, error) {
	var dense bool
	err := r.Q.QueryRowContext(ctx, `WITH capacity AS MATERIALIZED (SELECT COUNT(*)+1 AS n FROM source_metadata_heads)
 SELECT (SELECT COUNT(*) FROM (SELECT 1 FROM photo_metadata_fts WHERE photo_metadata_fts MATCH ? LIMIT (SELECT n FROM capacity))) = (SELECT n FROM capacity)`,
		`text : `+quoteFTSOperand(value, false)).Scan(&dense)
	if err != nil {
		return false, fmt.Errorf("checking photo metadata matches: %w", err)
	}
	return dense, nil
}

// photoCaptureNarrow reports whether at most half the timeline's photos
// fall in the sort-key range, reading just over half of them to say so.
func (r QueryResolver) photoCaptureNarrow(ctx context.Context, seek string, args []any) (bool, error) {
	var narrow bool
	err := r.Q.QueryRowContext(ctx, `WITH half AS MATERIALIZED (SELECT COUNT(*)/2 AS n FROM photo_timeline)
 SELECT (SELECT COUNT(*) FROM (SELECT 1 FROM photo_timeline pl WHERE `+seek+` LIMIT (SELECT n+1 FROM half))) <= (SELECT n FROM half)`,
		args...).Scan(&narrow)
	if err != nil {
		return false, fmt.Errorf("checking photo capture range: %w", err)
	}
	return narrow, nil
}

func (r QueryResolver) Resolve(
	ctx context.Context, kind query.ReferenceKind, value string, byID bool,
) (query.Reference, error) {
	if err := ctx.Err(); err != nil {
		return query.Reference{}, err
	}
	if byID {
		if err := corestore.ValidateUUIDv4(value); err != nil {
			return query.Reference{}, query.ErrUnknownReference
		}
	} else {
		var err error
		switch kind {
		case query.ReferencePerson:
			value = document.FoldPersonName(value)
		case query.ReferenceTag:
			value, err = vaultrecord.NormalizeTagName(value)
		case query.ReferenceCollection:
			value, _, err = NormalizeOptionalCollectionLabel(&value)
		case query.ReferenceSaved:
			value, err = normalizeLabelName(value, ErrInvalidSavedQuery)
		default:
			return query.Reference{}, fmt.Errorf("unsupported reference kind %q", kind)
		}
		if err != nil {
			return query.Reference{}, query.ErrUnknownReference
		}
	}
	var ref query.Reference
	var err error
	switch kind {
	case query.ReferencePerson:
		ref.Dependency.Kind = kind
		if byID {
			err = r.Q.QueryRowContext(ctx, `SELECT person_id,revision FROM persons WHERE person_id=COALESCE((SELECT surviving_person_id FROM person_aliases WHERE retired_person_id=$1),$2) AND state<>'retired'`, value, value).Scan(&ref.Dependency.ID, &ref.Dependency.Revision)
		} else {
			var count int
			count, ref.Dependency.ID, ref.Dependency.Revision, err = r.peopleNamed(ctx, value)
			if err == nil && count == 0 {
				err = query.ErrUnknownReference
			}
			if err == nil && count > 1 {
				err = &query.ExpressionError{Message: "several people have this name; use a person ID"}
			}
		}
	case query.ReferenceTag:
		selector := "name=$1"
		if byID {
			selector = "id=$1"
		}
		ref.Dependency.Kind = kind
		err = r.Q.QueryRowContext(ctx, `SELECT id, revision FROM tags WHERE `+selector, value).
			Scan(&ref.Dependency.ID, &ref.Dependency.Revision)
	case query.ReferenceCollection:
		id := value
		if !byID {
			err = r.Q.QueryRowContext(ctx, `SELECT ingest_id FROM collection_labels WHERE label=$1`, value).Scan(&id)
		}
		if err == nil {
			var label CollectionLabel
			label, _, err = CollectionLabelTx(ctx, r.Q, id, r.Postgres)
			ref.Dependency = query.Dependency{Kind: kind, ID: id, Revision: label.Revision}
		}
	case query.ReferenceSaved:
		ref, err = r.saved(ctx, value, byID)
	default:
		return query.Reference{}, fmt.Errorf("unsupported reference kind %q", kind)
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, corestore.ErrNotFound) {
		return query.Reference{}, query.ErrUnknownReference
	}
	if err != nil {
		return query.Reference{}, fmt.Errorf("resolving %s reference: %w", kind, err)
	}
	return ref, nil
}

// peopleNamed counts the active people with this folded name, returning one.
// When nobody has it exactly, names are compared under the matching rule, as
// people search compares them.
func (r QueryResolver) peopleNamed(ctx context.Context, name string) (count int, id string, revision int64, err error) {
	read := func(match string, arg any) error {
		return r.Q.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(person_id),''),COALESCE(MIN(revision),0) FROM persons
 WHERE state<>'retired' AND `+match, arg).Scan(&count, &id, &revision)
	}
	err = read("display_name_folded=$1", corestore.StoredString(r.Postgres, name))
	if err != nil || count > 0 {
		return count, id, revision, err
	}
	switch {
	case !r.Postgres:
		err = read("instr(display_name_folded,char(0))=0 AND docbank_match_text_v1(display_name_folded)=$1", textmatch.Fold(name))
	case !strings.ContainsRune(name, 0):
		// PostgreSQL TEXT can't hold NUL, so such names only match exactly.
		err = read(`CASE WHEN position('\x00'::bytea in display_name_folded)=0
 THEN match_text(convert_from(display_name_folded,'UTF8'))=match_text($1) ELSE false END`, name)
	}
	return count, id, revision, err
}

func (r QueryResolver) saved(ctx context.Context, value string, byID bool) (query.Reference, error) {
	selector := "name=$1"
	if byID {
		selector = "id=$1"
	}
	record, err := scanSavedQuery(r.Q.QueryRowContext(ctx, `
		SELECT id,name,description,kind,payload,fingerprint,revision,created_at,updated_at
		FROM saved_queries WHERE `+selector+` AND kind=$2`, value, SavedQueryKindQuery))
	if err != nil {
		return query.Reference{}, err
	}
	canonical, fingerprint, err := canonicalizeSavedQueryPayload(record.Kind, record.Payload)
	if err != nil {
		return query.Reference{}, fmt.Errorf("invalid stored query %s: %w", record.ID, err)
	}
	if fingerprint != record.Fingerprint {
		return query.Reference{}, fmt.Errorf("stored query %s fingerprint mismatch", record.ID)
	}
	parsed, err := query.Parse(canonical)
	if err != nil {
		return query.Reference{}, fmt.Errorf("decoding stored query %s: %w", record.ID, err)
	}
	return query.Reference{
		Dependency: query.Dependency{Kind: query.ReferenceSaved, ID: record.ID, Revision: record.Revision},
		Query:      &parsed,
	}, nil
}

// personMentionNames includes aliases and names absorbed by the current person.
func (r QueryResolver) personMentionNames(ctx context.Context, id string) ([]string, error) {
	var name string
	if err := r.Q.QueryRowContext(ctx, `SELECT display_name FROM persons WHERE person_id=$1`, id).Scan(&name); err != nil {
		return nil, err
	}
	var names []string
	if !strings.ContainsRune(name, '\x00') {
		names = append(names, name)
	}
	q, ok := r.Q.(corestore.RowsQuerier)
	if !ok {
		return nil, errors.New("person aliases require a rows querier")
	}
	alias := corestore.StoredStringSQL(r.Postgres, "i.value_display")
	rows, err := q.QueryContext(ctx, `SELECT `+alias+` FROM person_identities i
		WHERE i.person_id=$1 AND i.kind='name_alias'
		UNION SELECT m.absorbed_display_name FROM person_merges m
		JOIN person_aliases a ON a.retired_person_id=m.absorbed_person_id
		WHERE a.surviving_person_id=$2 ORDER BY 1`, id, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var alias string
		if err := rows.Scan(&alias); err != nil {
			return nil, err
		}
		if alias != "" && alias != name && !strings.ContainsRune(alias, '\x00') {
			names = append(names, alias)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return names, nil
}
