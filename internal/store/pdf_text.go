package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"strings"

	"go.kenn.io/docbank/document"
)

// mimeBaseSQL preserves SQLite substring behavior when NUL precedes a parameter.
func mimeBaseSQL(postgres bool, column string) string {
	if !postgres {
		return "lower(trim(CASE WHEN instr(" + column + ",';')=0 THEN " + column + " ELSE substr(" + column + ",1,instr(" + column + ",';')-1) END))"
	}
	return `lower(trim(CASE
 WHEN position(';'::bytea in ` + column + `)>0
  AND position('\x00'::bytea in ` + column + `)>0
  AND position('\x00'::bytea in ` + column + `)<position(';'::bytea in ` + column + `)
 THEN encode(substring(` + column + ` from 1 for position('\x00'::bytea in ` + column + `)-1),'escape')
 ELSE split_part(encode(` + column + `,'escape'),';',1) END))`
}

// isPDFType is mimeBaseSQL's PDF match for a media type held in Go. It reads
// only the base type, so a broken parameter doesn't hide a PDF.
func isPDFType(mimeType string) bool {
	base, _, _ := strings.Cut(mimeType, ";")
	return strings.EqualFold(strings.Trim(base, " "), "application/pdf")
}

// PDFTextTargetsAfter lists live PDFs without the profile's text, optionally
// including versions whose job is still waiting to publish.
func (s *Store) PDFTextTargetsAfter(ctx context.Context, profile, after string, maxBytes int64, limit int, includeWaiting bool) ([]DocumentSummary, error) {
	if limit < 1 || limit > 1000 {
		return nil, errors.New("invalid PDF backfill bounds")
	}
	mimeType := mimeBaseSQL(s.postgresSchema != "", "v.mime_type")
	waiting := ""
	if !includeWaiting {
		waiting = ` AND NOT ` + pdfWaitingSQL("v.version_id", "$2")
	}
	rows, err := s.db.QueryContext(ctx, liveProcessingTargetsSQL+` WHERE v.version_id>$1 AND `+`NOT EXISTS(SELECT 1 FROM rendition_heads h WHERE h.content_version_id=v.version_id AND h.profile_fingerprint=$2)`+waiting+` AND v.size>0 AND v.size<=$3 AND `+mimeType+`='application/pdf'
 ORDER BY v.version_id LIMIT $4`, after, profile, maxBytes, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DocumentSummary
	for rows.Next() {
		var item DocumentSummary
		if err := rows.Scan(&item.NodeID, &item.ContentVersionID, &item.Name); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func pdfOmissionCandidateSQL(d metadataJSONDialect, alias string) string {
	return alias + ".unit_count < " + d.number(alias+".provider_receipt_json", "usage.units")
}

// PDFTextCandidates returns active builds whose metadata records omitted pages.
func (s *Store) PDFTextCandidates(ctx context.Context, versions []string, profile string) (map[string]string, error) {
	d := metadataJSONDialect{s.postgresSchema != ""}
	encoded, err := json.Marshal(versions)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT h.content_version_id, b.build_id FROM rendition_heads h
		JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		 AND a.content_version_id=h.content_version_id AND a.profile_fingerprint=h.profile_fingerprint
		JOIN rendition_builds b ON b.build_id=a.build_id
		WHERE h.content_version_id IN (SELECT value FROM `+d.arrayValues("$1")+`) AND h.profile_fingerprint=$2
		 AND `+pdfOmissionCandidateSQL(d, "b"), string(encoded), profile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	builds := make(map[string]string)
	for rows.Next() {
		var version, build string
		if err := rows.Scan(&version, &build); err != nil {
			return nil, err
		}
		builds[version] = build
	}
	return builds, rows.Err()
}

// ScannedPDFReading returns the profile fingerprint of a version's active
// nonempty scanned PDF reading: current if saved, else the latest published, else ErrNotFound.
func (s *Store) ScannedPDFReading(ctx context.Context, versionID, current string) (_ string, retErr error) {
	defer func() { retErr = preserveCanceledDBError(ctx, retErr) }()
	if validateUUIDv4(versionID) != nil || current != "" && validateCatalogSHA256(current, "processing profile fingerprint") != nil {
		return "", ErrNotFound
	}
	d := metadataJSONDialect{s.postgresSchema != ""}
	var profile string
	err := s.db.QueryRowContext(ctx, `SELECT h.profile_fingerprint FROM rendition_heads h
		JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		 AND a.content_version_id=h.content_version_id AND a.profile_fingerprint=h.profile_fingerprint
		JOIN rendition_builds b ON b.build_id=a.build_id
		WHERE h.content_version_id=$1 AND b.unit_count > 0 AND `+d.text("b.provider_receipt_json", "provider_id")+`=$2
		ORDER BY (h.profile_fingerprint=$3) DESC, h.published_at DESC, h.profile_fingerprint DESC
		LIMIT 1`, versionID, document.PDFPagesProviderID, current).Scan(&profile)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return profile, err
}

func pdfWaitingSQL(version string, profiles ...string) string {
	return `EXISTS(SELECT 1 FROM rendition_job_waiters w JOIN rendition_jobs j ON j.job_id=w.job_id WHERE w.content_version_id=` + version + ` AND w.profile_fingerprint IN (` + strings.Join(profiles, ",") + `) AND w.state='waiting' AND j.state IN ('queued','running','retry_wait'))`
}
