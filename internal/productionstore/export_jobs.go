package productionstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"uuid"
)

// ErrExportJobCapacity means no retained export job slot is available.
var ErrExportJobCapacity = errors.New("no retained export job slot is available")

// ErrExportJobsFull distinguishes vault capacity from the per-owner limit.
var ErrExportJobsFull = fmt.Errorf("%w", ErrExportJobCapacity)

type ExportClaim struct {
	Job   bundle.Job
	Owner string
	Epoch int64
	Token string
}

func (s *Productions) ExportPlanForClaim(ctx context.Context, claim ExportClaim) (bundle.Plan, error) {
	if err := s.CheckExportClaim(ctx, claim); err != nil {
		return bundle.Plan{}, err
	}
	plan, err := LoadExportPlan(ctx, s.DB, claim.Job.PlanID)
	if err != nil {
		return bundle.Plan{}, err
	}
	return ArchivePlan(plan), nil
}

func loadExportJob(ctx context.Context, q corestore.MetadataQuerier, id string) (bundle.Job, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT canonical_json FROM export_jobs WHERE id=$1`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return bundle.Job{}, corestore.ErrNotFound
	}
	if err != nil {
		return bundle.Job{}, err
	}
	if len(raw) > bundle.MaxMemberBytes {
		return bundle.Job{}, bundle.ErrLimit
	}
	var job bundle.Job
	err = json.Unmarshal(raw, &job, json.RejectUnknownMembers(true))
	return job, err
}
func putExportJob(ctx context.Context, tx *sql.Tx, j bundle.Job) error {
	raw, err := canonical.Marshal(j)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE export_jobs SET canonical_json=$1,state=$2,expires_at=$3 WHERE id=$4`, raw, j.State, j.ExpiresAt, j.ID)
	return err
}

func (s *Productions) ExportJob(ctx context.Context, owner, id string) (bundle.Job, error) {
	var actual string
	err := s.DB.QueryRowContext(ctx, `SELECT owner FROM export_jobs WHERE id=$1`, id).Scan(&actual)
	if errors.Is(err, sql.ErrNoRows) || err == nil && actual != owner {
		return bundle.Job{}, corestore.ErrNotFound
	}
	if err != nil {
		return bundle.Job{}, err
	}
	j, err := loadExportJob(ctx, s.DB, id)
	if err == nil && exportExpired(j.ExpiresAt) {
		err = bundle.ErrExpired
	}
	return j, err
}

