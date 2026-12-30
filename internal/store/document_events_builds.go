package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
)

var documentEventBuilds = rebuildReceiptTable{
	table: "document_event_builds", label: "document event rebuild",
	conflict: peoplestore.ErrDocumentEventBuildConflict, invalid: peoplestore.ErrDocumentEventBuildInvalid,
	selectSQL: `SELECT operation_id,request_sha256,deriver_fingerprint,
		state,target_epoch,scanned,published,failed,unavailable,started_at,updated_at,finished_at
		FROM document_event_builds WHERE operation_id=$1`,
	insertSQL: `INSERT INTO document_event_builds(
		operation_id,request_sha256,deriver_fingerprint,state,target_epoch,started_at,updated_at,
		scanned,published,failed,unavailable,finished_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,0,0,0,0,NULL)`,
	updateSQL: `UPDATE document_event_builds SET
		state=$1,scanned=$2,published=$3,failed=$4,unavailable=$5,updated_at=$6,finished_at=$7
		WHERE operation_id=$8 AND state='running'`,
	count: func(ctx context.Context, q corestore.MetadataQuerier, b rebuildReceipt) (rebuildCounts, error) {
		var c rebuildCounts
		err := q.QueryRowContext(ctx, `SELECT count(*),
			COALESCE(sum(CASE WHEN a.input_epoch>=$1 AND
				a.input_revision=COALESCE(d.revision,0) AND a.state='indexed' AND
				h.input_epoch=a.input_epoch AND g.inputs_sha256=a.inputs_sha256
				THEN 1 ELSE 0 END),0),
			COALESCE(sum(CASE WHEN a.input_epoch>=$2 AND
				a.input_revision=COALESCE(d.revision,0) AND a.state='failed'
				THEN 1 ELSE 0 END),0),
			COALESCE(sum(CASE WHEN a.input_epoch>=$3 AND
				a.input_revision=COALESCE(d.revision,0) AND a.state='unavailable'
				THEN 1 ELSE 0 END),0)
			FROM content_versions cv
			LEFT JOIN document_event_dirty d ON d.content_version_id=cv.version_id
			LEFT JOIN document_event_attempts a ON a.content_version_id=cv.version_id
			LEFT JOIN document_event_heads h ON h.content_version_id=cv.version_id
			LEFT JOIN document_event_generations g ON g.generation_id=h.generation_id`,
			b.TargetEpoch, b.TargetEpoch, b.TargetEpoch).Scan(&c.selected, &c.published, &c.failed, &c.unavailable)
		if err != nil {
			return rebuildCounts{}, fmt.Errorf("counting document event rebuild progress: %w", err)
		}
		return c, nil
	},
}

// StartDocumentEventRebuild creates or replays one rebuild receipt. Recipe
// installation, the epoch bump, and receipt insertion share one transaction.
func (s *Store) StartDocumentEventRebuild(
	ctx context.Context,
	operationID, requestSHA256 string,
) (peoplestore.DocumentEventBuild, error) {
	if err := corestore.ValidateUUIDv4(operationID); err != nil {
		return peoplestore.DocumentEventBuild{}, errors.New("document event rebuild operation ID must be a UUID")
	}
	if err := processingstore.ValidateCatalogSHA256(requestSHA256, "document event rebuild request digest"); err != nil {
		return peoplestore.DocumentEventBuild{}, err
	}
	b, err := documentEventBuilds.start(ctx, s, operationID, requestSHA256, querystore.DocumentEventsDeriverFingerprint,
		func(tx *sql.Tx) (int64, error) {
			return peoplestore.BumpDocumentEventInputEpochTx(ctx, tx, querystore.DocumentEventsDeriverFingerprint)
		})
	return peoplestore.DocumentEventBuild(b), err
}

// DocumentEventBuild returns one rebuild receipt by operation ID.
func (s *Store) DocumentEventBuild(
	ctx context.Context,
	operationID string,
) (peoplestore.DocumentEventBuild, error) {
	b, err := documentEventBuilds.get(ctx, s, operationID)
	return peoplestore.DocumentEventBuild(b), err
}

// RefreshDocumentEventBuilds updates running receipts from fenced terminal
// attempts. A build remains running while any retained target lacks a current
// attempt at its epoch or a newer one.
func (s *Store) RefreshDocumentEventBuilds(ctx context.Context) error {
	return documentEventBuilds.refresh(ctx, s)
}
