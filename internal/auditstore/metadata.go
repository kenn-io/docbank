package auditstore

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"

	"go.kenn.io/docbank/internal/corestore"
)

type MetadataAuditAuthority struct {
	Type                       string `json:"type"`
	LineageID                  string `json:"lineage_id" db:"lineage_id"`
	OperationSequenceHighWater uint64 `json:"operation_sequence_high_water" db:"operation_sequence_high_water"`
	AllocationGenesisDigest    string `json:"allocation_genesis_digest" db:"allocation_genesis_digest"`
	AllocationEntryCount       uint64 `json:"allocation_entry_count" db:"allocation_entry_count"`
	AllocationHead             string `json:"allocation_head" db:"allocation_head"`
	Singleton                  int    `json:"-" db:"singleton"`
}

type MetadataAuditScope struct {
	Type              string `json:"type"`
	ScopeID           string `json:"scope_id" db:"scope_id"`
	TargetNodeID      uint64 `json:"target_node_id" db:"target_node_id"`
	EnableOperationID string `json:"enable_operation_id" db:"enable_operation_id"`
	EntryCount        uint64 `json:"entry_count" db:"entry_count"`
	ChainHead         string `json:"chain_head" db:"chain_head"`
}

type MetadataAuditMembership struct {
	Type           string `json:"type"`
	ScopeID        string `json:"scope_id" db:"scope_id"`
	NodeID         uint64 `json:"node_id" db:"node_id"`
	BaselineDigest string `json:"baseline_digest" db:"baseline_digest"`
}

// NewMetadataJSONWriter is the single JSONL encoding boundary used by exports
// and exact projected-size calculations. Keeping both on this encoder prevents
// previews from estimating a different wire representation than backups use.
func NewMetadataJSONWriter(w io.Writer) corestore.MetadataWrite {
	enc := jsontext.NewEncoder(w)
	return func(v any) error {
		if err := json.MarshalEncode(enc, v, json.Deterministic(true), jsontext.EscapeForJS(true)); err != nil {
			return fmt.Errorf("encoding metadata: %w", err)
		}
		return nil
	}
}

const MetadataAuditAuthorityType = "audit_authority"

const MetadataAuditScopeType = "audit_scope"

const MetadataAuditMembershipType = "audit_membership"
