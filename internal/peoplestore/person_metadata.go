package peoplestore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

const MetadataPersonType = "person"

const metadataPersonIdentityType = "person_identity"

const metadataPersonExternalType = "person_external_identity"

const metadataPersonExternalAliasType = "person_external_uid_alias"

const metadataPersonAliasType = "person_alias"

const metadataPersonMergeType = "person_merge"

const metadataPersonSplitType = "person_split"

const MetadataCustodianAssignmentType = "custodian_assignment"

const MetadataPersonAssertionType = "person_document_assertion"

type MetadataPerson struct {
	Type              string  `json:"type"`
	PersonID          string  `json:"person_id" db:"person_id"`
	DisplayName       string  `json:"display_name" db:"display_name,bytes"`
	DisplayNameFolded string  `json:"display_name_folded" db:"display_name_folded,bytes"`
	Origin            string  `json:"origin" db:"origin"`
	State             string  `json:"state" db:"state"`
	Revision          int64   `json:"revision" db:"revision"`
	CreatedAt         string  `json:"created_at" db:"created_at"`
	UpdatedAt         string  `json:"updated_at" db:"updated_at"`
	KeyFaceID         *string `json:"key_face_id,omitempty" db:"key_face_id"`
}

type metadataPersonIdentity struct {
	Type            string `json:"type"`
	IdentityID      string `json:"identity_id" db:"identity_id"`
	PersonID        string `json:"person_id" db:"person_id"`
	Kind            string `json:"kind" db:"kind"`
	ValueNormalized string `json:"value_normalized" db:"value_normalized"`
	ValueDisplay    string `json:"value_display" db:"value_display"`
	ScopeKind       string `json:"scope_kind" db:"scope_kind"`
	ScopeValue      string `json:"scope_value" db:"scope_value"`
	Normalization   string `json:"normalization" db:"normalization"`
	Origin          string `json:"origin" db:"origin"`
	EvidenceKind    string `json:"evidence_kind" db:"evidence_kind"`
	EvidenceID      string `json:"evidence_id" db:"evidence_id,bytes"`
	Confidence      string `json:"confidence" db:"confidence"`
	RecordedAt      string `json:"recorded_at" db:"recorded_at"`
}

type metadataPersonExternalIdentity struct {
	Type                string `json:"type"`
	PersonID            string `json:"person_id" db:"person_id"`
	System              string `json:"system" db:"system"`
	ArchiveID           string `json:"archive_id" db:"archive_id"`
	UID                 string `json:"uid" db:"uid"`
	UIDKind             string `json:"uid_kind" db:"uid_kind"`
	UIDState            string `json:"uid_state" db:"uid_state"`
	LastSeenRevision    *int64 `json:"last_seen_revision" db:"last_seen_revision"`
	DisplayNameSnapshot string `json:"display_name_snapshot" db:"display_name_snapshot,bytes"`
	LinkedAt            string `json:"linked_at" db:"linked_at"`
	UpdatedAt           string `json:"updated_at" db:"updated_at"`
}

type metadataPersonExternalUIDAlias struct {
	Type         string `json:"type"`
	System       string `json:"system" db:"system"`
	ArchiveID    string `json:"archive_id" db:"archive_id"`
	RetiredUID   string `json:"retired_uid" db:"retired_uid"`
	SurvivingUID string `json:"surviving_uid" db:"surviving_uid"`
	ObservedAt   string `json:"observed_at" db:"observed_at"`
}

type metadataPersonAlias struct {
	Type              string  `json:"type"`
	RetiredPersonID   string  `json:"retired_person_id" db:"retired_person_id"`
	SurvivingPersonID *string `json:"surviving_person_id" db:"surviving_person_id"`
	Reason            string  `json:"reason" db:"reason"`
	RetiredAt         string  `json:"retired_at" db:"retired_at"`
}

