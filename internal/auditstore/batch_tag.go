package auditstore

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// BatchTags atomically applies one tag assignment choice to an exact bounded
// set of live, revision-fenced nodes. A committed operation ID replays its
// original immutable receipt without consulting current node or tag state.
func (s *Audit) BatchTags(ctx context.Context, request corestore.BatchTagRequest) (corestore.BatchTagReceiptV1, error) {
	targets, digest, err := corestore.ValidateBatchTagRequest(request)
	if err != nil {
		return corestore.BatchTagReceiptV1{}, err
	}

	var receipt corestore.BatchTagReceiptV1
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		stored, err := corestore.LoadBatchTagReceiptTx(ctx, tx, request.OperationID)
		replayed, found, err := corestore.ReplayReceipt(stored, err, stored.RequestDigest == digest,
			fmt.Errorf("operation %s: %w", request.OperationID, corestore.ErrBatchTagOperationConflict))
		if err != nil || found {
			receipt = replayed
			return err
		}

		tag, err := corestore.TagByIDQuery(ctx, tx, request.TagID)
		if err != nil {
			return err
		}
		states, err := corestore.LoadBatchTagTargetsTx(ctx, tx, request.TagID, targets)
		if err != nil {
			return err
		}
		results, err := s.ApplyBatchTagsTx(ctx, tx, request, tag, states, corestore.CatalogTimestamp())
		if err != nil {
			return err
		}
		finalTag, err := corestore.TagByIDQuery(ctx, tx, request.TagID)
		if err != nil {
			return err
		}
		receipt = corestore.BatchTagReceiptV1{
			Version: corestore.BatchTagReceiptV1Version, OperationID: request.OperationID,
			RequestDigest: digest, TagID: request.TagID, Assign: request.Assign,
			TagRevision: finalTag.Revision, AssignmentCount: finalTag.AssignmentCount,
			CompletedAt: corestore.CatalogTimestamp(), Nodes: results,
		}
		receiptJSON, err := corestore.CanonicalBatchTagReceiptV1JSON(receipt)
		if err != nil {
			return fmt.Errorf("encoding batch tag receipt: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO batch_tag_receipts(
			operation_id,request_digest,receipt_json) VALUES($1,$2,$3)`,
			request.OperationID, digest, receiptJSON); err != nil {
			return fmt.Errorf("persisting batch tag receipt %s: %w", request.OperationID, err)
		}
		return nil
	})
	if err != nil {
		return corestore.BatchTagReceiptV1{}, err
	}
	return receipt, nil
}

func (s *Audit) ApplyBatchTagsTx(
	ctx context.Context, tx *sql.Tx, request corestore.BatchTagRequest, tag vaultrecord.Tag,
	states []corestore.BatchTagTargetState, recordedAt string,
) ([]corestore.BatchTagNodeResultV1, error) {
	results := make([]corestore.BatchTagNodeResultV1, len(states))
	changedIDs := make([]int64, 0, len(states))
	for i, state := range states {
		node := state.Node
		changed := state.Assigned != request.Assign
		results[i] = corestore.BatchTagNodeResultV1{
			NodeID: node.ID, ExpectedRevision: node.Revision, Revision: node.Revision, Changed: changed,
		}
		if changed {
			if node.Revision == math.MaxInt64 {
				return nil, fmt.Errorf("node %d revision cannot advance: %w", node.ID, corestore.ErrInvalidBatchTag)
			}
			results[i].Revision++
			changedIDs = append(changedIDs, node.ID)
		}
	}
	if len(changedIDs) == 0 {
		return results, nil
	}
	if tag.Revision > math.MaxInt64-int64(len(changedIDs)) {
		return nil, fmt.Errorf("tag %s revision cannot advance by %d: %w", tag.ID, len(changedIDs), corestore.ErrInvalidBatchTag)
	}
	binds := make([]string, len(changedIDs))
	for i := range binds {
		binds[i] = fmt.Sprintf("$%d", i+2)
	}
	placeholders := strings.Join(binds, ",")
	assignmentSQL := `DELETE FROM node_tags WHERE tag_id=$1 AND node_id IN (` + placeholders + `)`
	if request.Assign {
		assignmentSQL = `INSERT INTO node_tags(node_id,tag_id) SELECT id,$1 FROM nodes WHERE id IN (` + placeholders + `)`
	}
	if _, err := tx.ExecContext(ctx, assignmentSQL, append([]any{tag.ID}, AnyArgs(changedIDs)...)...); err != nil {
		return nil, fmt.Errorf("changing batch tag assignments: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE nodes SET revision=revision+1,modified_at=$1
		WHERE id IN (`+placeholders+`)`, append([]any{recordedAt}, AnyArgs(changedIDs)...)...); err != nil {
		return nil, fmt.Errorf("advancing batch tag nodes: %w", err)
	}
	delta := len(changedIDs)
	if !request.Assign {
		delta = -delta
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tags SET revision=revision+$1, assignment_count=assignment_count+$2 WHERE id=$3`, len(changedIDs), delta, tag.ID); err != nil {
		return nil, fmt.Errorf("advancing batch tag: %w", err)
	}
	if s.PostgresSchema != "" {
		if err := s.RefreshTagPhotoWorkTx(ctx, tx, `node_id IN (`+corestore.NumberedPlaceholders(len(changedIDs), 0)+`)`, AnyArgs(changedIDs)...); err != nil {
			return nil, err
		}
	}
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if active {
		for _, state := range states {
			if state.Assigned == request.Assign {
				continue
			}
			if err := s.persistBatchTagAuditTx(ctx, tx, tag.ID, state.Node, request.Assign, recordedAt); err != nil {
				return nil, err
			}
		}
	}
	if err := corestore.RecordVaultChangesTx(ctx, tx, "tagged", changedIDs...); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *Audit) persistBatchTagAuditTx(
	ctx context.Context, tx *sql.Tx, tagID string, prior corestore.Node, assign bool, recordedAt string,
) error {
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return err
	}
	authority, scopes, nodeSequence, err := s.LoadAuditedNodeAuthority(ctx, tx, prior.ID)
	if err != nil {
		return err
	}
	result := prior
	result.Revision++
	result.ModifiedAt = recordedAt
	return persistAuditedTagAssignment(ctx, tx, s.Vault, operationID, recordedAt, nodeSequence,
		authority, scopes, prior, result, tagID, assign)
}
