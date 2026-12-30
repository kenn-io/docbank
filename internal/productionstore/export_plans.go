package productionstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func validateExportPolicies(roles []bundle.RolePolicy) error {
	if len(roles) < 1 || len(roles) > 6 {
		return bundle.ErrLimit
	}
	seen := map[string]bool{}
	for _, p := range roles {
		if seen[p.Role] {
			return bundle.ErrConflict
		}
		seen[p.Role] = true
		switch p.Role {
		case "photo_rendered":
		case "original", "attachment_original":
			if p.ProfileFingerprint != "" || p.RecipeSHA256 != "" {
				return bundle.ErrConflict
			}
		case "text":
			if p.RecipeSHA256 != "" || p.ProfileFingerprint != "" && !canonical.IsSHA256Hex(p.ProfileFingerprint) {
				return fmt.Errorf("%w: text takes no recipe_sha256, and profile_fingerprint must be 64 lowercase hex characters", bundle.ErrConflict)
			}
		case "pages":
			if p.ProfileFingerprint != "" || p.RecipeSHA256 != "" && !canonical.IsSHA256Hex(p.RecipeSHA256) {
				return bundle.ErrConflict
			}
		case "email_pdf", "attachment_pdf":
			if (p.ProfileFingerprint == "") == (p.RecipeSHA256 == "") || p.ProfileFingerprint != "" && !canonical.IsSHA256Hex(p.ProfileFingerprint) || p.RecipeSHA256 != "" && !canonical.IsSHA256Hex(p.RecipeSHA256) {
				return bundle.ErrConflict
			}
		default:
			return bundle.ErrConflict
		}
	}
	return nil
}