type metadataPersonMerge struct {
	Type                   string `json:"type"`
	MergeID                string `json:"merge_id" db:"merge_id"`
	OperationID            string `json:"operation_id" db:"operation_id"`
	RequestSHA256          string `json:"request_sha256" db:"request_sha256"`
	SurvivorPersonID       string `json:"survivor_person_id" db:"survivor_person_id"`
	AbsorbedPersonID       string `json:"absorbed_person_id" db:"absorbed_person_id"`
	AbsorbedDisplayName    string `json:"absorbed_display_name" db:"absorbed_display_name,bytes"`
	MovedJSON              []byte `json:"moved_json" db:"moved_json"`
	SurvivorRevisionBefore int64  `json:"survivor_revision_before" db:"survivor_revision_before"`
	SurvivorRevisionAfter  int64  `json:"survivor_revision_after" db:"survivor_revision_after"`
	CreatedAt              string `json:"created_at" db:"created_at"`
}

type metadataPersonSplit struct {
	Type          string `json:"type"`
	OperationID   string `json:"operation_id" db:"operation_id"`
	RequestSHA256 string `json:"request_sha256" db:"request_sha256"`
	ReceiptJSON   []byte `json:"receipt_json" db:"receipt_json"`
	CreatedAt     string `json:"created_at" db:"created_at"`
}

type MetadataCustodianAssignment struct {
	Type             string  `json:"type"`
	AssignmentID     string  `json:"assignment_id" db:"assignment_id"`
	ScopeKind        string  `json:"scope_kind" db:"scope_kind"`
	IngestID         *string `json:"ingest_id" db:"ingest_id"`
	PackageID        *string `json:"package_id" db:"package_id"`
	PackageRecordID  *string `json:"package_record_id" db:"package_record_id"`
	NodeID           *int64  `json:"node_id" db:"node_id"`
	ContentVersionID *string `json:"content_version_id" db:"content_version_id"`
	PersonID         *string `json:"person_id" db:"person_id"`
	RawLabel         string  `json:"raw_label" db:"raw_label,bytes"`
	RawLabelFolded   string  `json:"raw_label_folded" db:"raw_label_folded,bytes"`
	Rank             string  `json:"rank" db:"rank"`
	Basis            string  `json:"basis" db:"basis"`
	SourceRef        string  `json:"source_ref" db:"source_ref,bytes"`
	Revision         int64   `json:"revision" db:"revision"`
	RecordedAt       string  `json:"recorded_at" db:"recorded_at"`
	RetiredAt        *string `json:"retired_at" db:"retired_at"`
}

type MetadataPersonDocumentAssertion struct {
	PhotoMark        *bool  `json:"photo_mark,omitempty" db:"photo_mark"`
	Type             string `json:"type"`
	AssertionID      string `json:"assertion_id" db:"assertion_id"`
	ContentVersionID string `json:"content_version_id" db:"content_version_id"`
	PersonID         string `json:"person_id" db:"person_id"`
	Role             string `json:"role" db:"role"`
	Action           string `json:"action" db:"action"`
	Note             string `json:"note" db:"note,bytes"`
	RecordedAt       string `json:"recorded_at" db:"recorded_at"`
	Revision         int64  `json:"revision" db:"revision"`
}

