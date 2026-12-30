package productionstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/pdfstamp"
	"go.kenn.io/docbank/internal/querystore"
)

type packageLabelCursor struct {
	Label            string `json:"label"`
	FilterPackageID  string `json:"filter_package_id"`
	FilterLabelSet   string `json:"filter_label_set"`
	FilterProvenance string `json:"filter_provenance"`
	PackageID        string `json:"package_id"`
	Provenance       string `json:"provenance"`
	LabelSet         string `json:"label_set"`
	OccurrenceID     string `json:"occurrence_id"`
	ArtifactID       string `json:"artifact_id"`
	PageNumber       int    `json:"page_number"`
	Endpoint         string `json:"endpoint"`
}

// PackageTimelineInput retains the sender's exact row bytes beside the package
// timezone declaration and production date. Callers parse claims explicitly.
type PackageTimelineInput struct {
	PackageID        string `json:"package_id"`
	OccurrenceID     string `json:"occurrence_id"`
	RowID            string `json:"row_id"`
	RawJSON          []byte `json:"raw_json" format:"byte"`
	DeclaredTimezone string `json:"declared_timezone"`
	ProducedOn       string `json:"produced_on"`
}

// PackageMembers pages the immutable snapshot selected by a package.
func (s *Productions) PackageMembers(ctx context.Context, packageID string, afterOrdinal, limit int) ([]querystore.CollectionSnapshotMember, error) {
	if corestore.ValidateUUIDv4(packageID) != nil || afterOrdinal < 0 || limit < 1 || limit > 250 {
		return nil, querystore.ErrPackageConflict
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var snapshotID sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT snapshot_id FROM packages WHERE package_id=$1`, packageID).Scan(&snapshotID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, corestore.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !snapshotID.Valid || snapshotID.String == "" {
		return nil, nil
	}
	members, err := loadSnapshotMembersTx(ctx, tx, snapshotID.String, afterOrdinal, limit, s.PostgresSchema != "")
	if err != nil {
		return nil, err
	}
	return members, tx.Commit()
}

// PackageCommittedReceipt identifies the version retained for a sender row.
type PackageCommittedReceipt struct {
	PackageID        string `json:"package_id" format:"uuid"`
	RowID            string `json:"row_id" pattern:"^[0-9a-f]{64}$"`
	LoadFile         string `json:"load_file"`
	RowOrdinal       int    `json:"row_ordinal" minimum:"1"`
	ContentVersionID string `json:"content_version_id" format:"uuid"`
}

// PackageCommittedReceipts pages committed rows by record key, independently
// of whether the import published a snapshot.
func (s *Productions) PackageCommittedReceipts(ctx context.Context, packageID, afterRowID string, limit int) ([]PackageCommittedReceipt, error) {
	if corestore.ValidateUUIDv4(packageID) != nil || afterRowID != "" && !canonical.IsSHA256Hex(afterRowID) || limit < 1 || limit > 250 {
		return nil, querystore.ErrPackageConflict
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM packages WHERE package_id=$1)`, packageID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, corestore.ErrNotFound
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.record_key,p.load_file,p.row_ordinal,r.content_version_id
		FROM package_import_receipts r JOIN package_records p ON p.package_id=r.package_id AND p.row_id=r.record_key
		WHERE r.package_id=$1 AND r.state='committed' AND r.record_key>$2
		ORDER BY r.record_key LIMIT $3`, packageID, afterRowID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]PackageCommittedReceipt, 0)
	for rows.Next() {
		item := PackageCommittedReceipt{PackageID: packageID}
		if err := rows.Scan(&item.RowID, &item.LoadFile, &item.RowOrdinal, &item.ContentVersionID); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return items, tx.Commit()
}

// PackageRecordRowIDs maps each occurrence on one member page to its retained
// row key. Occurrences without a retained row are absent from the result.
func (s *Productions) PackageRecordRowIDs(ctx context.Context, packageID string, occurrenceIDs []string) (map[string]string, error) {
	if corestore.ValidateUUIDv4(packageID) != nil || len(occurrenceIDs) > 250 {
		return nil, querystore.ErrPackageConflict
	}
	result := make(map[string]string, len(occurrenceIDs))
	if len(occurrenceIDs) == 0 {
		return result, nil
	}
	args := make([]any, 0, len(occurrenceIDs)+1)
	args = append(args, packageID)
	for _, occurrenceID := range occurrenceIDs {
		if !validPackageOccurrenceID(occurrenceID) {
			return nil, querystore.ErrPackageConflict
		}
		args = append(args, occurrenceID)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT occurrence_id,row_id FROM package_records
		WHERE package_id=$1 AND occurrence_id IN (`+corestore.NumberedPlaceholders(len(occurrenceIDs), 1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var occurrenceID, rowID string
		if err := rows.Scan(&occurrenceID, &rowID); err != nil {
			return nil, err
		}
		result[occurrenceID] = rowID
	}
	return result, rows.Err()
}

// PackageSourcePath returns the path recorded at package import for this version,
// or an empty string if the version didn't come from a package.
func (s *Productions) PackageSourcePath(ctx context.Context, versionID string) (string, error) {
	var original string
	err := s.DB.QueryRowContext(ctx, `SELECT p.original_path
		FROM provenance_version_bindings b JOIN provenance p ON p.identity=b.provenance_identity
		JOIN ingests i ON i.id=p.ingest_id AND i.source_kind='package:loadfile'
		WHERE b.content_version_id=$1
		ORDER BY p.identity LIMIT 1`, versionID).Scan(&original)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return original, err
}

// PackageRecordByOccurrence resolves the opaque record key used by package
// browser members without treating a received label as a global identifier.
func (s *Productions) PackageRecordByOccurrence(ctx context.Context, packageID, occurrenceID string) (PackageRecordRow, error) {
	if corestore.ValidateUUIDv4(packageID) != nil || !validPackageOccurrenceID(occurrenceID) {
		return PackageRecordRow{}, querystore.ErrPackageConflict
	}
	var rowID string
	err := s.DB.QueryRowContext(ctx, `SELECT row_id FROM package_records WHERE package_id=$1 AND occurrence_id=$2`,
		packageID, corestore.StoredString(s.PostgresSchema != "", occurrenceID)).Scan(&rowID)
	if errors.Is(err, sql.ErrNoRows) {
		return PackageRecordRow{}, corestore.ErrNotFound
	}
	if err != nil {
		return PackageRecordRow{}, err
	}
	return loadPackageRecordTx(ctx, s.DB, packageID, rowID)
}

// PackageLabels returns every received and assigned label for one occurrence.
func (s *Productions) PackageLabels(ctx context.Context, packageID, occurrenceID string) ([]PackageLabelRow, error) {
	if corestore.ValidateUUIDv4(packageID) != nil || !validPackageOccurrenceID(occurrenceID) {
		return nil, querystore.ErrPackageConflict
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT package_id,provenance,label_set,label,
		occurrence_id,content_version_id,COALESCE(artifact_id,''),COALESCE(page_number,0),page_state,endpoint
		FROM package_labels WHERE package_id=$1 AND occurrence_id=$2
		ORDER BY package_id,provenance,label_set,occurrence_id,COALESCE(artifact_id,''),COALESCE(page_number,0),endpoint`,
		packageID, corestore.StoredString(s.PostgresSchema != "", occurrenceID))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]PackageLabelRow, 0)
	for rows.Next() {
		var item PackageLabelRow
		if err := rows.Scan(&item.PackageID, &item.Provenance, &item.LabelSet, &item.Label,
			&item.OccurrenceID, &item.ContentVersionID, &item.ArtifactID,
			&item.PageNumber, &item.PageState, &item.Endpoint); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func validPackageOccurrenceID(value string) bool {
	if len(value) != 32 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// PackageTimelineInputs returns retained rows in stable source order.
func (s *Productions) PackageTimelineInputs(ctx context.Context, packageID, afterRowID string, limit int) ([]PackageTimelineInput, error) {
	if corestore.ValidateUUIDv4(packageID) != nil || afterRowID != "" && !canonical.IsSHA256Hex(afterRowID) || limit < 1 || limit > 250 {
		return nil, querystore.ErrPackageConflict
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var profileJSON []byte
	var producedOn string
	err = tx.QueryRowContext(ctx, `SELECT profile_json,COALESCE(produced_on,'') FROM packages WHERE package_id=$1`, packageID).
		Scan(&profileJSON, &producedOn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, corestore.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	profile, err := canonical.Decode[loadfile.Profile](profileJSON)
	if err != nil {
		return nil, querystore.ErrPackageConflict
	}
	afterOrdinal := 0
	if afterRowID != "" {
		err = tx.QueryRowContext(ctx, `SELECT row_ordinal FROM package_records WHERE package_id=$1 AND row_id=$2`,
			packageID, afterRowID).Scan(&afterOrdinal)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, querystore.ErrPackageConflict
		}
		if err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT occurrence_id,row_id,raw_json FROM package_records
		WHERE package_id=$1 AND (row_ordinal>$2 OR (row_ordinal=$3 AND row_id>$4))
		ORDER BY row_ordinal,row_id LIMIT $5`, packageID, afterOrdinal, afterOrdinal, afterRowID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	inputs := make([]PackageTimelineInput, 0)
	for rows.Next() {
		input := PackageTimelineInput{PackageID: packageID, DeclaredTimezone: profile.DeclaredTimezone, ProducedOn: producedOn}
		if err := rows.Scan(&input.OccurrenceID, &input.RowID, &input.RawJSON); err != nil {
			return nil, err
		}
		inputs = append(inputs, input)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return inputs, tx.Commit()
}

// PackageLabelCandidates returns a bounded stable page without collapsing
// reused sender labels. The opaque cursor is safe to pass directly to an API.
func (s *Productions) PackageLabelCandidates(ctx context.Context, label, packageID, labelSet, provenance, after string, limit int) ([]PackageLabelRow, string, error) {
	if label == "" || len(label) > pdfstamp.MaxLabelChars || packageID != "" && corestore.ValidateUUIDv4(packageID) != nil ||
		labelSet != "" && len(labelSet) > 256 ||
		provenance != "" && !slices.Contains([]string{PackageDirectionReceived, "assigned"}, provenance) ||
		limit < 1 || limit > 250 {
		return nil, "", querystore.ErrPackageConflict
	}
	var cursor packageLabelCursor
	if after != "" {
		raw, err := base64.RawURLEncoding.DecodeString(after)
		if err != nil {
			return nil, "", querystore.ErrPackageConflict
		}
		cursor, err = canonical.Decode[packageLabelCursor](raw)
		if err != nil || cursor.PackageID != "" && corestore.ValidateUUIDv4(cursor.PackageID) != nil || cursor.OccurrenceID == "" ||
			cursor.Label != label || cursor.FilterPackageID != packageID ||
			cursor.FilterLabelSet != labelSet || cursor.FilterProvenance != provenance {
			return nil, "", querystore.ErrPackageConflict
		}
	}
	// PostgreSQL text cannot hold NUL, but imported labels can. Stamps are printable ASCII.
	stampLabel := label
	if strings.ContainsRune(label, '\x00') {
		stampLabel = ""
	}
	// Published pages carry their own labels, even for packages imported before
	// stamping. Use the namespace as the label set and the source document's page.
	pg := s.PostgresSchema != ""
	rows, err := s.DB.QueryContext(ctx, `SELECT package_id,provenance,label_set,label,
		occurrence_id,content_version_id,COALESCE(artifact_id,''),COALESCE(page_number,0),page_state,endpoint
		FROM (
			SELECT package_id,provenance,label_set,label,occurrence_id,content_version_id,artifact_id,page_number,page_state,endpoint
			FROM package_labels WHERE label=$1
			UNION ALL
			SELECT COALESCE(p.package_id,''),'assigned',`+corestore.StoredStringSQL(pg, "l.namespace_id")+`,`+corestore.StoredStringSQL(pg, "ap.label")+`,
				ap.occurrence_id,sm.content_version_id,`+corestore.StoredStringSQL(pg, "a.artifact_id")+`,ap.source_page,'verified','page'
			FROM bates_artifact_pages ap JOIN bates_artifacts a USING(artifact_id)
			JOIN bates_allocations l USING(allocation_id)
			LEFT JOIN packages p ON p.snapshot_id=l.snapshot_id
			JOIN collection_snapshot_members sm ON sm.snapshot_id=l.snapshot_id AND sm.occurrence_id=ap.occurrence_id
			WHERE ap.label=$2
		) labels WHERE ($3='' OR package_id=$4) AND ($5 OR label_set=$6)
		AND ($7='' OR provenance=$8)
		AND ($9='' OR (package_id,provenance,label_set,occurrence_id,
		COALESCE(artifact_id,''),COALESCE(page_number,0),endpoint)>($10,$11,$12,$13,$14,$15,$16))
		ORDER BY package_id,provenance,label_set,occurrence_id,COALESCE(artifact_id,''),COALESCE(page_number,0),endpoint
		LIMIT $17`, corestore.StoredString(pg, label), stampLabel, packageID, packageID, labelSet == "", corestore.StoredString(pg, labelSet), provenance, provenance,
		after, cursor.PackageID, cursor.Provenance, corestore.StoredString(pg, cursor.LabelSet), corestore.StoredString(pg, cursor.OccurrenceID),
		corestore.StoredString(pg, cursor.ArtifactID), cursor.PageNumber, cursor.Endpoint, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()
	items := make([]PackageLabelRow, 0, limit+1)
	for rows.Next() {
		var item PackageLabelRow
		if err := rows.Scan(&item.PackageID, &item.Provenance, &item.LabelSet, &item.Label,
			&item.OccurrenceID, &item.ContentVersionID, &item.ArtifactID,
			&item.PageNumber, &item.PageState, &item.Endpoint); err != nil {
			return nil, "", err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(items) <= limit {
		return items, "", nil
	}
	items = items[:limit]
	last := items[len(items)-1]
	encoded, err := canonical.Marshal(packageLabelCursor{Label: label, FilterPackageID: packageID,
		FilterLabelSet: labelSet, FilterProvenance: provenance, PackageID: last.PackageID,
		Provenance: last.Provenance, LabelSet: last.LabelSet, OccurrenceID: last.OccurrenceID,
		ArtifactID: last.ArtifactID, PageNumber: last.PageNumber, Endpoint: last.Endpoint})
	if err != nil {
		return nil, "", err
	}
	return items, base64.RawURLEncoding.EncodeToString(encoded), nil
}
