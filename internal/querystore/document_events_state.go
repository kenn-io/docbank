package querystore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// DocumentEventsDeriverFingerprint is the SHA-256 of
// DocumentEventsDeriverDescriptor, pinned independently by tests.
const DocumentEventsDeriverFingerprint = "318b62d84e62111958600dc0bb300dad1cd2b0fd20f1d5602bd31c3fbe44f411"

func EffectiveDocumentEventState(
	ctx context.Context,
	q corestore.RowQuerier,
	fingerprint string,
) (photostore.DocumentEventState, error) {
	state, exists, err := StoredDocumentEventState(ctx, q)
	if err != nil {
		return photostore.DocumentEventState{}, err
	}
	if !exists {
		return photostore.DocumentEventState{
			ContractVersion:    document.DocumentEventsContractV1,
			DeriverFingerprint: fingerprint,
			InputEpoch:         1,
			PublicationEpoch:   1,
		}, nil
	}
	if state.DeriverFingerprint != fingerprint {
		state.DeriverFingerprint = fingerprint
		state.InputEpoch++
	}
	return state, nil
}

func StoredDocumentEventState(
	ctx context.Context,
	q corestore.RowQuerier,
) (photostore.DocumentEventState, bool, error) {
	var state photostore.DocumentEventState
	err := q.QueryRowContext(ctx, `SELECT contract_version,deriver_fingerprint,
		input_epoch,publication_epoch,updated_at FROM document_event_state WHERE singleton=1`).
		Scan(&state.ContractVersion, &state.DeriverFingerprint, &state.InputEpoch,
			&state.PublicationEpoch, &state.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return photostore.DocumentEventState{}, false, nil
	}
	if err != nil {
		return photostore.DocumentEventState{}, false, fmt.Errorf("reading document event state: %w", err)
	}
	if state.ContractVersion != document.DocumentEventsContractV1 {
		return photostore.DocumentEventState{}, false, fmt.Errorf("unsupported document event contract %q", state.ContractVersion)
	}
	if err := processingstore.ValidateCatalogSHA256(state.DeriverFingerprint, "stored document event deriver fingerprint"); err != nil {
		return photostore.DocumentEventState{}, false, err
	}
	return state, true, nil
}