// PersonMetadataTables exports the person records in dependency order.
var PersonMetadataTables = []corestore.MetadataRecordCodec{
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataPerson]{Record: MetadataPerson{Type: MetadataPersonType}, Table: "persons",
		Suffix: "ORDER BY person_id", Validate: validateMetadataPerson, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPersonIdentity]{Record: metadataPersonIdentity{Type: metadataPersonIdentityType}, Table: "person_identities",
		Suffix: "ORDER BY identity_id", Validate: validateMetadataPersonIdentity, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPersonExternalIdentity]{Record: metadataPersonExternalIdentity{Type: metadataPersonExternalType}, Table: "person_external_identities",
		Suffix: "ORDER BY system,archive_id,uid", Validate: validateMetadataPersonExternalIdentity, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPersonExternalUIDAlias]{Record: metadataPersonExternalUIDAlias{Type: metadataPersonExternalAliasType}, Table: "person_external_uid_aliases",
		Suffix: "ORDER BY system,archive_id,retired_uid", Validate: validateMetadataPersonExternalUIDAlias, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPersonAlias]{Record: metadataPersonAlias{Type: metadataPersonAliasType}, Table: "person_aliases",
		Suffix: "ORDER BY retired_person_id", Validate: validateMetadataPersonAlias, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPersonMerge]{Record: metadataPersonMerge{Type: metadataPersonMergeType}, Table: "person_merges",
		Suffix: "ORDER BY merge_id", Validate: validateMetadataPersonMerge, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPersonSplit]{Record: metadataPersonSplit{Type: metadataPersonSplitType}, Table: "person_splits",
		Suffix: "ORDER BY operation_id", Validate: validateMetadataPersonSplit, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataCustodianAssignment]{Record: MetadataCustodianAssignment{Type: MetadataCustodianAssignmentType}, Table: "custodian_assignments",
		Suffix: "ORDER BY assignment_id", Validate: ValidateMetadataCustodianAssignment, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataPersonDocumentAssertion]{Record: MetadataPersonDocumentAssertion{Type: MetadataPersonAssertionType}, Table: "person_document_assertions",
		Suffix: "ORDER BY assertion_id", Validate: validateMetadataPersonAssertion, CheckExport: true, Insert: func(ctx context.Context, tx *sql.Tx, v MetadataPersonDocumentAssertion, postgres bool) error {
			if v.PhotoMark == nil {
				v.PhotoMark = new(v.Role == photostore.PersonAssertionRoleDepicted && v.Action == photostore.PersonAssertionActionAssert)
			}
			return corestore.InsertMetadataRecord(ctx, tx, "person_document_assertions", v, postgres)
		}}),
	corestore.NewMetadataTable(corestore.MetadataTable[photostore.MetadataPersonMatchCandidate]{Record: photostore.MetadataPersonMatchCandidate{Type: photostore.MetadataPersonCandidateType}, Table: "person_match_candidates",
		Suffix: "ORDER BY candidate_id", Validate: photostore.ValidateMetadataPersonCandidate, CheckExport: true}),
}

func validateMetadataPerson(r MetadataPerson) error {
	if r.Type != MetadataPersonType || corestore.ValidateUUIDv4(r.PersonID) != nil || r.KeyFaceID != nil && corestore.ValidateUUIDv4(*r.KeyFaceID) != nil || r.Revision < 1 ||
		!photostore.ValidPersonName(r.DisplayName) || r.DisplayNameFolded != document.FoldPersonName(r.DisplayName) ||
		!photostore.ValidPersonOrigin(r.Origin) ||
		!slices.Contains([]string{"provisional", "curated", "retired"}, r.State) {
		return errors.New("invalid person metadata")
	}
	if err := corestore.CheckMetadataTime("person created_at", r.CreatedAt); err != nil {
		return err
	}
	return corestore.CheckMetadataTime("person updated_at", r.UpdatedAt)
}

func validateMetadataPersonIdentity(r metadataPersonIdentity) error {
	if r.Type != metadataPersonIdentityType || corestore.ValidateUUIDv4(r.IdentityID) != nil || corestore.ValidateUUIDv4(r.PersonID) != nil ||
		!photostore.ValidPersonOrigin(r.Origin) ||
		!slices.Contains(document.PersonEvidenceKinds(), document.PersonEvidenceKind(r.EvidenceKind)) ||
		r.EvidenceID == "" || len(r.EvidenceID) > document.MaxPersonEvidenceIDBytes ||
		!validPersonConfidence(r.Confidence) {
		return errors.New("invalid person identity metadata")
	}
	normalized, err := document.NormalizeScopedPersonIdentity(document.PersonIdentityKind(r.Kind), r.ValueDisplay, r.ScopeKind, r.ScopeValue)
	if err != nil || normalized.ValueNormalized != r.ValueNormalized || normalized.Normalization != r.Normalization {
		return errors.New("invalid person identity normalization")
	}
	return corestore.CheckMetadataTime("person identity recorded_at", r.RecordedAt)
}

func validateMetadataPersonExternalIdentity(r metadataPersonExternalIdentity) error {
	if r.Type != metadataPersonExternalType || corestore.ValidateUUIDv4(r.PersonID) != nil ||
		!validExternalTuple(r.System, r.ArchiveID, r.UID) || !validExternalIdentityClassification(r.UIDKind, r.UIDState) ||
		!validExternalIdentityDetails(r.DisplayNameSnapshot, r.LastSeenRevision) {
		return errors.New("invalid person external identity metadata")
	}
	if err := corestore.CheckMetadataTime("person external identity linked_at", r.LinkedAt); err != nil {
		return err
	}
	return corestore.CheckMetadataTime("person external identity updated_at", r.UpdatedAt)
}

