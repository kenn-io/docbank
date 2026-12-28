package querystore

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/report"
)

type TermPackageRecord struct {
	snapshot            string
	member              CollectionSnapshotMember
	checksum            string
	representative      report.Identity
	representativeIndex int
	hasNative           bool
	hasCompleteNonPage  bool
	captured            []int
}

// ReadTermPackageRecords: Prefer the first captured native, then the main file, then the first captured file in node order.
// A relative outside the report needs only a stable current identity.
func ReadTermPackageRecords(ctx context.Context, q corestore.MetadataQuerier, budget report.Budget, frame *report.Frame, postgres bool) ([]TermPackageRecord, string, error) {
	indexes := make(map[string]int, len(frame.Members))
	for i, m := range frame.Members {
		indexes[m.Identity.VersionID] = i
	}
	reachable, err := readTermReportFamilyVersions(ctx, q, budget, frame, postgres)
	if err != nil {
		return nil, "", err
	}
	join := photostore.OrderedSQLiteJoin(postgres)
	// The reachable versions already span each family, so its number selects
	// every record, including those with no current file.
	rows, err := q.QueryContext(ctx, `WITH captured AS (
		SELECT DISTINCT c.snapshot_id,c.family_id FROM `+(corestore.MetadataJSONDialect{Postgres: postgres}).ArrayValues("$1")+`
		`+join+` collection_snapshot_representations r ON r.content_version_id=value
		JOIN packages p ON p.snapshot_id=r.snapshot_id AND p.direction='received'
		JOIN collection_snapshot_members c ON c.snapshot_id=r.snapshot_id AND c.occurrence_id=r.occurrence_id
	) SELECT m.snapshot_id,m.occurrence_id,m.canonical_json,m.checksum,
		COALESCE(n.id,0),COALESCE(n.current_version_id,''),COALESCE(cv.blob_hash,''),COALESCE(r.role,''),COALESCE(r.text_authority,'')
	FROM collection_snapshot_members m
	LEFT JOIN collection_snapshot_representations r USING(snapshot_id,occurrence_id)
	LEFT JOIN content_versions cv ON cv.version_id=r.content_version_id
	LEFT JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id
		AND n.trashed_at IS NULL AND n.kind='file'
	WHERE m.snapshot_id IN (SELECT snapshot_id FROM captured)
		AND (m.snapshot_id,m.family_id) IN (SELECT snapshot_id,family_id FROM captured)
	ORDER BY m.snapshot_id,m.ordinal,n.id`, reachable)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()
	var records []TermPackageRecord
	var lastSnapshot, lastOccurrence string
	for rows.Next() {
		var snapshot, occurrence, checksum string
		var encoded []byte
		var id report.Identity
		var role, authority string
		if err := rows.Scan(&snapshot, &occurrence, &encoded, &checksum, &id.NodeID, &id.VersionID, &id.SHA256, &role, &authority); err != nil {
			return nil, "", err
		}
		if _, err := budget.Reserve(ctx, 256); err != nil {
			return nil, "", err
		}
		if snapshot != lastSnapshot || occurrence != lastOccurrence {
			if _, err := budget.Reserve(ctx, int64(len(encoded))); err != nil {
				return nil, "", err
			}
			member, err := DecodeSnapshotMember(encoded, checksum)
			if err != nil {
				return nil, "", err
			}
			records = append(records, TermPackageRecord{snapshot: snapshot, member: member, checksum: checksum})
			lastSnapshot, lastOccurrence = snapshot, occurrence
		}
		record := &records[len(records)-1]
		if id.NodeID == 0 {
			continue
		}
		if record.representative.NodeID == 0 {
			record.representative = id
		}
		if i, ok := indexes[id.VersionID]; ok {
			if role != "page_image" && frame.Members[i].Coverage.SearchState == report.StateComplete {
				record.hasCompleteNonPage = true
			}
			main := id.VersionID == record.member.ContentVersionID
			if len(record.captured) == 0 || role == "native" && (main || !record.hasNative) || main && !record.hasNative {
				record.representative = id
				record.representativeIndex = i
			}
			if role == "native" {
				record.hasNative = true
			}
			if role == "supplied_text" && authority != "supplied" {
				frame.Members[i].RequiredText = true
			}
			if !slices.Contains(record.captured, i) {
				record.captured = append(record.captured, i)
			}
		}
	}
	for _, r := range records {
		r.bindMembers(frame)
	}
	return records, reachable, rows.Err()
}

func (record TermPackageRecord) bindMembers(frame *report.Frame) {
	for _, i := range record.captured {
		member := &frame.Members[i]
		member.RecordID = record.representative.VersionID
		member.RequiredText = member.RequiredText || !record.hasCompleteNonPage
	}
}

func (record TermPackageRecord) AddDates(ctx context.Context, budget report.Budget, frame *report.Frame) error {
	if len(record.captured) == 0 || record.member.FrozenFieldsJSON == "" {
		return nil
	}
	var fields []PackageFrozenField
	if err := json.Unmarshal([]byte(record.member.FrozenFieldsJSON), &fields); err != nil {
		return err
	}
	for _, f := range fields {
		raw, ok := record.rawDateField(f)
		if !ok {
			continue
		}
		for _, i := range record.captured {
			if frame.Request.SelectedDocuments == nil && i != record.representativeIndex {
				continue
			}
			raw.Document = frame.Members[i].Identity
			if _, err := budget.Reserve(ctx, int64(1024+len(raw.Raw)+len(raw.Normalized))); err != nil {
				return err
			}
			frame.RawDateFields = append(frame.RawDateFields, raw)
		}
	}
	return nil
}

// rawDateField adapts a disclosable load file date column. The ordinal keeps
// columns that share a name distinct.
func (record TermPackageRecord) rawDateField(f PackageFrozenField) (report.RawDateField, bool) {
	field := f.Field
	claim := field.Value.Time
	if f.Sensitive || claim == nil || claim.DateValue == "" || report.LoadFileDateRole(field.Canonical) == "" {
		return report.RawDateField{}, false
	}
	raw := report.RawDateField{Namespace: "loadfile", Key: field.Canonical, SourceField: fmt.Sprintf("%s[%d]", field.Column, field.Ordinal), Raw: field.Raw, Normalized: claim.DateValue, Precision: claim.Precision, GenerationID: record.member.OccurrenceID, GenerationSHA256: record.checksum}
	if claim.UTCKey != nil {
		raw.Normalized = *claim.UTCKey
	}
	if claim.TimezoneKind == "named" {
		raw.Timezone = claim.ZoneText
	}
	return raw, true
}
