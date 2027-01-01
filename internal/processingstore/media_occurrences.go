package processingstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
)

// ErrMediaOccurrenceConflict reports reuse of a caller revision with changed
// immutable claims.
var ErrMediaOccurrenceConflict = errors.New("media occurrence revision conflict")

// MediaOccurrenceInput is one caller's immutable claim about a source. An
// empty SourceVersionID records an occurrence awaiting its first exact bytes.
type MediaOccurrenceInput struct {
	ID, SourceID, SourceVersionID, Principal, Ref, Revision string
	Filename, PersonRef, SpeakerLabel, MessageJSON          string
}

func (s *Processing) RecordMediaOccurrence(
	ctx context.Context, op MediaOperation, in MediaOccurrenceInput,
) (MediaPublicationReceipt, error) {
	receiptRaw, err := s.WithMediaOperation(ctx, op, func(tx *sql.Tx) (string, error) {
		if err := s.DeclareMediaOccurrenceTx(ctx, tx, in); err != nil {
			return "", err
		}
		receipt := MediaPublicationReceipt{VaultUID: s.Vault, SourceID: in.SourceID,
			SourceVersionID: in.SourceVersionID, OccurrenceID: in.ID, OperationID: op.ID,
			OperationState: MediaOperationSucceeded, CoverageState: "unprocessed"}
		encoded, err := canonical.Marshal(receipt)
		return string(encoded), err
	})
	if err != nil {
		return MediaPublicationReceipt{}, err
	}
	return canonical.Decode[MediaPublicationReceipt]([]byte(receiptRaw))
}

// RevokeMediaOccurrence hides one occurrence, then runs revoked in the same transaction.
func (s *Processing) RevokeMediaOccurrence(
	ctx context.Context, op MediaOperation, occurrenceID, expectedRevision string, revoked func(*sql.Tx) error,
) (MediaPublicationReceipt, error) {
	// The source binding is immutable. Resolve it for the operation receipt,
	// then check the caller's revision inside the revocation transaction.
	err := s.DB.QueryRowContext(ctx, `SELECT source_id FROM media_occurrences
		WHERE occurrence_id=$1 AND caller_principal=$2`, corestore.StoredString(s.PostgresSchema != "", occurrenceID), corestore.StoredString(s.PostgresSchema != "", op.Principal)).Scan(&op.SourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaPublicationReceipt{}, corestore.ErrNotFound
	}
	if err != nil {
		return MediaPublicationReceipt{}, err
	}
	receiptRaw, err := s.WithMediaOperation(ctx, op, func(tx *sql.Tx) (string, error) {
		var revision string
		err := tx.QueryRowContext(ctx, `SELECT caller_revision FROM media_occurrences
			WHERE occurrence_id=$1 AND caller_principal=$2`, corestore.StoredString(s.PostgresSchema != "", occurrenceID), corestore.StoredString(s.PostgresSchema != "", op.Principal)).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return "", corestore.ErrNotFound
		}
		if err != nil {
			return "", err
		}
		if revision != expectedRevision {
			return "", ErrMediaOccurrenceConflict
		}
		if err := s.revokeMediaOccurrenceTx(ctx, tx, op.Principal, occurrenceID); err != nil {
			return "", err
		}
		if err := revoked(tx); err != nil {
			return "", err
		}
		receipt := MediaPublicationReceipt{VaultUID: s.Vault, SourceID: op.SourceID,
			OccurrenceID: occurrenceID, OperationID: op.ID, OperationState: MediaOperationSucceeded,
			CoverageState: "unprocessed"}
		encoded, err := canonical.Marshal(receipt)
		return string(encoded), err
	})
	if err != nil {
		return MediaPublicationReceipt{}, err
	}
	return canonical.Decode[MediaPublicationReceipt]([]byte(receiptRaw))
}

