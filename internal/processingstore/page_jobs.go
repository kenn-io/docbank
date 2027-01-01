package processingstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"slices"

	"github.com/google/uuid"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
)

const (
	PageJobCompleted = "completed"
	PageJobFailed    = "failed"
	PageJobRunning   = "running"
)

var (
	ErrPageConflict = errors.New("page authority conflicts with a retained result")
	ErrPageFenced   = errors.New("page job claim or selected source is stale")
	ErrPageLimit    = errors.New("page request exceeds limits")
)

// PageBinding is the exact selected-source revision fence used for every read
// and mutation. Historical versions remain explicit; current head is irrelevant.
type PageBinding struct {
	NodeID   int64               `json:"node_id"`
	Revision int64               `json:"revision"`
	Source   document.PageSource `json:"source"`
}

type PageJobRequest struct {
	NodeID             int64               `json:"node_id"`
	Revision           int64               `json:"revision"`
	Source             document.PageSource `json:"source"`
	Pages              []int               `json:"pages"`
	DPI                float64             `json:"dpi"`
	RuntimeFingerprint string              `json:"runtime_fingerprint"`
}

func (r PageJobRequest) Binding() PageBinding {
	return PageBinding{NodeID: r.NodeID, Revision: r.Revision, Source: r.Source}
}

type PageRenderJob struct {
	ID            string                 `json:"id"`
	RequestSHA256 string                 `json:"request_sha256"`
	Request       PageJobRequest         `json:"request"`
	State         string                 `json:"state"`
	Results       []document.PageImageV1 `json:"results"`
	FailureCode   string                 `json:"failure_code"`
	CreatedAt     string                 `json:"created_at"`
	UpdatedAt     string                 `json:"updated_at"`
}

type PageJobClaim struct {
	Job   PageRenderJob
	Epoch int64
	Token string
}

func PageChecksum(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

func validatePageRequest(r PageJobRequest) error {
	if err := r.Source.Validate(); err != nil {
		return err
	}
	if r.NodeID < 1 || r.Revision < 1 || r.NodeID > document.MaxPageInteger || r.Revision > document.MaxPageInteger || len(r.Pages) < 1 || len(r.Pages) > document.MaxRenderPages || math.IsNaN(r.DPI) || math.IsInf(r.DPI, 0) || r.DPI < 0 || r.DPI > 1_000_000 || !canonical.IsSHA256Hex(r.RuntimeFingerprint) {
		return ErrPageLimit
	}
	for index, page := range r.Pages {
		if page < 1 || page > document.MaxDocumentPages || index > 0 && r.Pages[index-1] >= page {
			return ErrPageLimit
		}
	}
	return nil
}

func pageSourceTx(ctx context.Context, q corestore.MetadataQuerier, b PageBinding) error {
	if b.NodeID < 1 || b.Revision < 1 || b.Source.Validate() != nil {
		return ErrPageFenced
	}
	var revision int64
	var trashed sql.NullString
	err := q.QueryRowContext(ctx, `SELECT revision,trashed_at FROM nodes WHERE id=$1`, b.NodeID).Scan(&revision, &trashed)
	if errors.Is(err, sql.ErrNoRows) {
		return corestore.ErrNotFound
	}
	if err != nil {
		return err
	}
	if revision != b.Revision || trashed.Valid {
		return ErrPageFenced
	}
	version, err := corestore.ScanContentVersion(q.QueryRowContext(ctx, `SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE node_id=$1 AND version_id=$2`, b.NodeID, b.Source.VersionID))
	if err != nil {
		return err
	}
	if version.BlobHash != b.Source.SHA256 || version.Size != b.Source.Size {
		return ErrPageFenced
	}
	return nil
}

func (s *Processing) QueuePageJob(ctx context.Context, id string, r PageJobRequest) (PageRenderJob, error) {
	if corestore.ValidateUUIDv4(id) != nil {
		return PageRenderJob{}, ErrPageConflict
	}
	if err := validatePageRequest(r); err != nil {
		return PageRenderJob{}, err
	}
	request, err := canonical.Marshal(r)
	if err != nil {
		return PageRenderJob{}, err
	}
	digest := PageChecksum(request)
	var job PageRenderJob
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := pageSourceTx(ctx, tx, r.Binding()); err != nil {
			return err
		}
		existing, err := LoadPageJob(ctx, tx, `id=$1`, id)
		replayed, found, err := corestore.ReplayReceipt(existing, err, existing.RequestSHA256 == digest, ErrPageConflict)
		if err != nil || found {
			job = replayed
			return err
		}
		existing, err = LoadPageJob(ctx, tx, `request_sha256=$1 AND state IN ('queued','running','completed')`, digest)
		if err == nil {
			job = existing
			return nil
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		var mediaType string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(mime_type,'') FROM content_versions WHERE version_id=$1`, r.Source.VersionID).Scan(&mediaType); err != nil {
			return err
		}
		if mediaType == "application/pdf" && r.DPI != 0 && (r.DPI < document.MinPDFPageDPI || r.DPI > document.MaxPDFPageDPI) {
			return ErrPageLimit
		}
		var pending int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM page_render_jobs WHERE state IN ('queued','running')`).Scan(&pending); err != nil {
			return err
		}
		if pending >= 64 {
			return ErrPageLimit
		}
		now := corestore.NowRFC3339()
		_, err = tx.ExecContext(ctx, `INSERT INTO page_render_jobs(id,node_id,version_id,request_sha256,request_json,state,results_json,failure_code,epoch,token,created_at,updated_at) VALUES($1,$2,$3,$4,$5,'queued',$6,'',0,'',$7,$8)`, id, r.NodeID, r.Source.VersionID, digest, request, []byte("[]"), now, now)
		if err != nil {
			return err
		}
		job, err = LoadPageJob(ctx, tx, `id=$1`, id)
		return err
	})
	return job, err
}