func validateMetadataPersonExternalUIDAlias(r metadataPersonExternalUIDAlias) error {
	if r.Type != metadataPersonExternalAliasType || r.RetiredUID == r.SurvivingUID ||
		!validExternalTuple(r.System, r.ArchiveID, r.RetiredUID) ||
		!validExternalTuple(r.System, r.ArchiveID, r.SurvivingUID) {
		return errors.New("invalid person external UID alias metadata")
	}
	return corestore.CheckMetadataTime("person external UID alias observed_at", r.ObservedAt)
}

func validateMetadataPersonAlias(r metadataPersonAlias) error {
	if r.Type != metadataPersonAliasType || corestore.ValidateUUIDv4(r.RetiredPersonID) != nil {
		return errors.New("invalid person alias metadata")
	}
	if r.SurvivingPersonID == nil {
		if r.Reason != "deleted" {
			return errors.New("invalid deleted person alias metadata")
		}
	} else if corestore.ValidateUUIDv4(*r.SurvivingPersonID) != nil || *r.SurvivingPersonID == r.RetiredPersonID || r.Reason != "merged" {
		return errors.New("invalid merged person alias metadata")
	}
	return corestore.CheckMetadataTime("person alias retired_at", r.RetiredAt)
}

func validateMetadataPersonMerge(r metadataPersonMerge) error {
	if r.Type != metadataPersonMergeType || corestore.ValidateUUIDv4(r.MergeID) != nil || corestore.ValidateUUIDv4(r.OperationID) != nil ||
		processingstore.ValidateCatalogSHA256(r.RequestSHA256, "person merge request digest") != nil ||
		corestore.ValidateUUIDv4(r.SurvivorPersonID) != nil || corestore.ValidateUUIDv4(r.AbsorbedPersonID) != nil ||
		r.SurvivorPersonID == r.AbsorbedPersonID || !photostore.ValidPersonName(r.AbsorbedDisplayName) ||
		r.SurvivorRevisionBefore < 1 || r.SurvivorRevisionAfter != r.SurvivorRevisionBefore+1 ||
		len(r.MovedJSON) == 0 || len(r.MovedJSON) > document.MaxPersonMergeMovedBytes {
		return errors.New("invalid person merge metadata")
	}
	var moved PersonMergeMoved
	if err := json.Unmarshal(r.MovedJSON, &moved, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("invalid person merge moved authority: %w", err)
	}
	canonicalMoved, err := canonical.Marshal(moved)
	if err != nil || !bytes.Equal(canonicalMoved, r.MovedJSON) {
		return errors.New("person merge moved authority is not canonical")
	}
	for _, c := range moved.FaceCandidates {
		if corestore.ValidateUUIDv4(c.CandidateID) != nil || corestore.ValidateUUIDv4(c.RetainedCandidateID) != nil {
			return errors.New("invalid moved face candidate")
		}
	}
	for _, ids := range [][]string{moved.IdentityIDs, moved.AssignmentIDs, moved.AssertionIDs, moved.SupersededCandidates} {
		if err := validateUniqueMetadataUUIDs(ids); err != nil {
			return err
		}
	}
	for _, external := range moved.ExternalUIDs {
		if !validExternalTuple(external.System, external.ArchiveID, external.UID) {
			return errors.New("invalid person merge external UID")
		}
	}
	for _, identity := range moved.DeduplicatedIdentities {
		if corestore.ValidateUUIDv4(identity.RetainedIdentityID) != nil || identity.RetainedIdentityID == identity.IdentityID {
			return errors.New("invalid person merge retained identity")
		}
		if err := validateMetadataPersonIdentity(metadataPersonIdentity{
			Type: metadataPersonIdentityType, IdentityID: identity.IdentityID, PersonID: r.SurvivorPersonID,
			Kind: identity.Kind, ValueNormalized: identity.ValueNormalized, ValueDisplay: identity.ValueDisplay,
			ScopeKind: identity.ScopeKind, ScopeValue: identity.ScopeValue, Normalization: identity.Normalization,
			Origin: identity.Origin, EvidenceKind: identity.EvidenceKind, EvidenceID: identity.EvidenceID,
			Confidence: identity.Confidence, RecordedAt: identity.RecordedAt,
		}); err != nil {
			return fmt.Errorf("invalid person merge deduplicated identity: %w", err)
		}
	}
	for _, movedAssertion := range moved.DeduplicatedAssertions {
		assertion := movedAssertion.Assertion
		if corestore.ValidateUUIDv4(movedAssertion.RetainedAssertionID) != nil || movedAssertion.RetainedAssertionID == assertion.AssertionID {
			return errors.New("invalid person merge retained assertion")
		}
		if err := validateMetadataPersonAssertion(MetadataPersonDocumentAssertion{
			Type: MetadataPersonAssertionType, AssertionID: assertion.AssertionID, ContentVersionID: assertion.ContentVersionID,
			PersonID: assertion.PersonID, Role: assertion.Role, Action: assertion.Action, Note: assertion.Note,
			RecordedAt: assertion.RecordedAt, Revision: assertion.Revision, PhotoMark: new(assertion.PhotoMark),
		}); err != nil {
			return fmt.Errorf("invalid person merge deduplicated assertion: %w", err)
		}
	}
	return corestore.CheckMetadataTime("person merge created_at", r.CreatedAt)
}

