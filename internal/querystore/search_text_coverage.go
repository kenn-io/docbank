package querystore

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// SearchTextCoverage counts files whose missing text can be recovered by
// processing, current native-text files still waiting for extraction, and
// native-text files whose extraction failed for good.
type SearchTextCoverage struct {
	NoText                     int
	Families                   []string
	Pending                    int
	PDFsWithoutText            int
	PagesWithoutText           int
	PDFPageCoverageUnavailable int
	PDFPageCoveragePartial     bool
	TextTooLarge               int
	TextUnreadable             int
}

func (s *Query) SearchTextCoverage(ctx context.Context, opts SearchOptions, pdfProfile, scannedProfile, webProfile string, noTextLayer func(context.Context, string) ([]int, error), unqueuedPDF, unqueuedScanned func(string, int64) bool) (out SearchTextCoverage, err error) {
	opts, err = s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return out, err
	}
	formats := make(map[string]string)
	for _, entry := range document.FormatMetadataCatalog() {
		if !entry.Provider || processingstore.SupportsTextExtractionMIME(entry.MediaType) || photostore.EmailMIME(entry.MediaType) {
			continue
		}
		family := "other"
		switch entry.Family {
		case "pdf":
			family = "pdf"
		case "word", "presentation", "spreadsheet":
			family = "office"
		}
		formats[entry.MediaType] = family
	}
	families := make(map[string]bool)
	err = s.WithLexicalGenerationRead(ctx, func(q corestore.MetadataQuerier, generation processingstore.LexicalGeneration) (retErr error) {
		d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
		scope, args := liveSearchScopeSQL(SearchFilterSQL(opts, d.Postgres, 12))
		args = append([]any{pdfProfile, scannedProfile, webProfile, pdfProfile, generation.ID, generation.ID, unqueuedPDF != nil, pdfProfile, pdfProfile, unqueuedScanned != nil && scannedProfile != "", scannedProfile, scannedProfile}, args...)
		mediaType := "COALESCE(cv.mime_type, '')"
		if d.Postgres {
			mediaType = "COALESCE(" + processingstore.MimeBaseSQL(true, "cv.mime_type") + ",'')"
		}
		rows, err := q.QueryContext(ctx, `WITH coverage AS (
		 SELECT `+mediaType+` AS mime_type,
 `+processingstore.PDFWaitingSQL("cv.version_id", "$1", "$2", "$3")+` reader_waiting,
 COALESCE((SELECT b.build_id FROM rendition_heads h JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
 JOIN rendition_builds b ON b.build_id=a.build_id
 JOIN rendition_lexical_generation_builds gb ON gb.build_id=b.build_id
 WHERE h.content_version_id=cv.version_id AND h.profile_fingerprint=$4 AND gb.generation_id=$5
 AND `+processingstore.PDFOmissionCandidateSQL(d, "b")+`
 LIMIT 1),'') pdf_evidence,
		 EXISTS(SELECT 1 FROM text_searchable_versions sv WHERE sv.version_id=cv.version_id) native,
		 EXISTS(SELECT 1 FROM text_extraction_queue tq WHERE tq.blob_hash=cv.blob_hash) pending,
		 EXISTS(SELECT 1 FROM extracted_text e WHERE e.blob_hash=cv.blob_hash AND e.status='ok' AND `+photostore.NonemptyLegacyTextSQL("e.text", d.Postgres)+`) extracted,
		 COALESCE((SELECT e.error FROM extracted_text e WHERE e.blob_hash=cv.blob_hash AND e.status='failed' ORDER BY e.extractor LIMIT 1),'') text_failure,
		 EXISTS(SELECT 1 FROM rendition_heads h
		 JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		  AND a.content_version_id=h.content_version_id AND a.profile_fingerprint=h.profile_fingerprint
		 JOIN rendition_lexical_generation_builds gb ON gb.build_id=a.build_id
		 WHERE h.content_version_id=cv.version_id AND gb.generation_id=$6 AND `+photostore.RenditionHasSearchableTextSQL("a.build_id", d.Postgres)+`) serving,
		 `+pdfUnqueuedSQL(mediaType, 7, 8, 9)+` pdf_unqueued, `+pdfUnqueuedSQL(mediaType, 10, 11, 12)+` pdf_scanned_unqueued,
		 cv.size source_size

		 `+scope+`)
		 SELECT mime_type,native,pending,extracted,text_failure,serving,pdf_evidence,reader_waiting,pdf_unqueued,pdf_scanned_unqueued,MAX(source_size),COUNT(*) FROM coverage
		 GROUP BY mime_type,native,pending,extracted,text_failure,serving,pdf_evidence,reader_waiting,pdf_unqueued,pdf_scanned_unqueued
		 ORDER BY pdf_evidence`, args...)
		if err != nil {
			return fmt.Errorf("counting search text coverage: %w", err)
		}
		defer func() { retErr = errors.Join(retErr, rows.Close()) }()
		type evidenceCheck struct {
			buildID, family  string
			count            int
			serving, waiting bool
		}
		var checks []evidenceCheck
		for rows.Next() {
			var mediaType, textFailure, pdfEvidence, pdfUnqueued, scannedUnqueued string
			var sourceSize int64
			var native, pending, extracted, serving, waiting bool
			var count int
			if err := rows.Scan(&mediaType, &native, &pending, &extracted, &textFailure, &serving, &pdfEvidence, &waiting, &pdfUnqueued, &scannedUnqueued, &sourceSize, &count); err != nil {
				return err
			}
			mediaType, _, parseErr := mime.ParseMediaType(mediaType)
			if waiting && !serving && mediaType != "application/pdf" {
				out.Pending += count
				continue
			}
			if native && pending && !serving && (generation.ID != "" || !extracted) {
				out.Pending += count
			}
			if native && !pending && !serving && !extracted {
				switch textFailure {
				case "":
				case TextLimitFailure:
					out.TextTooLarge += count
				default:
					out.TextUnreadable += count
				}
			}
			if parseErr != nil {
				continue
			}
			if mediaType == "application/pdf" {
				if !serving && !waiting && !native && (unqueuedAt(unqueuedPDF, pdfUnqueued, sourceSize) || unqueuedAt(unqueuedScanned, scannedUnqueued, sourceSize)) {
					out.Pending += count
					continue
				}
				if waiting && !serving {
					out.Pending += count
				}
				if family, ok := formats[mediaType]; ok && !native && pdfEvidence != "" && noTextLayer != nil {
					checks = append(checks, evidenceCheck{pdfEvidence, family, count, serving, waiting})
				} else if !serving && !waiting {
					out.NoText += count
					families["pdf"] = true
				}
				continue
			}
			if family, ok := formats[mediaType]; ok && !native && !serving {
				out.NoText += count
				families[family] = true
			}
		}
		// Evidence reads use their own queries, so they wait for these rows to close.
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		read := make(map[string][]int)
		unavailable := make(map[string]bool)
		for _, check := range checks {
			pages, ok := read[check.buildID]
			if !ok {
				if len(read) == 16 {
					out.PDFPageCoveragePartial = true
					continue
				}
				pages, err = noTextLayer(ctx, check.buildID)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil {
					unavailable[check.buildID] = true
				}
				read[check.buildID] = pages
			}
			if unavailable[check.buildID] && (check.serving || !check.waiting) {
				out.PDFPageCoverageUnavailable += check.count
			}
			if len(pages) > 0 {
				out.PDFsWithoutText += check.count
				out.PagesWithoutText += len(pages) * check.count
			} else if !check.serving && !check.waiting {
				out.NoText += check.count
				families[check.family] = true
			}
		}
		return nil
	})
	out.Families = slices.DeleteFunc([]string{"pdf", "office", "other"}, func(family string) bool { return !families[family] })
	return out, err
}

// pdfUnqueuedSQL selects a PDF version that a lane has yet to queue; enabled, head, and failed number its parameters.
func pdfUnqueuedSQL(mediaType string, enabled, head, failed int) string {
	return fmt.Sprintf(`CASE WHEN $%d AND %s LIKE 'application/pdf%%'
		 AND NOT EXISTS(SELECT 1 FROM rendition_heads h WHERE h.content_version_id=cv.version_id AND h.profile_fingerprint=$%d)
		 AND NOT EXISTS(SELECT 1 FROM rendition_job_waiters w JOIN rendition_jobs j ON j.job_id=w.job_id WHERE w.content_version_id=cv.version_id AND w.profile_fingerprint=$%d AND (w.state='rejected' OR j.state IN ('failed','operator_required')))
		 THEN cv.version_id ELSE '' END`, enabled, mediaType, head, failed)
}

func unqueuedAt(unqueued func(string, int64) bool, version string, size int64) bool {
	return version != "" && unqueued != nil && unqueued(version, size)
}
