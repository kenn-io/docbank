package productionstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
)

const (
	metadataPackageRecordType        = "package_record"
	metadataPackageLabelType         = "package_label"
	metadataPackageImportReceiptType = "package_import_receipt"
	MetadataPackageImportJobType     = "package_import_job"
)

var packageImportJobStates = []string{PackageJobQueued, PackageJobRunning,
	packageStateComplete, packageStatePartial, packageStateFailed, "cancelled"}

// PackageImportJobRow is the portable job authority. The worker lease (epoch,
// token, claim owner, expiry) is process state and is never exported.
type PackageImportJobRow struct {
	PackageImportJobRequest

	State       string `json:"state"`
	FailureCode string `json:"failure_code,omitzero"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

type MetadataPackageImportRow struct {
	Type          string         `json:"type"`
	CanonicalJSON jsontext.Value `json:"canonical_json"`
	Checksum      string         `json:"checksum"`
}

func writePackageImportMetadataRow(write corestore.MetadataWrite, kind string, value any) error {
	encoded, checksum, err := SnapshotRowBytes(value)
	if err != nil {
		return err
	}
	return write(MetadataPackageImportRow{Type: kind, CanonicalJSON: encoded, Checksum: checksum})
}

func ExportPackageImportMetadata(ctx context.Context, q corestore.MetadataQuerier, write corestore.MetadataWrite, schemaVersion int) error {
	records, err := q.QueryContext(ctx, `SELECT package_id,row_id,load_file,row_ordinal,occurrence_id,
		raw_json,raw_sha256,sensitive FROM package_records ORDER BY package_id,row_id`)
	if err != nil {
		return err
	}
	defer func() { _ = records.Close() }()
	for records.Next() {
		var record PackageRecordRow
		if err := records.Scan(&record.PackageID, &record.RowID, &record.LoadFile, &record.RowOrdinal,
			&record.OccurrenceID, &record.RawJSON, &record.RawSHA256, &record.Sensitive); err != nil {
			_ = records.Close()
			return err
		}
		if err := writePackageImportMetadataRow(write, metadataPackageRecordType, record); err != nil {
			_ = records.Close()
			return err
		}
	}
	if err := records.Err(); err != nil {
		_ = records.Close()
		return err
	}
	if err := records.Close(); err != nil {
		return err
	}
	labels, err := q.QueryContext(ctx, `SELECT package_id,provenance,label_set,label,
		occurrence_id,content_version_id,COALESCE(artifact_id,''),COALESCE(page_number,0),page_state,endpoint
		FROM package_labels ORDER BY package_id,provenance,label_set,label,endpoint,occurrence_id,page_number`)
	if err != nil {
		return err
	}
	defer func() { _ = labels.Close() }()
	for labels.Next() {
		var label PackageLabelRow
		if err := labels.Scan(&label.PackageID, &label.Provenance, &label.LabelSet, &label.Label,
			&label.OccurrenceID, &label.ContentVersionID, &label.ArtifactID,
			&label.PageNumber, &label.PageState, &label.Endpoint); err != nil {
			_ = labels.Close()
			return err
		}
		if err := writePackageImportMetadataRow(write, metadataPackageLabelType, label); err != nil {
			_ = labels.Close()
			return err
		}
	}
	if err := labels.Err(); err != nil {
		_ = labels.Close()
		return err
	}
	if err := labels.Close(); err != nil {
		return err
	}
	receipts, err := q.QueryContext(ctx, `SELECT receipt_id,package_id,record_key,occurrence_id,
		COALESCE(content_version_id,''),state,receipt_json,recorded_at
		FROM package_import_receipts ORDER BY receipt_id`)
	if err != nil {
		return err
	}
	defer func() { _ = receipts.Close() }()
	for receipts.Next() {
		var receipt PackageImportReceipt
		if err := receipts.Scan(&receipt.ReceiptID, &receipt.PackageID, &receipt.RecordKey,
			&receipt.OccurrenceID, &receipt.ContentVersionID, &receipt.State, &receipt.ReceiptJSON,
			&receipt.RecordedAt); err != nil {
			_ = receipts.Close()
			return err
		}
		if err := writePackageImportMetadataRow(write, metadataPackageImportReceiptType, receipt); err != nil {
			_ = receipts.Close()
			return err
		}
	}
	if err := receipts.Err(); err != nil {
		_ = receipts.Close()
		return err
	}
	if err := receipts.Close(); err != nil {
		return err
	}
	failureColumn := "''"
	if schemaVersion >= 52 {
		failureColumn = "failure_code"
	}
	jobs, err := q.QueryContext(ctx, `SELECT id,owner,operation_id,request_sha256,preflight_id,package_id,
		job_json,state,created_at,updated_at,`+failureColumn+` FROM package_import_jobs ORDER BY id`)
	if err != nil {
		return err
	}
	defer func() { _ = jobs.Close() }()
	for jobs.Next() {
		var job PackageImportJobRow
		if err := jobs.Scan(&job.ID, &job.Owner, &job.OperationID, &job.RequestSHA256, &job.PreflightID,
			&job.PackageID, &job.JobJSON, &job.State, &job.CreatedAt, &job.UpdatedAt, &job.FailureCode); err != nil {
			_ = jobs.Close()
			return err
		}
		if err := writePackageImportMetadataRow(write, MetadataPackageImportJobType, job); err != nil {
			_ = jobs.Close()
			return err
		}
	}
	if err := jobs.Err(); err != nil {
		_ = jobs.Close()
		return err
	}
	return jobs.Close()
}

// PackageImportMetadataTables registers the package import envelopes, which
// share one row shape.
var PackageImportMetadataTables = []corestore.MetadataRecordCodec{
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataPackageImportRow]{Record: MetadataPackageImportRow{Type: metadataPackageRecordType},
		Table: "package_records", Insert: ImportPackageImportMetadata}),
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataPackageImportRow]{Record: MetadataPackageImportRow{Type: metadataPackageLabelType},
		Table: "package_labels", Insert: ImportPackageImportMetadata}),
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataPackageImportRow]{
		Record: MetadataPackageImportRow{Type: metadataPackageImportReceiptType}, Table: "package_import_receipts",
		Insert: ImportPackageImportMetadata}),
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataPackageImportRow]{
		Record: MetadataPackageImportRow{Type: MetadataPackageImportJobType}, Table: "package_import_jobs",
		Insert: ImportPackageImportMetadata}),
}

func ImportPackageImportMetadata(ctx context.Context, tx *sql.Tx, row MetadataPackageImportRow, postgres bool) error {
	if processingstore.PageChecksum(row.CanonicalJSON) != row.Checksum {
		return querystore.ErrPackageConflict
	}
	switch row.Type {
	case metadataPackageRecordType:
		record, err := canonical.Decode[PackageRecordRow](row.CanonicalJSON)
		if err != nil || validatePackageRecord(record) != nil {
			return fmt.Errorf("%w: package record %s/%s", querystore.ErrPackageConflict, record.PackageID, record.RowID)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO package_records(package_id,row_id,load_file,row_ordinal,
			occurrence_id,raw_json,raw_sha256,sensitive) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, record.PackageID,
			record.RowID, corestore.StoredString(postgres, record.LoadFile), record.RowOrdinal, corestore.StoredString(postgres, record.OccurrenceID), record.RawJSON,
			record.RawSHA256, corestore.BoolInt(record.Sensitive))
		return err
	case metadataPackageLabelType:
		label, err := canonical.Decode[PackageLabelRow](row.CanonicalJSON)
		if err != nil || validatePackageLabel(label) != nil {
			return fmt.Errorf("%w: package label %s/%s", querystore.ErrPackageConflict, label.PackageID, label.Label)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO package_labels(package_id,provenance,label_set,label,
			occurrence_id,content_version_id,artifact_id,page_number,page_state,endpoint)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, label.PackageID, label.Provenance, corestore.StoredString(postgres, label.LabelSet), corestore.StoredString(postgres, label.Label),
			corestore.StoredString(postgres, label.OccurrenceID), label.ContentVersionID, corestore.StoredNullableString(postgres, label.ArtifactID),
			label.PageNumber, label.PageState, label.Endpoint)
		return err
	case metadataPackageImportReceiptType:
		receipt, err := canonical.Decode[PackageImportReceipt](row.CanonicalJSON)
		if err != nil || validatePackageImportReceipt(receipt) != nil || receipt.RecordedAt == "" {
			return fmt.Errorf("%w: package import receipt %s", querystore.ErrPackageConflict, receipt.ReceiptID)
		}
		err = insertPackageImportReceiptTx(ctx, tx, receipt, postgres)
		return err
	case MetadataPackageImportJobType:
		job, err := canonical.Decode[PackageImportJobRow](row.CanonicalJSON)
		if err != nil || validatePackageImportJobRequest(job.PackageImportJobRequest) != nil ||
			!slices.Contains(packageImportJobStates, job.State) || !validPackageImportFailureCode(job.State, job.FailureCode) || job.CreatedAt == "" || job.UpdatedAt == "" {
			return fmt.Errorf("%w: package import job %s", querystore.ErrPackageConflict, job.ID)
		}
		// A restored worker has no lease. Interrupted work resumes from its
		// committed receipts once a worker claims the queued job again.
		if job.State == PackageJobRunning {
			job.State = PackageJobQueued
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO package_import_jobs(id,owner,operation_id,request_sha256,
			preflight_id,package_id,state,epoch,token,job_json,created_at,updated_at,failure_code)
			VALUES($1,$2,$3,$4,$5,$6,$7,0,'',$8,$9,$10,$11)`, job.ID, corestore.StoredString(postgres, job.Owner), job.OperationID, job.RequestSHA256,
			job.PreflightID, job.PackageID, job.State, job.JobJSON, job.CreatedAt, job.UpdatedAt, job.FailureCode)
		return err
	default:
		return errors.New("unknown package import authority record")
	}
}