func LoadExportPlan(ctx context.Context, q corestore.MetadataQuerier, id string) (bundle.Plan, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT canonical_json FROM export_plans WHERE id=$1`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return bundle.Plan{}, corestore.ErrNotFound
	}
	if err != nil {
		return bundle.Plan{}, err
	}
	if len(raw) > bundle.MaxMemberBytes {
		return bundle.Plan{}, bundle.ErrLimit
	}
	var plan bundle.Plan
	err = json.Unmarshal(raw, &plan, json.RejectUnknownMembers(true))
	return plan, err
}

func (s *Productions) ExportPlan(ctx context.Context, owner, id string) (bundle.Plan, error) {
	var plan bundle.Plan
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		plan, err = loadExportPlanForOwner(ctx, tx, owner, id)
		return err
	})
	return plan, err
}

func loadExportPlanForOwner(ctx context.Context, q corestore.MetadataQuerier, owner, id string) (bundle.Plan, error) {
	var actual, retainUntil string
	err := q.QueryRowContext(ctx, `SELECT owner,expires_at FROM export_plans WHERE id=$1`, id).Scan(&actual, &retainUntil)
	if errors.Is(err, sql.ErrNoRows) || err == nil && actual != owner {
		return bundle.Plan{}, corestore.ErrNotFound
	}
	if err != nil {
		return bundle.Plan{}, err
	}
	p, err := LoadExportPlan(ctx, q, id)
	if err != nil {
		return p, err
	}
	if exportExpired(retainUntil) {
		return p, bundle.ErrExpired
	}
	if p.Fingerprint == "" {
		return p, bundle.ErrConflict
	}
	return p, nil
}

func (s *Productions) CreateExportPlan(ctx context.Context, owner string, r bundle.PlanRequest) (bundle.Plan, error) {
	return s.createExportPlan(ctx, owner, r, nil)
}

func replayExportPlan(ctx context.Context, q corestore.MetadataQuerier, owner, id, digest string) (bundle.Plan, bool, error) {
	var oldOwner, oldDigest string
	err := q.QueryRowContext(ctx, `SELECT owner,request_sha256 FROM export_plans WHERE id=$1`, id).Scan(&oldOwner, &oldDigest)
	if err == nil && oldOwner != owner {
		return bundle.Plan{}, false, corestore.ErrNotFound
	}
	_, found, err := corestore.ReplayReceipt(oldDigest, err, digest == oldDigest, bundle.ErrConflict)
	if err != nil || !found {
		return bundle.Plan{}, found, err
	}
	plan, err := LoadExportPlan(ctx, q, id)
	if err == nil && exportExpired(plan.ExpiresAt) {
		err = bundle.ErrExpired
	}
	if err == nil && plan.Fingerprint == "" {
		err = bundle.ErrConflict
	}
	return plan, true, err
}

func (s *Productions) createExportPlan(ctx context.Context, owner string, r bundle.PlanRequest, prepared map[string]PreparedPhotoExport) (bundle.Plan, error) {
	request, publications, err := validateExportPlanRequest(owner, &r)
	if err != nil {
		return bundle.Plan{}, err
	}
	digest := processingstore.PageChecksum(request)
	var plan bundle.Plan
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var found bool
		var e error
		plan, found, e = replayExportPlan(ctx, tx, owner, r.OperationID, digest)
		if e != nil || found {
			return e
		}
		source, e := loadExportSource(ctx, tx, owner, r.SourceID)
		if e != nil {
			return e
		}
		if exportExpired(source.ExpiresAt) {
			return bundle.ErrExpired
		}
		if source.State != "sealed" || source.MemberHash != r.MemberHash {
			return bundle.ErrConflict
		}
		if e = checkExportPlanCapacity(ctx, tx); e != nil {
			return e
		}
		var photoRequest bundle.SourceRequest
		if r.PhotoRender != nil {
			photoRequest, e = photoExportSourceRequest(ctx, tx, source)
			if e != nil {
				return e
			}
		}
		plan = bundle.Plan{PhotoRender: r.PhotoRender, Format: bundle.Format, ID: r.OperationID, VaultID: s.Vault, Toolchain: runtime.Version(), Source: source, Roles: slices.Clone(r.Roles), Total: source.Total, CreatedAt: corestore.NowRFC3339(), ExpiresAt: exportDeadline(10 * time.Minute)}
		if r.VolumeLimits != nil {
			plan.VolumeLimits = new(*r.VolumeLimits)
		}
		plan.DuplicatePolicy = r.DuplicatePolicy
		raw, e := canonical.Marshal(plan)
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO export_plans(id,owner,source_id,request_sha256,canonical_json,expires_at) VALUES($1,$2,$3,$4,$5,$6)`, plan.ID, owner, source.ID, digest, raw, plan.ExpiresAt)
		if e != nil {
			return e
		}
		index := 0
		csvBytes, directoryBytes := int64(1024), int64(1024)
		csvCounter := bundle.NewCSVDocumentCounter()
		paths := make(map[int64]string)
		volumes := bundle.VolumeCursor{Limits: plan.VolumeLimits}
		duplicates := bundle.DuplicateCursor{Policy: plan.DuplicatePolicy}
		write := func(d bundle.Document) error {
			if index >= bundle.MaxDocumentRows {
				return bundle.ErrLimit
			}
			if err := duplicates.Add(&d, true); err != nil {
				return err
			}
			for i := range d.Roles {
				role := &d.Roles[i]
				if role.Status != RoleAvailable {
					continue
				}
				var err error
				role.Volume, err = volumes.Add(role.Size)
				if err != nil {
					return err
				}
			}
			raw, err := canonical.Marshal(d)
			if err != nil {
				return err
			}
			if len(raw) > bundle.MaxMemberBytes {
				return fmt.Errorf("%w: %d/%s has %d files in one record; a text profile_fingerprint keeps one text file", bundle.ErrLimit, d.NodeID, d.VersionID, len(d.Roles))
			}
			plan.MetadataBytes += int64(len(raw))
			if plan.MetadataBytes > bundle.MaxMetadataBytes/2-(1<<20) {
				return bundle.ErrLimit
			}
			csvSize, err := csvCounter.DocumentBytes(d)
			if err != nil {
				return err
			}
			csvBytes += csvSize
			if csvBytes > bundle.MaxMetadataBytes/4 {
				return bundle.ErrLimit
			}
			for _, role := range d.Roles {
				if role.Status != RoleAvailable {
					continue
				}
				plan.RoleEntries++
				directoryBytes += int64(len(role.Path) + 74)
				if directoryBytes > bundle.MaxDirectoryBytes {
					return bundle.ErrLimit
				}
				if plan.RoleEntries > bundle.MaxRoles || role.Size > bundle.MaxRoleBytes-plan.RoleBytes {
					return bundle.ErrLimit
				}
				plan.RoleBytes += role.Size
				_, err = tx.ExecContext(ctx, `INSERT INTO export_role_roots(plan_id,blob_hash) VALUES($1,$2) ON CONFLICT DO NOTHING`, plan.ID, role.SHA256)
				if err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO export_documents(plan_id,ordinal,canonical_json) VALUES($1,$2,$3)`, plan.ID, index, raw)
			index++
			return err
		}
		err := walkExportMembers(ctx, tx, r.SourceID, func(m bundle.Member) error {
			publication := publications[m.VersionID]
			delete(publications, m.VersionID)
			if r.PhotoRender != nil {
				artifact, ok := prepared[m.VersionID]
				if !ok {
					return fmt.Errorf("%w: photo %d has no prepared output", bundle.ErrUnavailable, m.NodeID)
				}
				input, err := s.exportPhotoInput(ctx, tx, m, photoRequest.Photos, r.PhotoRender.IncludeMetadata)
				if err != nil {
					return err
				}
				frozen, err := canonical.Marshal(artifact.Input)
				if err != nil {
					return err
				}
				current, err := canonical.Marshal(input)
				if err != nil || !bytes.Equal(current, frozen) || artifact.Receipt.Source != m || artifact.Receipt.Profile != *r.PhotoRender {
					return fmt.Errorf("%w: photo %d (%s) changed during preparation", bundle.ErrConflict, m.NodeID, input.Name)
				}
				if err = s.EnsureBlobTx(ctx, tx, artifact.SHA256, artifact.Size, artifact.Physical); err != nil {
					return err
				}
				d := bundle.Document{Member: m, Name: input.Name, MediaType: input.MediaType}
				if err := SetExportDocumentPath(ctx, tx, &d, input.parent, paths); err != nil {
					return err
				}
				role, err := artifact.Role()
				if err != nil {
					return err
				}
				d.Roles = []bundle.Role{role}
				if artifact.Receipt.EmbeddedPreview {
					plan.EmbeddedPreviews++
				}
				return write(d)
			}
			return resolveExportDocumentRows(ctx, tx, m, r.Roles, publication, paths, write)
		})
		if err != nil {
			return err
		}
		if len(publications) != 0 {
			return bundle.ErrConflict
		}
		if index != plan.Total {
			plan.DocumentRows = index
		}
		plan.Volumes = volumes.Index
		validator := bundle.RowValidator{Plan: plan}
		err = walkExportDocumentBytes(ctx, tx, plan.ID, func(raw []byte) error {
			var d bundle.Document
			if err := json.Unmarshal(raw, &d, json.RejectUnknownMembers(true)); err != nil {
				return err
			}
			return validator.Add(d)
		})
		if err != nil {
			return err
		}
		if err = validator.Finish(); err != nil {
			return err
		}
		plan.Counts = new(validator.Counts)
		plan.Fingerprint, err = ExportPlanFingerprint(ctx, tx, plan)
		if err != nil {
			return err
		}
		raw, err = canonical.Marshal(plan)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE export_plans SET canonical_json=$1 WHERE id=$2`, raw, plan.ID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE export_sources SET expires_at=`+(corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}).Maximum()+`(expires_at,$1) WHERE id=$2`, plan.ExpiresAt, r.SourceID)
		return err
	})
	return plan, err
}

func walkExportMembers(ctx context.Context, q corestore.MetadataQuerier, id string, visit func(bundle.Member) error) error {
	var lastNode int64
	lastVersion := ""
	for {
		rows, err := q.QueryContext(ctx, `SELECT canonical_json FROM export_members WHERE source_id=$1 AND (node_id>$2 OR (node_id=$3 AND version_id>$4)) ORDER BY node_id,version_id LIMIT 250`, id, lastNode, lastNode, lastVersion)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var page []bundle.Member
		for rows.Next() {
			var raw []byte
			if err = rows.Scan(&raw); err != nil {
				break
			}
			if len(raw) > bundle.MaxMemberBytes {
				err = bundle.ErrLimit
				break
			}
			var m bundle.Member
			if err = json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)); err != nil {
				break
			}
			page = append(page, m)
		}
		err = errors.Join(err, rows.Err(), rows.Close())
		if err != nil {
			return err
		}
		for _, m := range page {
			if err = visit(m); err != nil {
				return err
			}
			lastNode = m.NodeID
			lastVersion = m.VersionID
		}
		if len(page) < 250 {
			return nil
		}
	}
}

func walkExportDocumentBytes(ctx context.Context, q corestore.MetadataQuerier, id string, visit func([]byte) error) error {
	for offset := 0; ; offset += 100 {
		rows, err := q.QueryContext(ctx, `SELECT canonical_json FROM export_documents WHERE plan_id=$1 AND ordinal>=$2 ORDER BY ordinal LIMIT 100`, id, offset)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var page [][]byte
		for rows.Next() {
			var raw []byte
			if err = rows.Scan(&raw); err != nil {
				break
			}
			if len(raw) > bundle.MaxMemberBytes {
				err = bundle.ErrLimit
				break
			}
			page = append(page, raw)
		}
		err = errors.Join(err, rows.Err(), rows.Close())
		if err != nil {
			return err
		}
		for _, raw := range page {
			if err = ctx.Err(); err != nil {
				return err
			}
			if err = visit(raw); err != nil {
				return err
			}
		}
		if len(page) < 100 {
			return nil
		}
	}
}

func (s *Productions) WalkExportDocuments(ctx context.Context, id string, visit func(bundle.Document) error) error {
	// Release each page before callbacks: archive readers re-enter the Store.
	return walkExportDocuments(ctx, s.DB, id, visit)
}

func walkExportDocuments(ctx context.Context, q corestore.MetadataQuerier, id string, visit func(bundle.Document) error) error {
	return walkExportDocumentBytes(ctx, q, id, func(raw []byte) error {
		var d bundle.Document
		if err := json.Unmarshal(raw, &d, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		return visit(d)
	})
}

// ArchivePlan: The fingerprint and archive writer must see the same plan. Only the
// screenshot build supplies fixture dates for this copy. Stored admission
// deadlines and the plan returned to the browser always advance normally.
var ArchivePlan = func(plan bundle.Plan) bundle.Plan { return plan }

func ExportPlanFingerprint(ctx context.Context, q corestore.MetadataQuerier, p bundle.Plan) (string, error) {
	return bundle.Fingerprint(ArchivePlan(p), func(visit func(bundle.Document) error) error {
		return walkExportDocumentBytes(ctx, q, p.ID, func(raw []byte) error {
			var d bundle.Document
			if err := json.Unmarshal(raw, &d, json.RejectUnknownMembers(true)); err != nil {
				return err
			}
			return visit(d)
		})
	})
}

func resolveExportDocument(ctx context.Context, q corestore.MetadataQuerier, m bundle.Member, policies []bundle.RolePolicy, generation string, paths map[int64]string) (bundle.Document, error) {
	d := bundle.Document{Member: m, Roles: []bundle.Role{}}
	var revision int64
	var trash sql.NullString
	var hash string
	var size int64
	var parent sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT n.parent_id,n.name,n.revision,n.trashed_at,v.mime_type,v.blob_hash,v.size FROM nodes n JOIN content_versions v ON v.node_id=n.id WHERE n.id=$1 AND v.version_id=$2`, m.NodeID, m.VersionID).Scan(&parent, &d.Name, &revision, &trash, &d.MediaType, &hash, &size)
	if err != nil {
		return d, err
	}
	if trash.Valid {
		return d, corestore.ErrNotFound
	}
	if hash != m.SHA256 || size != m.Size || m.Revision != 0 && m.Revision != revision {
		return d, bundle.ErrConflict
	}
	if err := SetExportDocumentPath(ctx, q, &d, parent, paths); err != nil {
		return d, err
	}
	base := fmt.Sprintf("documents/%d/%s/", m.NodeID, m.VersionID)
	for _, policy := range policies {
		if policy.Role == "attachment_original" || policy.Role == "attachment_pdf" {
			continue
		}
		roles := []bundle.Role{}
		why := "" // why a role has nothing to export
		switch policy.Role {
		case "original":
			roles = append(roles, bundle.Role{Role: "original", Status: "available", Path: base + "original", SHA256: m.SHA256, Size: m.Size, MediaType: d.MediaType})
		case "text":
			roles, why, err = resolveExportText(ctx, q, m, policy, base, d.MediaType)
		case "pages":
			roles, d.Frames, err = resolveExportPages(ctx, q, m, policy, base)
		case "email_pdf":
			var role bundle.Role
			role, err = resolveExportEmailPDF(ctx, q, m.VersionID, generation, policy, base)
			if err == nil {
				roles = append(roles, role)
			}
		}
		if err != nil && !errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, bundle.ErrUnavailable) {
			return d, err
		}
		if len(roles) == 0 || err != nil {
			if !policy.AllowUnavailable {
				err = fmt.Errorf("%w: %s for %d/%s", bundle.ErrUnavailable, policy.Role, m.NodeID, m.VersionID)
				if why != "" {
					err = fmt.Errorf("%w: %s", err, why)
				}
				return d, err
			}
			roles = []bundle.Role{{Role: policy.Role, Status: processingstore.MediaCoverageUnavailable, Reason: why}}
			if policy.Role == "pages" {
				d.Frames = nil
			}
			err = nil
		}
		d.Roles = append(d.Roles, roles...)
	}
	return d, nil
}