func LoadPageJob(ctx context.Context, q corestore.MetadataQuerier, where string, args ...any) (PageRenderJob, error) {
	var j PageRenderJob
	var request, results []byte
	var nodeID int64
	var versionID string
	err := q.QueryRowContext(ctx, `SELECT id,node_id,version_id,request_sha256,request_json,state,results_json,failure_code,created_at,updated_at FROM page_render_jobs WHERE `+where, args...).Scan(&j.ID, &nodeID, &versionID, &j.RequestSHA256, &request, &j.State, &results, &j.FailureCode, &j.CreatedAt, &j.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return j, corestore.ErrNotFound
	}
	if err != nil {
		return j, err
	}
	j.Request, err = canonical.Decode[PageJobRequest](request)
	if err != nil {
		return j, err
	}
	j.Results, err = canonical.Decode[[]document.PageImageV1](results)
	if err != nil {
		return j, err
	}
	if PageChecksum(request) != j.RequestSHA256 || j.Request.NodeID != nodeID || j.Request.Source.VersionID != versionID {
		return j, ErrPageConflict
	}
	if err := ValidatePageJob(j); err != nil {
		return j, err
	}
	return j, nil
}

func ValidatePageJob(j PageRenderJob) error {
	if corestore.ValidateUUIDv4(j.ID) != nil || !canonical.IsSHA256Hex(j.RequestSHA256) || corestore.CheckMetadataTime("page job created", j.CreatedAt) != nil || corestore.CheckMetadataTime("page job updated", j.UpdatedAt) != nil {
		return ErrPageConflict
	}
	if err := validatePageRequest(j.Request); err != nil {
		return err
	}
	b, err := canonical.Marshal(j.Request)
	if err != nil || PageChecksum(b) != j.RequestSHA256 {
		return ErrPageConflict
	}
	switch j.State {
	case "queued", PageJobRunning, PageJobCompleted, "canceled", PageJobFailed:
	default:
		return ErrPageConflict
	}
	switch j.FailureCode {
	case "", "unavailable", "unsupported", "invalid_output", "stale_source", "interrupted", "storage", "limit":
	default:
		return ErrPageConflict
	}
	if (j.State == PageJobFailed) != (j.FailureCode != "") {
		return ErrPageConflict
	}
	if len(j.Results) > len(j.Request.Pages) {
		return ErrPageConflict
	}
	var total int64
	for index, r := range j.Results {
		if document.ValidatePageImageV1(r) != nil || r.Source != j.Request.Source || !slices.Contains(j.Request.Pages, r.Page) || index > 0 && j.Results[index-1].Page >= r.Page {
			return ErrPageConflict
		}
		total += r.Size
	}
	if total > document.MaxPageJobBytes || j.State == PageJobCompleted && len(j.Results) != len(j.Request.Pages) {
		return ErrPageConflict
	}
	return nil
}