// ExportJobs lists the jobs that take up the owner's slots, oldest first. An
// expired job stays listed until cleanup removes it.
func (s *Productions) ExportJobs(ctx context.Context, owner string) ([]bundle.Job, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT canonical_json FROM export_jobs WHERE owner=$1`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	jobs := []bundle.Job{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if len(raw) > bundle.MaxMemberBytes {
			return nil, bundle.ErrLimit
		}
		var job bundle.Job
		if err := json.Unmarshal(raw, &job, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	slices.SortFunc(jobs, func(a, b bundle.Job) int {
		return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return jobs, rows.Err()
}

func (s *Productions) QueueExportJob(ctx context.Context, owner string, r bundle.JobRequest) (bundle.Job, error) {
	if owner == "" || corestore.ValidateUUIDv4(r.OperationID) != nil || corestore.ValidateUUIDv4(r.PlanID) != nil || !canonical.IsSHA256Hex(r.Fingerprint) {
		return bundle.Job{}, bundle.ErrConflict
	}
	raw, err := canonical.Marshal(r)
	if err != nil {
		return bundle.Job{}, err
	}
	digest := processingstore.PageChecksum(raw)
	var job bundle.Job
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var previous, actual string
		e := tx.QueryRowContext(ctx, `SELECT request_sha256,owner FROM export_jobs WHERE id=$1`, r.OperationID).Scan(&previous, &actual)
		if e == nil && actual != owner {
			return corestore.ErrNotFound
		}
		_, found, e := corestore.ReplayReceipt(previous, e, previous == digest, bundle.ErrConflict)
		if e != nil {
			return e
		}
		if found {
			job, e = loadExportJob(ctx, tx, r.OperationID)
			if e == nil && exportExpired(job.ExpiresAt) {
				e = bundle.ErrExpired
			}
			return e
		}
		if e = tx.QueryRowContext(ctx, `SELECT owner FROM export_plans WHERE id=$1`, r.PlanID).Scan(&actual); e != nil {
			return corestore.ErrNotFound
		}
		if actual != owner {
			return corestore.ErrNotFound
		}
		plan, e := LoadExportPlan(ctx, tx, r.PlanID)
		if e != nil {
			return e
		}
		if exportExpired(plan.ExpiresAt) {
			return bundle.ErrExpired
		}
		if plan.Fingerprint != r.Fingerprint {
			return bundle.ErrConflict
		}
		var total, owned int
		if e = tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(CASE WHEN owner=$1 THEN 1 ELSE 0 END),0) FROM export_jobs`, owner).Scan(&total, &owned); e != nil {
			return e
		}
		if owned >= 2 {
			return ErrExportJobCapacity
		}
		if total >= 8 {
			return ErrExportJobsFull
		}
		job = bundle.Job{ID: r.OperationID, PlanID: r.PlanID, Fingerprint: r.Fingerprint, State: "queued", Sequence: 1, CreatedAt: corestore.CatalogTimestamp(), Deadline: exportDeadline(2 * time.Hour)}
		job.ExpiresAt = job.Deadline
		raw, e := canonical.Marshal(job)
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO export_jobs(id,owner,plan_id,request_sha256,canonical_json,state,epoch,token,archive_name,expires_at) VALUES($1,$2,$3,$4,$5,'queued',0,'','',$6)`, job.ID, owner, r.PlanID, digest, raw, job.ExpiresAt)
		if e != nil {
			return e
		}
		return s.extendExportRetention(ctx, tx, plan.ID, job.ExpiresAt)
	})
	return job, err
}

func (s *Productions) extendExportRetention(ctx context.Context, tx *sql.Tx, planID, until string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE export_plans SET expires_at=`+(corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}).Maximum()+`(expires_at,$1) WHERE id=$2`, until, planID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE export_sources SET expires_at=`+(corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}).Maximum()+`(expires_at,$1) WHERE id=(SELECT source_id FROM export_plans WHERE id=$2)`, until, planID)
	return err
}

func (s *Productions) ClaimExportJob(ctx context.Context) (ExportClaim, error) {
	var claim ExportClaim
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var id string
		created := `json_extract(canonical_json,'$.created_at')`
		if s.PostgresSchema != "" {
			created = (corestore.MetadataJSONDialect{Postgres: true}).Text("convert_from(canonical_json,'UTF8')", "created_at")
		}
		err := tx.QueryRowContext(ctx, `SELECT id,owner FROM export_jobs WHERE state='queued' ORDER BY `+created+`,id LIMIT 1`).Scan(&id, &claim.Owner)
		if errors.Is(err, sql.ErrNoRows) {
			return corestore.ErrNotFound
		}
		if err != nil {
			return err
		}
		claim.Job, err = loadExportJob(ctx, tx, id)
		if err != nil {
			return err
		}
		if exportExpired(claim.Job.Deadline) {
			claim.Job.State = photostore.ExportFailedState
			claim.Job.Failure = "deadline"
			claim.Job.Sequence++
			return putExportJob(ctx, tx, claim.Job)
		}
		claim.Token = uuid.New().String()
		err = tx.QueryRowContext(ctx, `UPDATE export_jobs SET epoch=epoch+1,token=$1 WHERE id=$2 RETURNING epoch`, claim.Token, id).Scan(&claim.Epoch)
		if err != nil {
			return err
		}
		claim.Job.State = "running"
		claim.Job.Attempt = claim.Epoch
		claim.Job.Sequence++
		return putExportJob(ctx, tx, claim.Job)
	})
	if err == nil && claim.Token == "" {
		err = corestore.ErrNotFound
	}
	return claim, err
}

func checkExportClaim(ctx context.Context, q corestore.MetadataQuerier, c ExportClaim) error {
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM export_jobs WHERE id=$1 AND state='running' AND epoch=$2 AND token=$3 AND expires_at>$4)`, c.Job.ID, c.Epoch, c.Token, corestore.NowRFC3339()).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid || c.Token == "" {
		return bundle.ErrFenced
	}
	return nil
}
func (s *Productions) CheckExportClaim(ctx context.Context, c ExportClaim) error {
	return checkExportClaim(ctx, s.DB, c)
}