func SetExportDocumentPath(ctx context.Context, q corestore.MetadataQuerier, d *bundle.Document, parent sql.NullInt64, paths map[int64]string) error {
	if !parent.Valid {
		d.Path = "/"
	} else {
		parentPath, ok := paths[parent.Int64]
		if !ok {
			var err error
			parentPath, err = corestore.PathOf(ctx, q, parent.Int64)
			if err != nil {
				return err
			}
			if len(parentPath) <= 4096 {
				if len(paths) >= 1024 {
					clear(paths)
				}
				paths[parent.Int64] = parentPath
			}
		}
		d.Path = strings.TrimSuffix(parentPath, "/") + "/" + d.Name
	}
	if len(d.Path)+len(d.Name) > bundle.MaxMemberBytes/2 {
		return bundle.ErrLimit
	}
	return nil
}

// resolveExportText returns the version's first reading with saved text. A PDF
// can have readings that cover different pages, so without a named profile it
// returns every reading with text, or none if any reading's text wasn't saved.
func resolveExportText(ctx context.Context, q corestore.MetadataQuerier, m bundle.Member, p bundle.RolePolicy, base, mediaType string) (roles []bundle.Role, why string, err error) {
	everyReading := p.ProfileFingerprint == "" && processingstore.IsPDFType(mediaType)
	why = "no saved reading"
	rows, err := q.QueryContext(ctx, `SELECT a.attachment_id,a.build_id,a.profile_fingerprint,b.rendition_request_fingerprint,b.evidence_lexical_fingerprint,b.source_sha256,b.unit_count,COALESCE(x.blob_hash,''),COALESCE(x.size,0),COALESCE(x.checksum,'') FROM rendition_heads h JOIN rendition_attachments a ON a.attachment_id=h.attachment_id JOIN rendition_builds b ON b.build_id=a.build_id LEFT JOIN rendition_artifacts x ON x.build_id=b.build_id AND x.role='sanitized_markdown' AND x.blob_hash=b.markdown_checksum WHERE h.content_version_id=$1 AND ($2='' OR h.profile_fingerprint=$3) ORDER BY h.profile_fingerprint,x.artifact_id`, m.VersionID, p.ProfileFingerprint, p.ProfileFingerprint)
	if err != nil {
		return nil, "", err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		r := bundle.Role{Role: "text", Status: "available", Path: base + "text.md", MediaType: "text/markdown; charset=utf-8"}
		var attachment, build, profile, request, evidence, checksum, source string
		var units int
		if err := rows.Scan(&attachment, &build, &profile, &request, &evidence, &source, &units, &r.SHA256, &r.Size, &checksum); err != nil {
			return nil, "", err
		}
		if units == 0 {
			why = "its saved readings found no text"
			continue
		}
		if source != m.SHA256 || checksum != r.SHA256 {
			return nil, "", bundle.ErrConflict
		}
		if r.SHA256 == "" {
			if everyReading {
				return nil, "some pages' text wasn't saved", sql.ErrNoRows
			}
			continue
		}
		if r.Recipe, err = canonical.Marshal(map[string]string{"attachment_id": attachment, "build_id": build, "profile_fingerprint": profile, "rendition_request_fingerprint": request, "evidence_lexical_fingerprint": evidence}); err != nil {
			return nil, "", err
		}
		if len(roles) > 0 {
			r.Path = fmt.Sprintf("%stext-%d.md", base, len(roles)+1)
		}
		roles = append(roles, r)
		if !everyReading {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(roles) == 0 {
		return nil, why, sql.ErrNoRows
	}
	return roles, "", nil
}

func resolveExportPages(ctx context.Context, q corestore.MetadataQuerier, m bundle.Member, p bundle.RolePolicy, base string) ([]bundle.Role, []document.PageFrameV1, error) {
	// Bound the retained geometry before the page reader allocates it.
	var length int
	if err := q.QueryRowContext(ctx, `SELECT length(canonical_json) FROM page_documents WHERE version_id=$1`, m.VersionID).Scan(&length); err != nil {
		return nil, nil, err
	}
	if length > bundle.MaxMemberBytes/2 {
		if p.AllowUnavailable {
			return nil, nil, bundle.ErrUnavailable
		}
		return nil, nil, bundle.ErrLimit
	}
	d, err := processingstore.LoadPageDocument(ctx, q, m.VersionID)
	if err != nil {
		return nil, nil, err
	}
	if d.Source.SHA256 != m.SHA256 || d.Source.Size != m.Size {
		return nil, nil, bundle.ErrConflict
	}
	var recipe string
	err = q.QueryRowContext(ctx, `SELECT recipe_sha256 FROM page_images WHERE version_id=$1 AND ($2='' OR recipe_sha256=$3) GROUP BY recipe_sha256 HAVING count(*)=$4 ORDER BY recipe_sha256 LIMIT 1`, m.VersionID, p.RecipeSHA256, p.RecipeSHA256, d.PageCount).Scan(&recipe)
	if err != nil {
		return nil, nil, err
	}
	roles := make([]bundle.Role, 0, d.PageCount)
	var bytes int
	for page := 1; page <= d.PageCount; page++ {
		view, err := processingstore.LoadPageImage(ctx, q, m.VersionID, recipe, page)
		if err != nil {
			return nil, nil, err
		}
		raw, err := canonical.Marshal(view.Recipe.Recipe)
		if err != nil {
			return nil, nil, err
		}
		bytes += len(raw) + 1024
		if bytes > bundle.MaxMemberBytes/2 {
			if p.AllowUnavailable {
				return nil, nil, bundle.ErrUnavailable
			}
			return nil, nil, bundle.ErrLimit
		}
		roles = append(roles, bundle.Role{Role: "pages", Status: "available", Path: fmt.Sprintf("%spages/%06d.png", base, page), SHA256: view.Image.SHA256, Size: view.Image.Size, MediaType: "image/png", Recipe: raw, Page: &view.Image})
	}
	return roles, d.Frames, nil
}

func checkExportPlanCapacity(ctx context.Context, q corestore.MetadataQuerier) error {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM export_sources)+(SELECT count(*) FROM export_plans)`).Scan(&count); err != nil {
		return err
	}
	if count >= 32 {
		return fmt.Errorf("%w: exports are at capacity; released exports free their slots within about ten minutes", bundle.ErrLimit)
	}
	return nil
}

func validateExportPlanRequest(owner string, r *bundle.PlanRequest) ([]byte, map[string]string, error) {
	if err := ValidatePhotoPlanRequest(r); err != nil {
		return nil, nil, err
	}
	if owner == "" || corestore.ValidateUUIDv4(r.OperationID) != nil || corestore.ValidateUUIDv4(r.SourceID) != nil || !canonical.IsSHA256Hex(r.MemberHash) {
		return nil, nil, bundle.ErrConflict
	}
	if err := validateExportPolicies(r.Roles); err != nil {
		return nil, nil, err
	}
	publications := map[string]string{}
	for _, p := range r.Publications {
		if corestore.ValidateUUIDv4(p.VersionID) != nil || document.ValidateEmailDocumentOperationID(p.OperationID) != nil || publications[p.VersionID] != "" {
			return nil, nil, bundle.ErrConflict
		}
		publications[p.VersionID] = p.OperationID
	}
	if len(publications) > bundle.ChunkMembers {
		return nil, nil, bundle.ErrLimit
	}
	if err := bundle.ValidateVolumeLimits(r.VolumeLimits); err != nil {
		return nil, nil, err
	}
	if err := bundle.ValidateDuplicatePolicy(r.DuplicatePolicy); err != nil {
		return nil, nil, err
	}
	request, err := canonical.Marshal(r)
	if err != nil {
		return nil, nil, err
	}
	if len(request) > 1<<20 {
		return nil, nil, bundle.ErrLimit
	}
	return request, publications, nil
}