func validateMetadataPersonSplit(r metadataPersonSplit) error {
	if r.Type != metadataPersonSplitType || corestore.ValidateUUIDv4(r.OperationID) != nil ||
		processingstore.ValidateCatalogSHA256(r.RequestSHA256, "person split request digest") != nil || len(r.ReceiptJSON) == 0 {
		return errors.New("invalid person split metadata")
	}
	var receipt PersonSplitReceipt
	if err := json.Unmarshal(r.ReceiptJSON, &receipt, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("invalid person split receipt: %w", err)
	}
	canonicalReceipt, err := canonical.Marshal(receipt)
	if err != nil || !bytes.Equal(canonicalReceipt, r.ReceiptJSON) || receipt.OperationID != r.OperationID ||
		corestore.ValidateUUIDv4(receipt.SourcePersonID) != nil || corestore.ValidateUUIDv4(receipt.NewPersonID) != nil ||
		receipt.SourcePersonID == receipt.NewPersonID || validateUniqueMetadataUUIDs(receipt.MovedIdentityIDs) != nil || validateUniqueMetadataUUIDs(receipt.MovedAssertionIDs) != nil || len(receipt.MovedAssertionIDs) > 1000 ||
		receipt.CreatedAt != r.CreatedAt {
		return errors.New("invalid person split receipt authority")
	}
	return corestore.CheckMetadataTime("person split created_at", r.CreatedAt)
}

func ValidateMetadataCustodianAssignment(r MetadataCustodianAssignment) error {
	if r.Type != MetadataCustodianAssignmentType || corestore.ValidateUUIDv4(r.AssignmentID) != nil || r.Revision < 1 ||
		!photostore.ValidPersonName(r.RawLabel) || r.RawLabelFolded != document.FoldPersonName(r.RawLabel) ||
		!validCustodianClassification(r.Rank, r.Basis) ||
		!validCustodianSourceRef(r.SourceRef) {
		return errors.New("invalid custodian assignment metadata")
	}
	if r.PersonID != nil && corestore.ValidateUUIDv4(*r.PersonID) != nil {
		return errors.New("invalid custodian assignment person")
	}
	switch r.ScopeKind {
	case "collection":
		if r.IngestID == nil || r.PackageID != nil || r.PackageRecordID != nil || r.NodeID != nil || r.ContentVersionID != nil {
			return errors.New("invalid custodian scope coordinates")
		}
	case "package":
		if r.IngestID != nil || r.PackageID == nil || r.PackageRecordID == nil || r.NodeID != nil || r.ContentVersionID != nil {
			return errors.New("invalid custodian scope coordinates")
		}
	case "document":
		if r.IngestID != nil || r.PackageID != nil || r.PackageRecordID != nil || r.NodeID == nil || r.ContentVersionID == nil {
			return errors.New("invalid custodian scope coordinates")
		}
	default:
		return errors.New("invalid custodian assignment scope")
	}
	scope := CustodianScope{Kind: r.ScopeKind}
	if r.IngestID != nil {
		scope.IngestID = *r.IngestID
	}
	if r.PackageID != nil {
		scope.PackageID = *r.PackageID
	}
	if r.PackageRecordID != nil {
		scope.PackageRecordID = *r.PackageRecordID
		scope.HasPackageRecordID = true
	}
	if r.NodeID != nil {
		scope.NodeID = *r.NodeID
	}
	if r.ContentVersionID != nil {
		scope.ContentVersionID = *r.ContentVersionID
	}
	if err := ValidateCustodianScope(scope); err != nil {
		return err
	}
	if scope.Kind == "collection" && corestore.ValidateUUIDv4(scope.IngestID) != nil ||
		scope.Kind == "package" && corestore.ValidateUUIDv4(scope.PackageID) != nil ||
		scope.Kind == "document" && corestore.ValidateUUIDv4(scope.ContentVersionID) != nil {
		return errors.New("invalid custodian assignment scope identity")
	}
	if err := corestore.CheckMetadataTime("custodian assignment recorded_at", r.RecordedAt); err != nil {
		return err
	}
	if r.RetiredAt != nil {
		return corestore.CheckMetadataTime("custodian assignment retired_at", *r.RetiredAt)
	}
	return nil
}