func (s *Processing) PageJob(ctx context.Context, id string, binding PageBinding) (_ PageRenderJob, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return PageRenderJob{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := pageSourceTx(ctx, tx, binding); err != nil {
		return PageRenderJob{}, err
	}
	j, err := LoadPageJob(ctx, tx, `id=$1`, id)
	if err != nil {
		return j, err
	}
	if j.Request.Binding() != binding {
		return j, ErrPageFenced
	}
	return j, tx.Commit()
}

func (s *Processing) ClaimPageJob(ctx context.Context) (PageJobClaim, error) {
	var claim PageJobClaim
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		job, err := LoadPageJob(ctx, tx, `id=(SELECT id FROM page_render_jobs WHERE state='queued' ORDER BY created_at,id LIMIT 1)`)
		if err != nil {
			return err
		}
		claim.Token = uuid.NewString()
		err = tx.QueryRowContext(ctx, `UPDATE page_render_jobs SET state='running',epoch=epoch+1,token=$1,updated_at=$2 WHERE id=$3 AND state='queued' RETURNING epoch`, claim.Token, corestore.NowRFC3339(), job.ID).Scan(&claim.Epoch)
		if err != nil {
			return err
		}
		job.State = PageJobRunning
		claim.Job = job
		return nil
	})
	return claim, err
}

func pageClaimTx(ctx context.Context, tx *sql.Tx, claim PageJobClaim) (PageRenderJob, error) {
	if claim.Epoch < 1 || corestore.ValidateUUIDv4(claim.Token) != nil {
		return PageRenderJob{}, ErrPageFenced
	}
	var valid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM page_render_jobs WHERE id=$1 AND epoch=$2 AND token=$3 AND state='running')`, claim.Job.ID, claim.Epoch, claim.Token).Scan(&valid); err != nil {
		return PageRenderJob{}, err
	}
	if !valid {
		return PageRenderJob{}, ErrPageFenced
	}
	job, err := LoadPageJob(ctx, tx, `id=$1`, claim.Job.ID)
	if err != nil {
		return job, err
	}
	if job.RequestSHA256 != claim.Job.RequestSHA256 {
		return job, ErrPageFenced
	}
	if err := pageSourceTx(ctx, tx, job.Request.Binding()); err != nil {
		return job, err
	}
	return job, nil
}

func (s *Processing) CheckPageClaim(ctx context.Context, claim PageJobClaim) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error { _, err := pageClaimTx(ctx, tx, claim); return err })
}

func (s *Processing) RequeuePageJobs(ctx context.Context) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE page_render_jobs SET state='queued',epoch=epoch+1,token='',updated_at=$1 WHERE state='running'`, corestore.NowRFC3339())
		return err
	})
}

func (s *Processing) CancelPageJob(ctx context.Context, id string, binding PageBinding) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := pageSourceTx(ctx, tx, binding); err != nil {
			return err
		}
		job, err := LoadPageJob(ctx, tx, `id=$1`, id)
		if err != nil {
			return err
		}
		if job.Request.Binding() != binding {
			return ErrPageFenced
		}
		_, err = tx.ExecContext(ctx, `UPDATE page_render_jobs SET state='canceled',epoch=epoch+1,token='',updated_at=$1 WHERE id=$2 AND state IN ('queued','running')`, corestore.NowRFC3339(), id)
		return err
	})
}

func (s *Processing) FinishPageJob(ctx context.Context, claim PageJobClaim, state, failure string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		// A stale source still permits retiring this exact claim, but never output.
		job, err := LoadPageJob(ctx, tx, `id=$1 AND epoch=$2 AND token=$3 AND state='running'`, claim.Job.ID, claim.Epoch, claim.Token)
		if errors.Is(err, corestore.ErrNotFound) {
			return ErrPageFenced
		}
		if err != nil {
			return err
		}
		if state != PageJobCompleted && state != PageJobFailed {
			return ErrPageConflict
		}
		if state == PageJobCompleted {
			if err := pageSourceTx(ctx, tx, job.Request.Binding()); errors.Is(err, ErrPageFenced) || errors.Is(err, corestore.ErrNotFound) {
				state, failure = PageJobFailed, "stale_source"
			} else if err != nil {
				return err
			}
		}
		job.State = state
		job.FailureCode = failure
		if err := ValidatePageJob(job); err != nil {
			return err
		}
		if state == PageJobCompleted {
			if err := validatePageJobClosure(ctx, tx, job); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE page_render_jobs SET state=$1,failure_code=$2,token='',updated_at=$3 WHERE id=$4`, state, failure, corestore.NowRFC3339(), job.ID)
		return err
	})
}

func appendPageJobResult(ctx context.Context, tx *sql.Tx, job PageRenderJob, image document.PageImageV1) error {
	for _, existing := range job.Results {
		if existing.Page == image.Page {
			if existing != image {
				return ErrPageConflict
			}
			return nil
		}
	}
	job.Results = append(job.Results, image)
	slices.SortFunc(job.Results, func(a, b document.PageImageV1) int { return a.Page - b.Page })
	if err := ValidatePageJob(job); err != nil {
		return err
	}
	results, err := canonical.Marshal(job.Results)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE page_render_jobs SET results_json=$1,updated_at=$2 WHERE id=$3`, results, corestore.NowRFC3339(), job.ID)
	return err
}