func ValidatePackageImportMetadataState(ctx context.Context, q corestore.MetadataQuerier, schemaVersion int) error {
	if err := ExportPackageImportMetadata(ctx, q, func(any) error { return nil }, schemaVersion); err != nil {
		return err
	}
	var invalid bool
	queries := []string{
		`SELECT EXISTS(SELECT 1 FROM package_records r JOIN packages p ON p.package_id=r.package_id
			WHERE p.direction<>'received' OR p.state='purged')`,
		`SELECT EXISTS(SELECT 1 FROM package_labels l LEFT JOIN package_records r
			ON r.package_id=l.package_id AND r.occurrence_id=l.occurrence_id
			WHERE l.provenance='received' AND r.row_id IS NULL)`,
		`SELECT EXISTS(SELECT 1 FROM package_import_receipts r LEFT JOIN package_records p
			ON p.package_id=r.package_id AND p.row_id=r.record_key
			WHERE r.state='committed' AND (p.row_id IS NULL OR p.occurrence_id<>r.occurrence_id))`,
		`SELECT EXISTS(SELECT 1 FROM package_import_receipts r JOIN packages p ON p.package_id=r.package_id
			WHERE r.state='committed' AND NOT EXISTS (
				SELECT 1 FROM provenance_version_bindings b JOIN provenance v ON v.identity=b.provenance_identity
				WHERE b.content_version_id=r.content_version_id AND v.ingest_id=p.ingest_id))`,
		`SELECT EXISTS(SELECT 1 FROM package_labels l JOIN package_import_receipts r
			ON r.package_id=l.package_id AND r.occurrence_id=l.occurrence_id
			WHERE l.provenance='received' AND r.state='committed' AND l.content_version_id<>r.content_version_id)`,
		`SELECT EXISTS(SELECT 1 FROM package_import_jobs j JOIN packages p ON p.package_id=j.package_id
			WHERE j.state IN ('queued','running') AND p.state<>'importing')`,
	}
	for _, query := range queries {
		if err := q.QueryRowContext(ctx, query).Scan(&invalid); err != nil {
			return err
		}
		if invalid {
			return querystore.ErrPackageConflict
		}
	}
	return nil
}