func validateMetadataPersonAssertion(r MetadataPersonDocumentAssertion) error {
	assertion := photostore.PersonDocumentAssertion{AssertionID: r.AssertionID, ContentVersionID: r.ContentVersionID,
		PersonID: r.PersonID, Role: r.Role, Action: r.Action, Note: r.Note, Revision: r.Revision, PhotoMark: r.PhotoMark != nil && *r.PhotoMark}
	if r.Type != MetadataPersonAssertionType || photostore.ValidatePersonAssertion(assertion) != nil {
		return errors.New("invalid person document assertion metadata")
	}
	return corestore.CheckMetadataTime("person document assertion recorded_at", r.RecordedAt)
}

func validateUniqueMetadataUUIDs(ids []string) error {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if corestore.ValidateUUIDv4(id) != nil || seen[id] {
			return errors.New("invalid or repeated person metadata identity")
		}
		seen[id] = true
	}
	return nil
}

func ValidatePersonMetadataState(ctx context.Context, q corestore.MetadataQuerier, version int) error {
	for _, table := range PersonMetadataTablesForSchema(version) {
		if err := table.ValidateRows(ctx, q); err != nil {
			return fmt.Errorf("validating person metadata records: %w", err)
		}
	}
	// Receipts and candidate evidence describe past edits. Later merges, retirement,
	// identity removal, or version deletion do not invalidate retained history.
	checks := []struct {
		name  string
		query string
		args  []any
	}{
		{"person alias authority", `SELECT EXISTS(
			SELECT 1 FROM person_aliases a
			LEFT JOIN persons retired ON retired.person_id=a.retired_person_id
			LEFT JOIN persons survivor ON survivor.person_id=a.surviving_person_id
			WHERE (a.reason='merged' AND (retired.person_id IS NOT NULL OR survivor.person_id IS NULL OR
				EXISTS(SELECT 1 FROM person_aliases next WHERE next.retired_person_id=a.surviving_person_id)))
			   OR (a.reason='deleted' AND (retired.state<>'retired' OR a.surviving_person_id IS NOT NULL))
		)`, nil},
		{"person merge authority", `SELECT EXISTS(
			SELECT 1 FROM person_merges m
			LEFT JOIN persons survivor ON survivor.person_id=m.survivor_person_id
			LEFT JOIN person_aliases survivor_alias ON survivor_alias.retired_person_id=m.survivor_person_id
			LEFT JOIN person_aliases a ON a.retired_person_id=m.absorbed_person_id
			WHERE (survivor.person_id IS NULL AND survivor_alias.retired_person_id IS NULL) OR a.retired_person_id IS NULL
		)`, nil},
		{"custodian scope authority", `SELECT EXISTS(
			SELECT 1 FROM custodian_assignments c
			LEFT JOIN ingests i ON i.id=c.ingest_id
			LEFT JOIN packages p ON p.package_id=c.package_id
			LEFT JOIN content_versions v ON v.version_id=c.content_version_id
			WHERE (c.scope_kind='collection' AND i.id IS NULL)
			   OR (c.scope_kind='package' AND (p.package_id IS NULL OR
			       (c.package_record_id<>'' AND NOT EXISTS(SELECT 1 FROM package_records r
			         WHERE r.package_id=c.package_id AND r.row_id=c.package_record_id))))
			   OR (c.scope_kind='document' AND (v.version_id IS NULL OR v.node_id<>c.node_id))
		)`, nil},
		{"person identity bounds", `SELECT EXISTS(
			SELECT 1 FROM person_identities GROUP BY person_id HAVING COUNT(*)>$1
		)`, []any{document.MaxPersonIdentitiesPerPerson}},
		{"person external identity bounds", `SELECT EXISTS(
			SELECT 1 FROM person_external_identities GROUP BY person_id HAVING COUNT(*)>$1
		)`, []any{document.MaxPersonExternalIdentities}},
		{"person candidate queue bounds", `SELECT COUNT(*)>$1 FROM person_match_candidates WHERE state='open'`, []any{photostore.MaxOpenPersonCandidates}},
		{"person candidate references", `SELECT EXISTS(
			SELECT 1 FROM person_match_candidates c
			WHERE (c.suggested_person_id IS NOT NULL
			  AND NOT EXISTS(SELECT 1 FROM persons p WHERE p.person_id=c.suggested_person_id)
			  AND NOT EXISTS(SELECT 1 FROM person_aliases a WHERE a.retired_person_id=c.suggested_person_id))
			   OR (c.decided_person_id IS NOT NULL
			  AND NOT EXISTS(SELECT 1 FROM persons p WHERE p.person_id=c.decided_person_id)
			  AND NOT EXISTS(SELECT 1 FROM person_aliases a WHERE a.retired_person_id=c.decided_person_id))
		)`, nil},
	}
	for _, check := range checks {
		var invalid bool
		if err := q.QueryRowContext(ctx, check.query, check.args...).Scan(&invalid); err != nil {
			return fmt.Errorf("validating %s: %w", check.name, err)
		}
		if invalid {
			return fmt.Errorf("invalid %s", check.name)
		}
	}
	if err := validatePersonExternalAliasMetadataState(ctx, q); err != nil {
		return err
	}
	return validatePersonSplitMetadataState(ctx, q)
}

