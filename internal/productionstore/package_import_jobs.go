package productionstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// PackageIngestRun recovers the original source collection identity admitted
// with a received package. A worker must never allocate a fresh ingest run on
// lease reclaim.
func (s *Productions) PackageIngestRun(ctx context.Context, packageID string) (photostore.IngestRun, error) {
	var record vaultrecord.MetadataIngest
	record.Type = vaultrecord.MetadataIngestType
	err := s.DB.QueryRowContext(ctx, `SELECT i.id,i.started_at,i.source_kind,i.source_desc
		FROM packages p JOIN ingests i ON i.id=p.ingest_id
		WHERE p.package_id=$1 AND p.direction='received'`, packageID).Scan(
		&record.ID, &record.StartedAt, &record.SourceKind, &record.SourceDesc)
	if errors.Is(err, sql.ErrNoRows) {
		return photostore.IngestRun{}, corestore.ErrNotFound
	}
	if err != nil {
		return photostore.IngestRun{}, fmt.Errorf("reading package ingest run: %w", err)
	}
	if record.SourceKind != "package:loadfile" {
		return photostore.IngestRun{}, querystore.ErrPackageConflict
	}
	if err := photostore.ValidateIngestRecord(record); err != nil {
		return photostore.IngestRun{}, fmt.Errorf("invalid package ingest run: %w", err)
	}
	return photostore.IngestRun{Record: record}, nil
}

type PackageImportJobRequest struct {
	ID            string `json:"id"`
	Owner         string `json:"owner"`
	OperationID   string `json:"operation_id"`
	RequestSHA256 string `json:"request_sha256"`
	PreflightID   string `json:"preflight_id"`
	PackageID     string `json:"package_id"`
	JobJSON       []byte `json:"job_json" format:"byte"`
}

type PackageImportJob struct {
	PackageImportJobRequest

	State          string `json:"state"`
	FailureCode    string `json:"-"`
	Epoch          int64  `json:"epoch"`
	Token          string `json:"-"`
	ClaimOwner     string `json:"-"`
	LeaseExpiresAt string `json:"lease_expires_at"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

const (
	PackageJobQueued  = "queued"
	PackageJobRunning = "running"

	PackageImportSourceChanged = "source_changed"
	PackageImportStorageFull   = "storage_full"
	PackageImportAttemptFailed = "attempt_failed"
)

func validPackageImportFailureCode(state, code string) bool {
	return code == "" ||
		state == packageStateFailed && code == PackageImportSourceChanged ||
		state == PackageJobQueued && (code == PackageImportStorageFull || code == PackageImportAttemptFailed)
}

func validatePackageImportJobRequest(request PackageImportJobRequest) error {
	if corestore.ValidateUUIDv4(request.ID) != nil || corestore.ValidateUUIDv4(request.OperationID) != nil ||
		corestore.ValidateUUIDv4(request.PreflightID) != nil || corestore.ValidateUUIDv4(request.PackageID) != nil ||
		request.Owner == "" || len(request.Owner) > 256 || !canonical.IsSHA256Hex(request.RequestSHA256) ||
		len(request.JobJSON) < 2 || len(request.JobJSON) > 128<<10 {
		return querystore.ErrPackageConflict
	}
	if _, err := canonical.Decode[map[string]any](request.JobJSON); err != nil {
		return querystore.ErrPackageConflict
	}
	return nil
}

func loadPackageImportJobTx(ctx context.Context, q corestore.MetadataQuerier, id string) (PackageImportJob, error) {
	var job PackageImportJob
	err := q.QueryRowContext(ctx, `SELECT id,owner,operation_id,request_sha256,preflight_id,package_id,
		job_json,state,failure_code,epoch,token,COALESCE(claim_owner,''),COALESCE(lease_expires_at,''),created_at,updated_at
		FROM package_import_jobs WHERE id=$1`, id).Scan(&job.ID, &job.Owner, &job.OperationID,
		&job.RequestSHA256, &job.PreflightID, &job.PackageID, &job.JobJSON, &job.State, &job.FailureCode,
		&job.Epoch, &job.Token, &job.ClaimOwner, &job.LeaseExpiresAt, &job.CreatedAt, &job.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PackageImportJob{}, corestore.ErrNotFound
	}
	if err == nil && !validPackageImportFailureCode(job.State, job.FailureCode) {
		return PackageImportJob{}, querystore.ErrPackageConflict
	}
	return job, err
}

func packageImportJobByOperationTx(ctx context.Context, q corestore.MetadataQuerier, owner, operationID string, postgres bool) (PackageImportJob, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT id FROM package_import_jobs WHERE owner=$1 AND operation_id=$2`, corestore.StoredString(postgres, owner), operationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return PackageImportJob{}, corestore.ErrNotFound
	}
	if err != nil {
		return PackageImportJob{}, err
	}
	return loadPackageImportJobTx(ctx, q, id)
}