func (s *Processing) DeclareMediaOccurrenceTx(ctx context.Context, tx *sql.Tx, in MediaOccurrenceInput) error {
	if err := validateMediaOccurrenceInput(in); err != nil {
		return err
	}
	if err := s.validateMediaOccurrenceSourceTx(ctx, tx, in.SourceID, in.SourceVersionID); err != nil {
		return err
	}
	stored, found, err := s.MediaOccurrenceByRevisionTx(ctx, tx, in.Principal, in.Ref, in.Revision)
	if err != nil {
		return err
	}
	if found {
		if stored != in {
			return ErrMediaOccurrenceConflict
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO media_occurrences(
			occurrence_id,source_id,source_version_id,caller_principal,caller_occurrence_ref,
			caller_revision,caller_filename,caller_person_ref,speaker_label,message_json,
			visible,first_seen_at,revoked_at
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,1,$11,NULL)`, corestore.StoredString(s.PostgresSchema != "", in.ID), corestore.StoredString(s.PostgresSchema != "", in.SourceID), s.nullableMediaID(in.SourceVersionID),
		corestore.StoredString(s.PostgresSchema != "", in.Principal), corestore.StoredString(s.PostgresSchema != "", in.Ref), corestore.StoredString(s.PostgresSchema != "", in.Revision), corestore.StoredString(s.PostgresSchema != "", in.Filename), corestore.StoredString(s.PostgresSchema != "", in.PersonRef), corestore.StoredString(s.PostgresSchema != "", in.SpeakerLabel),
		in.MessageJSON, corestore.NowRFC3339()); err != nil {
		if s.IsUniqueViolation(err) {
			return ErrMediaOccurrenceConflict
		}
		return fmt.Errorf("declaring media occurrence: %w", err)
	}
	return nil
}

func (s *Processing) revokeMediaOccurrenceTx(ctx context.Context, tx *sql.Tx, principal, id string) error {
	var visible int
	if err := tx.QueryRowContext(ctx, `SELECT visible FROM media_occurrences
			WHERE occurrence_id=$1 AND caller_principal=$2`, corestore.StoredString(s.PostgresSchema != "", id), corestore.StoredString(s.PostgresSchema != "", principal)).Scan(&visible); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return corestore.ErrNotFound
		}
		return err
	}
	if visible != 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE media_occurrences SET visible=0,revoked_at=$1
				WHERE occurrence_id=$2 AND caller_principal=$3`, corestore.NowRFC3339(), corestore.StoredString(s.PostgresSchema != "", id), corestore.StoredString(s.PostgresSchema != "", principal)); err != nil {
			return err
		}
		bindingMatch := `j.execution_identity_json LIKE '%"input_binding":"' || i.input_id || '"%'`
		if s.PostgresSchema != "" {
			bindingMatch = `position('"input_binding":' || i.input_binding_json in j.execution_identity_json)>0`
		}
		attachments := `SELECT a.attachment_id FROM rendition_attachments a
			JOIN rendition_jobs j ON j.job_id=a.build_id
			JOIN media_input_artifacts i ON i.occurrence_id=$1
			WHERE ` + bindingMatch
		// Clear dependent serving pointers before revoking their attachment.
		// Retained sets, vectors and rendition evidence remain available.
		if _, err := DeleteEmbeddingHeadsTx(ctx, tx, s.PostgresSchema != "", `embedding_set_id IN (
			SELECT es.embedding_set_id FROM embedding_sets es
			JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
			WHERE g.attachment_id IN (`+attachments+`))`, corestore.StoredString(s.PostgresSchema != "", id)); err != nil {
			return fmt.Errorf("revoking input-bound embedding heads: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_failures WHERE attachment_id IN (`+attachments+`)`, corestore.StoredString(s.PostgresSchema != "", id)); err != nil {
			return fmt.Errorf("clearing input-bound embedding failures: %w", err)
		}
		if _, err := DeleteRenditionHeadsTx(ctx, tx, s.PostgresSchema != "", `attachment_id IN (`+attachments+`)`, corestore.StoredString(s.PostgresSchema != "", id)); err != nil {
			return fmt.Errorf("revoking input-bound rendition heads: %w", err)
		}
	}
	return nil
}

func validateMediaOccurrenceInput(in MediaOccurrenceInput) error {
	for _, field := range []struct {
		name       string
		value      string
		max        int
		allowEmpty bool
	}{
		{"media occurrence ID", in.ID, 256, false},
		{"media source ID", in.SourceID, 256, false},
		{"media source version ID", in.SourceVersionID, 256, true},
		{"media principal", in.Principal, 256, false},
		{"media occurrence reference", in.Ref, 8192, false},
		{"media caller revision", in.Revision, 256, false},
		{"media filename", in.Filename, 1024, true},
		{"media person reference", in.PersonRef, 1024, true},
		{"media speaker label", in.SpeakerLabel, 128, true},
	} {
		if err := ValidateBoundedMediaText(field.name, field.value, field.max, field.allowEmpty); err != nil {
			return err
		}
	}
	if len(in.MessageJSON) == 0 || len(in.MessageJSON) > 64<<10 || !utf8.ValidString(in.MessageJSON) {
		return errors.New("media message claim must be bounded canonical JSON")
	}
	if err := CanonicalJSONText(in.MessageJSON, "media message claim"); err != nil {
		return errors.New("media message claim must be bounded canonical JSON")
	}
	return nil
}

func ValidateBoundedMediaText(name, value string, maxBytes int, allowEmpty bool) error {
	if (!allowEmpty && value == "") || !utf8.ValidString(value) || len(value) > maxBytes {
		return fmt.Errorf("%s must be bounded UTF-8 of at most %d bytes", name, maxBytes)
	}
	return nil
}

func (s *Processing) validateMediaOccurrenceSourceTx(ctx context.Context, tx *sql.Tx, sourceID, sourceVersionID string) error {
	var found string
	if sourceVersionID == "" {
		if err := tx.QueryRowContext(ctx, `SELECT source_id FROM media_sources WHERE source_id=$1`, corestore.StoredString(s.PostgresSchema != "", sourceID)).Scan(&found); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return corestore.ErrNotFound
			}
			return err
		}
		return nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT source_id FROM media_source_versions
		WHERE source_version_id=$1`, corestore.StoredString(s.PostgresSchema != "", sourceVersionID)).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return corestore.ErrNotFound
		}
		return err
	}
	if found != sourceID {
		return ErrMediaOccurrenceConflict
	}
	return nil
}

func (s *Processing) MediaOccurrenceByRevisionTx(
	ctx context.Context, tx *sql.Tx, principal, reference, revision string,
) (MediaOccurrenceInput, bool, error) {
	var found MediaOccurrenceInput
	var sourceVersion sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT occurrence_id,source_id,source_version_id,
		caller_principal,caller_occurrence_ref,caller_revision,caller_filename,
		caller_person_ref,speaker_label,message_json FROM media_occurrences
		WHERE caller_principal=$1 AND caller_occurrence_ref=$2 AND caller_revision=$3`,
		corestore.StoredString(s.PostgresSchema != "", principal), corestore.StoredString(s.PostgresSchema != "", reference), corestore.StoredString(s.PostgresSchema != "", revision)).Scan(&found.ID, &found.SourceID, &sourceVersion,
		&found.Principal, &found.Ref, &found.Revision, &found.Filename, &found.PersonRef,
		&found.SpeakerLabel, &found.MessageJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaOccurrenceInput{}, false, nil
	}
	if err != nil {
		return MediaOccurrenceInput{}, false, err
	}
	found.SourceVersionID = sourceVersion.String
	return found, true, nil
}

func (s *Processing) nullableMediaID(value string) any {
	if value == "" {
		return nil
	}
	return corestore.StoredString(s.PostgresSchema != "", value)
}