func validatePersonExternalAliasMetadataState(ctx context.Context, q corestore.MetadataQuerier) error {
	var externalCycle, externalOverlong bool
	if err := q.QueryRowContext(ctx, `WITH RECURSIVE chain(system,archive_id,start_uid,uid,depth) AS (
		SELECT system,archive_id,retired_uid,surviving_uid,1 FROM person_external_uid_aliases
		UNION ALL
		SELECT c.system,c.archive_id,c.start_uid,a.surviving_uid,c.depth+1
		FROM chain c JOIN person_external_uid_aliases a
		  ON a.system=c.system AND a.archive_id=c.archive_id AND a.retired_uid=c.uid
		WHERE c.depth<65
	) SELECT EXISTS(SELECT 1 FROM chain WHERE uid=start_uid)`).Scan(&externalCycle); err != nil {
		return fmt.Errorf("validating person external UID alias cycles: %w", err)
	}
	if externalCycle {
		return errors.New("invalid person external UID alias cycle")
	}
	if err := q.QueryRowContext(ctx, `WITH RECURSIVE chain(system,archive_id,uid,depth) AS (
		SELECT system,archive_id,surviving_uid,1 FROM person_external_uid_aliases
		UNION ALL
		SELECT c.system,c.archive_id,a.surviving_uid,c.depth+1
		FROM chain c JOIN person_external_uid_aliases a
		  ON a.system=c.system AND a.archive_id=c.archive_id AND a.retired_uid=c.uid
		WHERE c.depth<33
	) SELECT EXISTS(SELECT 1 FROM chain WHERE depth=33)`).Scan(&externalOverlong); err != nil {
		return fmt.Errorf("validating person external UID alias hop limit: %w", err)
	}
	if externalOverlong {
		return errors.New("invalid person external UID alias hop limit")
	}
	return nil
}