func (s *Productions) AdvanceExportJob(ctx context.Context, c ExportClaim, roles int, bytes int64) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := checkExportClaim(ctx, tx, c); err != nil {
			return err
		}
		j, err := loadExportJob(ctx, tx, c.Job.ID)
		if err != nil {
			return err
		}
		if roles < j.CompletedRoles || bytes < j.CompletedBytes || roles > bundle.MaxRoles || bytes > bundle.MaxRoleBytes {
			return bundle.ErrConflict
		}
		j.CompletedRoles = roles
		j.CompletedBytes = bytes
		j.Sequence++
		return putExportJob(ctx, tx, j)
	})
}

func (s *Productions) FinishExportJob(ctx context.Context, c ExportClaim, receipt *bundle.Receipt, archiveName, failure string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := checkExportClaim(ctx, tx, c); err != nil {
			return err
		}
		j, err := loadExportJob(ctx, tx, c.Job.ID)
		if err != nil {
			return err
		}
		j.Sequence++
		if receipt == nil {
			j.State = photostore.ExportFailedState
			j.Failure = failure
			j.ExpiresAt = exportDeadline(10 * time.Minute)
		} else {
			if receipt.Format != bundle.Format || receipt.PlanFingerprint != j.Fingerprint || !canonical.IsSHA256Hex(receipt.SHA256) || receipt.Size < 1 || receipt.Size > bundle.MaxArchiveBytes || archiveName != j.ID+".zip" {
				return bundle.ErrConflict
			}
			p, err := LoadExportPlan(ctx, tx, j.PlanID)
			if err != nil {
				return err
			}
			if receipt.Entries != p.ArchiveEntries() || j.CompletedRoles != p.RoleEntries || j.CompletedBytes != p.RoleBytes {
				return bundle.ErrConflict
			}
			j.State = "completed"
			j.Receipt = receipt
			j.ExpiresAt = exportDeadline(24 * time.Hour)
			if err = s.extendExportRetention(ctx, tx, j.PlanID, j.ExpiresAt); err != nil {
				return err
			}
		}
		if err = putExportJob(ctx, tx, j); err != nil {
			return err
		}
		if receipt == nil {
			if err = s.reduceExportRetention(ctx, tx, j.PlanID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE export_jobs SET token='',archive_name=$1 WHERE id=$2`, archiveName, j.ID)
		return err
	})
}

func (s *Productions) CancelExportJob(ctx context.Context, owner, id string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var actual string
		if err := tx.QueryRowContext(ctx, `SELECT owner FROM export_jobs WHERE id=$1`, id).Scan(&actual); err != nil {
			return corestore.ErrNotFound
		}
		if actual != owner {
			return corestore.ErrNotFound
		}
		j, err := loadExportJob(ctx, tx, id)
		if err != nil {
			return err
		}
		if j.State == "completed" {
			return bundle.ErrConflict
		}
		if j.State == "canceled" || j.State == photostore.ExportFailedState {
			return nil
		}
		j.State = "canceled"
		j.Sequence++
		j.ExpiresAt = exportDeadline(10 * time.Minute)
		if err = putExportJob(ctx, tx, j); err != nil {
			return err
		}
		if err = s.reduceExportRetention(ctx, tx, j.PlanID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE export_jobs SET epoch=epoch+1,token='' WHERE id=$1`, id)
		return err
	})
}

func (s *Productions) reduceExportRetention(ctx context.Context, tx *sql.Tx, id string) error {
	p, err := LoadExportPlan(ctx, tx, id)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE export_plans SET expires_at=`+(corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}).Maximum()+`($1,COALESCE((SELECT max(expires_at) FROM export_jobs WHERE plan_id=$2 AND state IN ('queued','running','completed')),'')) WHERE id=$3`, p.ExpiresAt, id, id); err != nil {
		return err
	}
	var raw []byte
	if err = tx.QueryRowContext(ctx, `SELECT canonical_json FROM export_sources WHERE id=$1`, p.Source.ID).Scan(&raw); err != nil {
		return err
	}
	var source bundle.Source
	if err = json.Unmarshal(raw, &source); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE export_sources SET expires_at=`+(corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}).Maximum()+`($1,COALESCE((SELECT max(expires_at) FROM export_plans WHERE source_id=$2),'')) WHERE id=$3`, source.ExpiresAt, p.Source.ID, p.Source.ID)
	return err
}