// AdmitPackageImport publishes a received package, its source collection and
// queued job in one logical transaction. A retry identified by owner and
// operation returns the original job without creating another collection.
func (s *Productions) AdmitPackageImport(ctx context.Context, run photostore.IngestRun, pkg PackageRequest,
	request PackageImportJobRequest,
) (PackageImportJob, error) {
	if err := validatePackageImportJobRequest(request); err != nil {
		return PackageImportJob{}, err
	}
	if err := validatePackageRequest(pkg); err != nil {
		return PackageImportJob{}, err
	}
	if run.Record.SourceKind != "package:loadfile" || pkg.Direction != PackageDirectionReceived ||
		pkg.State != "importing" || pkg.SnapshotID != "" || pkg.IngestID != run.ID() ||
		request.PackageID != pkg.PackageID {
		return PackageImportJob{}, querystore.ErrPackageConflict
	}
	var result PackageImportJob
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		stored, err := packageImportJobByOperationTx(ctx, tx, request.Owner, request.OperationID, s.PostgresSchema != "")
		// A racing retry arrives with a freshly allocated package ID, so the
		// package identity is deliberately not part of the replay comparison.
		replayed, found, err := corestore.ReplayReceipt(stored, err, stored.PreflightID == request.PreflightID &&
			stored.RequestSHA256 == request.RequestSHA256 && bytes.Equal(stored.JobJSON, request.JobJSON), querystore.ErrPackageConflict)
		if err != nil || found {
			result = replayed
			return err
		}
		var sourceKind, sourceLocator, profile, profileJSON, mapping, mappingJSON, manifest, manifestBlob string
		var blocking bool
		err = tx.QueryRowContext(ctx, `SELECT source_kind,source_locator,profile_sha256,profile_json,
			mapping_sha256,mapping_json,manifest_sha256,
			manifest_blob_sha256,blocking FROM package_preflights
			WHERE preflight_id=$1 AND owner=$2 AND expires_at>$3`,
			request.PreflightID, corestore.StoredString(s.PostgresSchema != "", request.Owner), corestore.NowRFC3339()).Scan(&sourceKind, &sourceLocator,
			&profile, &profileJSON, &mapping, &mappingJSON, &manifest, &manifestBlob, &blocking)
		if errors.Is(err, sql.ErrNoRows) {
			return querystore.ErrPackageConflict
		}
		if err != nil {
			return err
		}
		jobBinding, err := canonical.Decode[map[string]any](request.JobJSON)
		if err != nil || sourceLocator == "" || jobBinding["source_kind"] != sourceKind ||
			jobBinding["source_locator"] != sourceLocator ||
			blocking || profile != pkg.ProfileSHA256 || profileJSON != pkg.ProfileJSON ||
			mapping != pkg.MappingSHA256 || mappingJSON != pkg.MappingJSON ||
			manifest != pkg.ManifestSHA256 || manifestBlob != pkg.ManifestBlobSHA256 {
			return querystore.ErrPackageConflict
		}
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM blobs WHERE hash=$1)`,
			pkg.ManifestBlobSHA256).Scan(&present); err != nil {
			return err
		}
		if !present {
			return querystore.ErrPackageConflict
		}
		var occupied bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM packages WHERE package_id=$1
			UNION ALL SELECT 1 FROM package_import_jobs WHERE package_id=$2 OR id=$3)`,
			pkg.PackageID, pkg.PackageID, request.ID).Scan(&occupied); err != nil {
			return err
		}
		if occupied {
			return querystore.ErrPackageConflict
		}
		if _, err := s.EnsureIngestRunTx(ctx, tx, run); err != nil {
			return err
		}
		now := corestore.NowRFC3339()
		_, err = tx.ExecContext(ctx, `INSERT INTO packages(
			package_id,snapshot_id,direction,package_name,party_label,profile_sha256,profile_json,
			mapping_sha256,mapping_json,manifest_sha256,manifest_blob_sha256,
			predecessor_package_id,relation,ingest_id,export_plan_id,state,produced_on,created_at
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`, pkg.PackageID, nil, pkg.Direction,
			pkg.PackageName, corestore.StoredString(s.PostgresSchema != "", pkg.PartyLabel), pkg.ProfileSHA256, pkg.ProfileJSON,
			pkg.MappingSHA256, pkg.MappingJSON, pkg.ManifestSHA256, pkg.ManifestBlobSHA256,
			photostore.NullableString(pkg.PredecessorPackageID), corestore.StoredString(s.PostgresSchema != "", pkg.Relation), pkg.IngestID, nil,
			pkg.State, corestore.StoredNullableString(s.PostgresSchema != "", pkg.ProducedOn), now)
		if err != nil {
			return err
		}
		for _, volume := range pkg.Volumes {
			_, err = tx.ExecContext(ctx, `INSERT INTO package_volumes(
				package_id,ordinal,volume_name,declared_root,mapped_root,resolved_root_sha256
			) VALUES($1,$2,$3,$4,$5,$6)`, pkg.PackageID, volume.Ordinal, corestore.StoredString(s.PostgresSchema != "", volume.VolumeName),
				corestore.StoredString(s.PostgresSchema != "", volume.DeclaredRoot), corestore.StoredString(s.PostgresSchema != "", volume.MappedRoot), volume.ResolvedRootSHA256)
			if err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO package_import_jobs(
			id,owner,operation_id,request_sha256,preflight_id,package_id,
			state,epoch,token,job_json,created_at,updated_at
		) VALUES($1,$2,$3,$4,$5,$6,'queued',0,'',$7,$8,$9)`, request.ID, corestore.StoredString(s.PostgresSchema != "", request.Owner), request.OperationID,
			request.RequestSHA256, request.PreflightID, pkg.PackageID, request.JobJSON, now, now)
		if err != nil {
			return err
		}
		result, err = loadPackageImportJobTx(ctx, tx, request.ID)
		return err
	})
	return result, err
}

type unsavedImportFailure struct {
	epoch int64
	code  string
}

// RememberPackageImportFailure keeps status useful when the vault cannot
// commit even the update that claims or releases an attempt.
func (s *Productions) RememberPackageImportFailure(job PackageImportJob, code string) {
	if code != "" && validPackageImportFailureCode(PackageJobQueued, code) {
		s.unsavedImportFailures.Store(job.ID, unsavedImportFailure{job.Epoch, code})
	}
}

func (s *Productions) PackageImportJob(ctx context.Context, owner, operationID string) (PackageImportJob, error) {
	if owner == "" || corestore.ValidateUUIDv4(operationID) != nil {
		return PackageImportJob{}, querystore.ErrPackageConflict
	}
	job, err := packageImportJobByOperationTx(ctx, s.DB, owner, operationID, s.PostgresSchema != "")
	if err != nil || job.FailureCode != "" || job.State != PackageJobRunning && job.State != PackageJobQueued {
		return job, err
	}
	if value, ok := s.unsavedImportFailures.Load(job.ID); ok {
		failure := value.(unsavedImportFailure)
		if failure.epoch == job.Epoch {
			job.FailureCode = failure.code
		}
	}
	return job, nil
}

// PackageImportProgress reports import receipts without exposing private source
// paths or the worker lease. Gaps are bounded for status responses.
type PackageImportProgress struct {
	Committed int
	GapCount  int
	Gaps      []string
}

func (s *Productions) PackageImportProgress(ctx context.Context, packageID string) (_ PackageImportProgress, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	if corestore.ValidateUUIDv4(packageID) != nil {
		return PackageImportProgress{}, querystore.ErrPackageConflict
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return PackageImportProgress{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Receipt bytes stay unchanged. Keep the canonical gaps-array recognition
	// used by SQLite, and isolate JSON expansion and byte decoding here.
	hasGaps := `instr(CAST(r.receipt_json AS TEXT),'"gaps":[')>0 AND instr(CAST(r.receipt_json AS TEXT),'"gaps":[]')=0`
	gapCount := `json_array_length(CAST(r.receipt_json AS TEXT),'$.gaps')`
	gapRows := `json_each(CAST(r.receipt_json AS TEXT),'$.gaps') j`
	gapValue, recordGap := "CAST(j.value AS TEXT)", "r.record_key"
	if s.PostgresSchema != "" {
		hasGaps = "(r.query_json::jsonb ->> 'has_gaps')::boolean"
		gapArray := `r.query_json::jsonb -> 'gaps'`
		gapCount = "jsonb_array_length(" + gapArray + ")"
		gapRows = "jsonb_array_elements_text(" + gapArray + ") WITH ORDINALITY AS j(value,key)"
		gapValue = "decode(j.value,'base64')"
		recordGap = "convert_to(r.record_key,'UTF8')"
	}
	progress := PackageImportProgress{Gaps: []string{}}
	err = tx.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN r.state='committed' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN `+hasGaps+` THEN `+gapCount+`
			WHEN r.state IN ('rejected','skipped') THEN 1 ELSE 0 END),0)
		FROM package_import_receipts r WHERE r.package_id=$1`, packageID).Scan(&progress.Committed, &progress.GapCount)
	if err != nil {
		return PackageImportProgress{}, fmt.Errorf("reading package import progress: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `WITH package_gaps(record_key,gap_ordinal,gap) AS (
		SELECT r.record_key,CAST(j.key AS INTEGER),`+gapValue+`
		FROM package_import_receipts r JOIN `+gapRows+` ON TRUE
		WHERE r.package_id=$1 AND `+hasGaps+`
		UNION ALL
		SELECT r.record_key,0,`+recordGap+` FROM package_import_receipts r
		WHERE r.package_id=$1 AND r.state IN ('rejected','skipped') AND NOT (`+hasGaps+`)
	)
	SELECT gap FROM package_gaps ORDER BY record_key,gap_ordinal LIMIT 100`, packageID)
	if err != nil {
		return PackageImportProgress{}, fmt.Errorf("reading package import gaps: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var gap string
		if err := rows.Scan(&gap); err != nil {
			return PackageImportProgress{}, err
		}
		progress.Gaps = append(progress.Gaps, gap)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return PackageImportProgress{}, err
	}
	return progress, tx.Commit()
}

// ClaimPackageImportJob claims queued jobs, jobs with expired leases, and the worker's own running jobs.
// If claiming the selected job fails, it returns that job as it was with the error.
func (s *Productions) ClaimPackageImportJob(ctx context.Context, worker string, lease time.Duration) (PackageImportJob, error) {
	if worker == "" || len(worker) > 256 || lease < time.Second || lease > time.Hour {
		return PackageImportJob{}, querystore.ErrPackageConflict
	}
	var selected, result PackageImportJob
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		now := corestore.NowRFC3339()
		var id string
		err := tx.QueryRowContext(ctx, `SELECT id FROM package_import_jobs
			WHERE state='queued' OR state='running' AND (lease_expires_at<=$1 OR claim_owner=$2)
			ORDER BY id LIMIT 1`, now, corestore.StoredString(s.PostgresSchema != "", worker)).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return corestore.ErrNotFound
		}
		if err != nil {
			return err
		}
		selected, err = loadPackageImportJobTx(ctx, tx, id)
		if err != nil {
			return err
		}
		token, err := corestore.NewUUIDv4()
		if err != nil {
			return err
		}
		until := corestore.Now().UTC().Add(lease).Format(corestore.TimestampLayout)
		update, err := tx.ExecContext(ctx, `UPDATE package_import_jobs SET state='running',failure_code='',
			claim_owner=$1,lease_expires_at=$2,epoch=epoch+1,token=$3,updated_at=$4
			WHERE id=$5 AND state=$6 AND epoch=$7`, corestore.StoredString(s.PostgresSchema != "", worker), until, token, now, id, selected.State, selected.Epoch)
		if err != nil {
			return err
		}
		changed, err := update.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return querystore.ErrPackageConflict
		}
		result, err = loadPackageImportJobTx(ctx, tx, id)
		return err
	})
	if err != nil {
		return selected, err
	}
	return result, nil
}

func packageImportLeaseHeld(ctx context.Context, tx *sql.Tx, id string, epoch int64, token string) (PackageImportJob, error) {
	job, err := loadPackageImportJobTx(ctx, tx, id)
	if err != nil {
		return PackageImportJob{}, err
	}
	if job.State != PackageJobRunning || job.Epoch != epoch || job.Token == "" || job.Token != token ||
		job.LeaseExpiresAt <= corestore.NowRFC3339() {
		return PackageImportJob{}, querystore.ErrPackageConflict
	}
	return job, nil
}

func (s *Productions) RenewPackageImportJob(ctx context.Context, id string, epoch int64, token string, lease time.Duration) (PackageImportJob, error) {
	if corestore.ValidateUUIDv4(id) != nil || lease < time.Second || lease > time.Hour {
		return PackageImportJob{}, querystore.ErrPackageConflict
	}
	var result PackageImportJob
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := packageImportLeaseHeld(ctx, tx, id, epoch, token); err != nil {
			return err
		}
		until := corestore.Now().UTC().Add(lease).Format(corestore.TimestampLayout)
		_, err := tx.ExecContext(ctx, `UPDATE package_import_jobs SET lease_expires_at=$1,updated_at=$2 WHERE id=$3`, until, corestore.NowRFC3339(), id)
		if err != nil {
			return err
		}
		result, err = loadPackageImportJobTx(ctx, tx, id)
		return err
	})
	return result, err
}

// ReleasePackageImportJob makes a failed attempt immediately claimable. The
// epoch change fences the abandoned worker even if its old token was retained.
func (s *Productions) ReleasePackageImportJob(ctx context.Context, id string, epoch int64, token, failureCode string) (PackageImportJob, error) {
	if corestore.ValidateUUIDv4(id) != nil {
		return PackageImportJob{}, querystore.ErrPackageConflict
	}
	var result PackageImportJob
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := packageImportLeaseHeld(ctx, tx, id, epoch, token); err != nil {
			return err
		}
		update, err := tx.ExecContext(ctx, `UPDATE package_import_jobs SET state='queued',epoch=epoch+1,
			claim_owner=NULL,lease_expires_at=NULL,token='',updated_at=$1,failure_code=$2
			WHERE id=$3 AND state='running' AND epoch=$4 AND token=$5`, corestore.NowRFC3339(), failureCode, id, epoch, token)
		if err != nil {
			return err
		}
		changed, err := update.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return querystore.ErrPackageConflict
		}
		result, err = loadPackageImportJobTx(ctx, tx, id)
		return err
	})
	return result, err
}

// FinishPackageImportJob seals the member stream and publishes the package state
// in one transaction under the live lease.
// Terminal failure discards staged files that no committed receipt retains.
func (s *Productions) FinishPackageImportJob(ctx context.Context, id string, epoch int64, token, state, failureCode, snapshotID string, memberStream io.Reader) (PackageImportJob, error) {
	if corestore.ValidateUUIDv4(id) != nil || state != packageStateComplete && state != packageStatePartial && state != packageStateFailed ||
		!validPackageImportFailureCode(state, failureCode) ||
		(state == packageStateComplete || state == packageStatePartial) && (corestore.ValidateUUIDv4(snapshotID) != nil || memberStream == nil) ||
		state == packageStateFailed && (snapshotID != "" || memberStream != nil) {
		return PackageImportJob{}, querystore.ErrPackageConflict
	}
	var result PackageImportJob
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		job, err := packageImportLeaseHeld(ctx, tx, id, epoch, token)
		if err != nil {
			return err
		}
		pkg, err := loadPackageTx(ctx, tx, job.PackageID)
		if err != nil {
			return err
		}
		if pkg.Direction != PackageDirectionReceived || pkg.State != "importing" || pkg.SnapshotID != "" && pkg.SnapshotID != snapshotID {
			return querystore.ErrPackageConflict
		}
		if snapshotID != "" {
			snapshot, err := s.sealCollectionSnapshotStreamTx(ctx, tx,
				SnapshotSealHeader{SnapshotID: snapshotID, SourceCollectionIDs: []string{pkg.IngestID}}, memberStream)
			if err != nil {
				return err
			}
			if !slices.Contains(snapshot.SourceCollectionIDs, pkg.IngestID) {
				return querystore.ErrPackageConflict
			}
			var members, receipts, matched int
			err = tx.QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM collection_snapshot_members WHERE snapshot_id=$1),
				(SELECT COUNT(*) FROM package_import_receipts r WHERE r.package_id=$2 AND r.state='committed'),
				(SELECT COUNT(*) FROM collection_snapshot_members m
					JOIN package_import_receipts r ON r.package_id=$3 AND r.occurrence_id=m.occurrence_id
						AND r.content_version_id=m.content_version_id
					WHERE m.snapshot_id=$4)`, snapshotID, pkg.PackageID, pkg.PackageID, snapshotID).Scan(&members, &receipts, &matched)
			if err != nil {
				return err
			}
			if members == 0 || members != receipts || matched != members {
				return querystore.ErrPackageConflict
			}
		}
		if state == packageStateFailed {
			if err := s.discardUnreceiptedPackageFilesTx(ctx, tx, pkg); err != nil {
				return err
			}
		}
		now := corestore.NowRFC3339()
		_, err = tx.ExecContext(ctx, `UPDATE packages SET state=$1,snapshot_id=COALESCE(snapshot_id,$2),completed_at=$3
			WHERE package_id=$4 AND state='importing'`, state, photostore.NullableString(snapshotID), now, pkg.PackageID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE package_import_jobs SET state=$1,epoch=epoch+1,
			claim_owner=NULL,lease_expires_at=NULL,token='',updated_at=$2,failure_code=$3 WHERE id=$4`, state, now, failureCode, id)
		if err != nil {
			return err
		}
		result, err = loadPackageImportJobTx(ctx, tx, id)
		return err
	})
	return result, err
}

func (s *Productions) CancelPackageImportJob(ctx context.Context, owner, operationID string) (PackageImportJob, error) {
	if owner == "" || corestore.ValidateUUIDv4(operationID) != nil {
		return PackageImportJob{}, querystore.ErrPackageConflict
	}
	var result PackageImportJob
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = packageImportJobByOperationTx(ctx, tx, owner, operationID, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if result.State == "cancelled" {
			return nil
		}
		if result.State != PackageJobQueued && result.State != PackageJobRunning {
			return querystore.ErrPackageConflict
		}
		pkg, err := loadPackageTx(ctx, tx, result.PackageID)
		if err != nil {
			return err
		}
		if pkg.State != "importing" {
			return querystore.ErrPackageConflict
		}
		if err := s.discardUnreceiptedPackageFilesTx(ctx, tx, pkg); err != nil {
			return err
		}
		now := corestore.NowRFC3339()
		_, err = tx.ExecContext(ctx, `UPDATE packages SET state='cancelled',completed_at=$1 WHERE package_id=$2`, now, pkg.PackageID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE package_import_jobs SET state='cancelled',failure_code='',epoch=epoch+1,
			claim_owner=NULL,lease_expires_at=NULL,token='',updated_at=$1 WHERE id=$2`, now, result.ID)
		if err != nil {
			return err
		}
		result, err = loadPackageImportJobTx(ctx, tx, result.ID)
		return err
	})
	return result, err
}

// RevokePackageImportOwner cancels every queued or running import admitted by
// one owner. A revoked browser session must not keep importing its files.
func (s *Productions) RevokePackageImportOwner(ctx context.Context, owner string) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT operation_id FROM package_import_jobs
		WHERE owner=$1 AND state IN ('queued','running')`, corestore.StoredString(s.PostgresSchema != "", owner))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var operations []string
	for rows.Next() {
		var operationID string
		if err = rows.Scan(&operationID); err != nil {
			return err
		}
		operations = append(operations, operationID)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, operationID := range operations {
		if _, err = s.CancelPackageImportJob(ctx, owner, operationID); err != nil && !errors.Is(err, querystore.ErrPackageConflict) {
			return err
		}
	}
	return nil
}