func validatePersonSplitMetadataState(ctx context.Context, q corestore.MetadataQuerier) error {
	rows, err := q.QueryContext(ctx, `SELECT operation_id,receipt_json FROM person_splits ORDER BY operation_id`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type splitRecord struct {
		operationID, sourceID, targetID string
	}
	var records []splitRecord
	for rows.Next() {
		var record splitRecord
		var raw []byte
		if err := rows.Scan(&record.operationID, &raw); err != nil {
			return err
		}
		var receipt PersonSplitReceipt
		if err := json.Unmarshal(raw, &receipt, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		record.sourceID, record.targetID = receipt.SourcePersonID, receipt.NewPersonID
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, record := range records {
		var sourceExists, targetExists bool
		if err := q.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM persons WHERE person_id=$1 UNION ALL SELECT 1 FROM person_aliases WHERE retired_person_id=$2),
			EXISTS(SELECT 1 FROM persons WHERE person_id=$3 UNION ALL SELECT 1 FROM person_aliases WHERE retired_person_id=$4)`,
			record.sourceID, record.sourceID, record.targetID, record.targetID).Scan(&sourceExists, &targetExists); err != nil {
			return err
		}
		if !sourceExists || !targetExists {
			return fmt.Errorf("person split %s references missing people", record.operationID)
		}
	}
	return nil
}

type metadataPersonBeforeKey struct {
	Type              string `json:"type"`
	PersonID          string `json:"person_id" db:"person_id"`
	DisplayName       string `json:"display_name" db:"display_name,bytes"`
	DisplayNameFolded string `json:"display_name_folded" db:"display_name_folded,bytes"`
	Origin            string `json:"origin" db:"origin"`
	State             string `json:"state" db:"state"`
	Revision          int64  `json:"revision" db:"revision"`
	CreatedAt         string `json:"created_at" db:"created_at"`
	UpdatedAt         string `json:"updated_at" db:"updated_at"`
}

type metadataPersonAssertionBeforePhotoMark struct {
	Type             string `json:"type"`
	AssertionID      string `json:"assertion_id" db:"assertion_id"`
	ContentVersionID string `json:"content_version_id" db:"content_version_id"`
	PersonID         string `json:"person_id" db:"person_id"`
	Role             string `json:"role" db:"role"`
	Action           string `json:"action" db:"action"`
	Note             string `json:"note" db:"note,bytes"`
	RecordedAt       string `json:"recorded_at" db:"recorded_at"`
	Revision         int64  `json:"revision" db:"revision"`
}

func PersonMetadataTablesForSchema(version int) []corestore.MetadataRecordCodec {
	if version >= corestore.PhotoFaceDecisionsStorageSchemaVersion {
		return PersonMetadataTables
	}
	legacy := map[string]corestore.MetadataRecordCodec{
		MetadataPersonType: corestore.NewMetadataTable(corestore.MetadataTable[metadataPersonBeforeKey]{Record: metadataPersonBeforeKey{Type: MetadataPersonType}, Table: "persons", Suffix: "ORDER BY person_id", CheckExport: true, Validate: func(v metadataPersonBeforeKey) error {
			return validateMetadataPerson(MetadataPerson{Type: v.Type, PersonID: v.PersonID, DisplayName: v.DisplayName, DisplayNameFolded: v.DisplayNameFolded, Origin: v.Origin, State: v.State, Revision: v.Revision, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt})
		}}),
		MetadataPersonAssertionType: corestore.NewMetadataTable(corestore.MetadataTable[metadataPersonAssertionBeforePhotoMark]{Record: metadataPersonAssertionBeforePhotoMark{Type: MetadataPersonAssertionType}, Table: "person_document_assertions", Suffix: "ORDER BY assertion_id", CheckExport: true, Validate: func(v metadataPersonAssertionBeforePhotoMark) error {
			return validateMetadataPersonAssertion(MetadataPersonDocumentAssertion{Type: v.Type, AssertionID: v.AssertionID, ContentVersionID: v.ContentVersionID, PersonID: v.PersonID, Role: v.Role, Action: v.Action, Note: v.Note, RecordedAt: v.RecordedAt, Revision: v.Revision})
		}}),
	}
	tables := slices.Clone(PersonMetadataTables)
	for i, table := range tables {
		if codec, ok := legacy[table.Kind()]; ok {
			tables[i] = codec
		}
	}
	return tables
}