func (s *Productions) RevokeExportOwner(ctx context.Context, owner string) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM export_jobs WHERE owner=$1 AND state IN ('queued','running') LIMIT 8`, owner)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err = s.CancelExportJob(ctx, owner, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Productions) RequeueExportJobs(ctx context.Context) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		ids, err := processingstore.PageMetadataKeys(ctx, tx, `SELECT id FROM export_jobs WHERE state='running' ORDER BY id LIMIT 8`)
		if err != nil {
			return err
		}
		for _, id := range ids {
			j, err := loadExportJob(ctx, tx, id)
			if err != nil {
				return err
			}
			j.State = "queued"
			j.Sequence++
			if err = putExportJob(ctx, tx, j); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE export_jobs SET epoch=epoch+1,token='' WHERE state='queued'`)
		return err
	})
}

// RevokeAbandonedExportSessions runs once at daemon startup, when browser
// credentials from the preceding process can no longer authorize work.
func (s *Productions) RevokeAbandonedExportSessions(ctx context.Context) error {
	owners, err := processingstore.PageMetadataKeys(ctx, s.DB, `SELECT DISTINCT owner FROM export_jobs WHERE owner<>'master' AND state IN ('queued','running') LIMIT 8`)
	if err != nil {
		return err
	}
	for _, owner := range owners {
		if err = s.RevokeExportOwner(ctx, owner); err != nil {
			return err
		}
	}
	return nil
}

func (s *Productions) ExportArchiveRetained(ctx context.Context, id string) (bool, error) {
	var retained bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM export_jobs WHERE id=$1 AND state='completed')`, id).Scan(&retained)
	return retained, err
}

// ExpiredExportJobs is bounded; the worker checks archive leases before removal.
func (s *Productions) ExpiredExportJobs(ctx context.Context) ([]string, error) {
	return processingstore.PageMetadataKeys(ctx, s.DB, `SELECT id FROM export_jobs WHERE expires_at<=$1 ORDER BY id LIMIT 100`, corestore.NowRFC3339())
}
func (s *Productions) DeleteExpiredExportJob(ctx context.Context, id string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM export_jobs WHERE id=$1 AND expires_at<=$2`, id, corestore.NowRFC3339())
		return err
	})
}

func (s *Productions) CleanupExportAuthority(ctx context.Context) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		// Operational claims and private files are retired by the worker first.
		if _, err := tx.ExecContext(ctx, `DELETE FROM export_plans WHERE id IN (SELECT p.id FROM export_plans p WHERE p.expires_at<=$1 AND NOT EXISTS(SELECT 1 FROM export_jobs j WHERE j.plan_id=p.id) ORDER BY p.id LIMIT 100)`, corestore.NowRFC3339()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM export_sources WHERE id IN (SELECT s.id FROM export_sources s WHERE s.expires_at<=$1 AND NOT EXISTS(SELECT 1 FROM export_plans p WHERE p.source_id=s.id) ORDER BY s.id LIMIT 100)`, corestore.NowRFC3339())
		return err
	})
}

type BrowserExportJob struct {
	Owner, ID string
}

// FinishedBrowserExportJobs lists release candidates across all sessions when owner is empty.
func (s *Productions) FinishedBrowserExportJobs(ctx context.Context, owner string) ([]BrowserExportJob, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT owner,id FROM export_jobs
		WHERE owner<>'master' AND ($1='' OR owner=$1) AND state IN ('completed','canceled','failed')
		ORDER BY expires_at,id`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var jobs []BrowserExportJob
	for rows.Next() {
		var job BrowserExportJob
		if err := rows.Scan(&job.Owner, &job.ID); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// UnfinishedPackageWork reports whether an export or a load-file import is
// queued or running. Restarting Docbank cancels one that a browser started.
func (s *Productions) UnfinishedPackageWork(ctx context.Context) (bool, error) {
	var found bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM export_jobs WHERE state IN ('queued','running')
		UNION ALL SELECT 1 FROM package_import_jobs WHERE state IN ('queued','running'))`).Scan(&found)
	return found, err
}
