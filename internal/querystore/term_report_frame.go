package querystore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/docbank/report"
)

var ErrReportSelectionChanged = errors.New("report selection changed")

var ErrUnknownReportCollection = errors.New("unknown report collection")

const termReportSearchMissing = "missing"

var ReportObservationTime = corestore.Now

type TermReportVersion struct {
	Identity           report.Identity
	Size               int64
	MimeType           string
	revision           int64
	createdAt          string
	RecordedAt         string
	earliestRecordedAt string
	name               string
	HasSourceMetadata  bool
}

func ReportCollectionWitnesses(ctx context.Context, q corestore.MetadataQuerier, request report.Request, budget report.Budget, postgres bool) (map[int64][]report.CollectionWitness, error) {
	result := make(map[int64][]report.CollectionWitness)
	if len(request.CollectionIDs) == 0 {
		return result, nil
	}
	collectionIDs, err := json.Marshal(request.CollectionIDs)
	if err != nil {
		return nil, err
	}
	ids := (corestore.MetadataJSONDialect{Postgres: postgres}).ArrayValues("$1")
	d := corestore.ProvenanceSQLDialect{Postgres: postgres}
	var found int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM ingests
		WHERE NOT (`+d.Embedded("source_kind")+`) AND id IN (SELECT value FROM `+ids+`)`,
		string(collectionIDs)).Scan(&found); err != nil {
		return nil, err
	}
	if found != len(request.CollectionIDs) {
		return nil, ErrUnknownReportCollection
	}
	rows, err := q.QueryContext(ctx, `SELECT p.ingest_id,p.node_id,p.identity,p.original_path,
		COALESCE(p.original_mtime,''),COALESCE(p.supersedes,'')
		FROM provenance p JOIN ingests i ON i.id=p.ingest_id JOIN nodes n ON n.id=p.node_id
		WHERE NOT (`+d.Embedded("i.source_kind")+`) AND n.kind='file' AND n.trashed_at IS NULL
		AND p.ingest_id IN (SELECT value FROM `+ids+`)
		AND NOT EXISTS (SELECT 1 FROM provenance later WHERE later.supersedes=p.identity)
		ORDER BY p.node_id,p.ingest_id,p.identity`, string(collectionIDs))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			_ = rows.Close() //nolint:sqlclosecheck // Close the cursor before returning early.
			return nil, err
		}
		var id, identity, path, mtime, supersedes string
		var nodeID int64
		if err := rows.Scan(&id, &nodeID, &identity, &path, &mtime, &supersedes); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if len(result) > 50000 {
			_ = rows.Close()
			return nil, fmt.Errorf("%w: report scope exceeds member limit", report.ErrReportLimit)
		}
		if _, err := budget.Reserve(ctx, int64(512+len(path)+len(mtime))); err != nil {
			_ = rows.Close()
			return nil, err
		}
		// Older imports may have retained the full download URL.
		if u, err := url.Parse(path); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
			path = vaultrecord.SourceURL(*u)
		}
		witness := report.CollectionWitness{
			CollectionID: id, MembershipID: identity, OriginalPath: path,
			OriginalMTime: mtime, Supersedes: supersedes,
		}
		witness.MembershipSHA256 = report.WitnessDigest(nodeID, witness)
		result[nodeID] = append(result[nodeID], witness)
	}
	return result, errors.Join(rows.Err(), rows.Close())
}

func ReadTermReportMembers(ctx context.Context, q corestore.MetadataQuerier, request report.Request,
	witnesses map[int64][]report.CollectionWitness, budget report.Budget, frame *report.Frame, postgres bool,
) (map[int64]int, []TermReportVersion, error) {
	index := make(map[int64]int)
	versions := make([]TermReportVersion, 0)
	var scope string
	var args []any
	if !request.AllDocuments {
		nodeIDs := make([]int64, 0, len(witnesses))
		if request.SelectedDocuments != nil {
			for _, id := range request.SelectedDocuments.Documents {
				nodeIDs = append(nodeIDs, id.NodeID)
			}
		} else {
			for nodeID := range witnesses {
				nodeIDs = append(nodeIDs, nodeID)
			}
		}
		encoded, err := json.Marshal(nodeIDs)
		if err != nil {
			return nil, nil, err
		}
		scope = ` AND n.id IN (SELECT CAST(value AS BIGINT) FROM ` + (corestore.MetadataJSONDialect{Postgres: postgres}).ArrayValues("$1") + `)`
		args = append(args, string(encoded))
	}
	rows, err := q.QueryContext(ctx, `SELECT n.id,cv.version_id,cv.blob_hash,cv.size,COALESCE(cv.mime_type,''),
		n.revision,n.created_at,cv.recorded_at,
		(SELECT MIN(old.recorded_at) FROM content_versions old WHERE old.node_id=n.id),n.name,
		EXISTS(SELECT 1 FROM source_metadata_heads h WHERE h.source_sha256=cv.blob_hash)
		FROM nodes n JOIN content_versions cv ON cv.node_id=n.id AND cv.version_id=n.current_version_id
		WHERE n.kind='file' AND n.trashed_at IS NULL`+scope+` ORDER BY n.id`, args...)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			_ = rows.Close() //nolint:sqlclosecheck // Close the cursor before returning early.
			return nil, nil, err
		}
		var version TermReportVersion
		if err := rows.Scan(&version.Identity.NodeID, &version.Identity.VersionID, &version.Identity.SHA256,
			&version.Size, &version.MimeType, &version.revision, &version.createdAt,
			&version.RecordedAt, &version.earliestRecordedAt, &version.name, &version.HasSourceMetadata); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		if len(frame.Members) == 50000 {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("%w: report scope exceeds member limit", report.ErrReportLimit)
		}
		if _, err := budget.Reserve(ctx, int64(2048+len(version.name)+len(request.Terms))); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		member := report.Member{Identity: version.Identity,
			Kind:                string(DocumentEventKindForMIMEType(version.MimeType)),
			CollectionWitnesses: witnesses[version.Identity.NodeID],
			RawMatches:          make([]bool, len(request.Terms)),
			Coverage:            report.MemberCoverage{SearchState: termReportSearchMissing, DateEvidenceState: report.StateComplete, FamilyState: report.StateComplete},
		}
		date := version.createdAt
		basis := "node_created_at"
		role, sourceClass := "imported", "vault_addition"
		if date == "" {
			date = version.earliestRecordedAt
			basis = "earliest_retained_observation"
			role, sourceClass = "vault_recorded", "vault_observation"
		}
		digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s", version.Identity.NodeID, basis, date)))
		member.Candidates = []report.DateCandidate{{
			ID: hex.EncodeToString(digest[:]), Document: version.Identity,
			Role: role, SourceClass: sourceClass, Raw: date, Value: date,
			Precision: "second", Confidence: "source_asserted", ClaimBasis: basis,
			Locator: report.Locator{EvidenceID: basis, EvidenceSHA256: hex.EncodeToString(digest[:])},
		}}
		index[version.Identity.NodeID] = len(frame.Members)
		versions = append(versions, version)
		frame.Members = append(frame.Members, member)
	}
	return index, versions, errors.Join(rows.Err(), rows.Close())
}

func ReadTermReportNativeText(ctx context.Context, q corestore.MetadataQuerier, info TermReportVersion,
	index int, budget, textBudget report.Budget, frame *report.Frame, postgres bool,
) error {
	var extractionID, textBytes int64
	var extractor, status string
	err := q.QueryRowContext(ctx, `SELECT e.id,e.extractor,e.status,COALESCE(`+documentCatalogByteLength(postgres, "e.text")+`,0)
		FROM text_searchable_versions sv JOIN extracted_text e
		ON e.blob_hash=$1 WHERE sv.version_id=$2
		ORDER BY e.status='ok' DESC,e.extracted_at DESC,e.extractor DESC LIMIT 1`,
		info.Identity.SHA256, info.Identity.VersionID).Scan(&extractionID, &extractor, &status, &textBytes)
	if errors.Is(err, sql.ErrNoRows) {
		frame.Members[index].Coverage.SearchState = termReportSearchMissing
		return nil
	}
	if err != nil {
		return err
	}
	if status != "ok" || textBytes == 0 {
		frame.Members[index].Coverage.SearchState = termReportSearchMissing
		return nil
	}
	if textBytes > 16<<20 {
		return fmt.Errorf("%w: native text exceeds per-document report limit", report.ErrReportLimit)
	}
	if _, err := budget.Reserve(ctx, 1024); err != nil {
		return err
	}
	if _, err := textBudget.Reserve(ctx, textBytes); err != nil {
		return err
	}
	// The enclosing read snapshot keeps this row fixed between the size check
	// and payload read. Reserve before asking the driver to allocate the text.
	var text string
	if err := q.QueryRowContext(ctx, `SELECT text FROM extracted_text WHERE id=$1`, extractionID).Scan(&text); err != nil {
		return err
	}
	bytes := []byte(text)
	digest := sha256.Sum256(bytes)
	frame.Texts = append(frame.Texts, report.TextBinding{
		Kind: "native", Document: info.Identity, NodeRevision: info.revision,
		Size: int64(len(bytes)), Native: &report.NativeText{
			Text: bytes, TextSHA256: hex.EncodeToString(digest[:]),
			ExtractorID: extractor, Status: status, SearchableVersionID: info.Identity.VersionID,
		},
	})
	frame.Members[index].Coverage.SearchState = report.StateComplete
	return nil
}

// ReadTermReportLegacyPlainText binds a migrated plain-text document serving in
// generationID under the built-in plain-text/legacy-v1 profile. Those builds
// carry no physical rendition_artifacts blobs; their verified text remains in
// extracted_text and must match the serving build's markdown_checksum.
func ReadTermReportLegacyPlainText(ctx context.Context, q corestore.MetadataQuerier, info TermReportVersion,
	index int, profileFingerprint, generationID string, budget, textBudget report.Budget, frame *report.Frame, postgres bool,
) error {
	var attachmentID, buildID, sourceHash, markdownHash string
	err := q.QueryRowContext(ctx, `SELECT h.attachment_id,a.build_id,b.source_sha256,b.markdown_checksum
		FROM rendition_heads h
		JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
			AND a.content_version_id=h.content_version_id AND a.profile_fingerprint=h.profile_fingerprint
		JOIN rendition_builds b ON b.build_id=a.build_id AND b.vault_uid=a.vault_uid
		JOIN rendition_lexical_generation_builds gb ON gb.build_id=b.build_id AND gb.generation_id=$1
		WHERE h.content_version_id=$2 AND h.profile_fingerprint=$3 AND b.provider_operation_id=$4
		LIMIT 1`,
		generationID, info.Identity.VersionID, profileFingerprint, corestore.StoredString(postgres, processingstore.LegacyPlainTextProvider),
	).Scan(&attachmentID, &buildID, &sourceHash, &markdownHash)
	if errors.Is(err, sql.ErrNoRows) {
		frame.Members[index].Coverage.SearchState = termReportSearchMissing
		return nil
	}
	if err != nil {
		return err
	}
	if sourceHash != info.Identity.SHA256 {
		return processingstore.ErrRenditionTextUnavailable
	}
	var extractionID, textBytes int64
	var status string
	err = q.QueryRowContext(ctx, `SELECT e.id,e.status,COALESCE(`+documentCatalogByteLength(postgres, "e.text")+`,0)
		FROM text_searchable_versions sv JOIN extracted_text e
		ON e.blob_hash=$1 AND e.extractor=$2 AND e.extractor_version=$3
		WHERE sv.version_id=$4 LIMIT 1`,
		info.Identity.SHA256, corestore.StoredString(postgres, processingstore.LegacyPlainTextExtractor),
		processingstore.LegacyPlainTextExtractorVersion, info.Identity.VersionID,
	).Scan(&extractionID, &status, &textBytes)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != processingstore.ExtractionOK {
		return processingstore.ErrRenditionTextUnavailable
	}
	if err != nil {
		return err
	}
	if textBytes == 0 {
		empty := sha256.Sum256(nil)
		if hex.EncodeToString(empty[:]) != markdownHash {
			return processingstore.ErrRenditionTextUnavailable
		}
		frame.Members[index].Coverage.SearchState = termReportSearchMissing
		return nil
	}
	if textBytes > 16<<20 {
		return fmt.Errorf("%w: native text exceeds per-document report limit", report.ErrReportLimit)
	}
	if _, err := budget.Reserve(ctx, 1024); err != nil {
		return err
	}
	if _, err := textBudget.Reserve(ctx, textBytes); err != nil {
		return err
	}
	var text string
	if err := q.QueryRowContext(ctx, `SELECT text FROM extracted_text WHERE id=$1`, extractionID).Scan(&text); err != nil {
		return err
	}
	bytes := []byte(text)
	digest := sha256.Sum256(bytes)
	textSHA := hex.EncodeToString(digest[:])
	if textSHA != markdownHash {
		return processingstore.ErrRenditionTextUnavailable
	}
	frame.Texts = append(frame.Texts, report.TextBinding{
		Kind: "native", Document: info.Identity, NodeRevision: info.revision,
		ProfileFingerprint: profileFingerprint, GenerationID: generationID,
		AttachmentID: attachmentID, BuildID: buildID,
		Size: int64(len(bytes)), Native: &report.NativeText{
			Text: bytes, TextSHA256: textSHA,
			ExtractorID: processingstore.LegacyPlainTextExtractor, Status: status, SearchableVersionID: info.Identity.VersionID,
		},
	})
	frame.Members[index].Coverage.SearchState = report.StateComplete
	return nil
}

const maxReportRenditionBytes = 16 << 20

// ReadTermReportRendition captures the entire authority tuple while the lexical
// generation and metadata snapshot are held. Physical reads later use only this
// immutable artifact hash, never a live rendition head.
func ReadTermReportRendition(ctx context.Context, q corestore.MetadataQuerier, info TermReportVersion,
	index int, matchProfile *string, generationID string, budget report.Budget, frame *report.Frame, postgres bool,
) error {
	if frame.Members[index].Coverage.SearchState == report.StateComplete {
		return nil
	}
	// Keep SQLite on this version's heads instead of scanning the generation for each document.
	join := photostore.OrderedSQLiteJoin(postgres)
	query := `SELECT h.profile_fingerprint,h.attachment_id,a.build_id,b.source_sha256,b.markdown_checksum,
 x.artifact_id,x.blob_hash,x.size,x.checksum
 FROM rendition_heads h
		` + join + ` rendition_attachments a ON a.attachment_id=h.attachment_id
			AND a.content_version_id=h.content_version_id AND a.profile_fingerprint=h.profile_fingerprint
		` + join + ` rendition_builds b ON b.build_id=a.build_id AND b.vault_uid=a.vault_uid
		` + join + ` rendition_lexical_generation_builds gb ON gb.build_id=b.build_id AND gb.generation_id=$1
		` + join + ` rendition_artifacts x ON x.build_id=b.build_id AND x.role=$2
		WHERE h.content_version_id=$3`
	args := []any{generationID, processingstore.CatalogArtifactSanitizedMarkdown, info.Identity.VersionID}
	if matchProfile != nil {
		query += " AND h.profile_fingerprint=$4"
		args = append(args, *matchProfile)
	} else {
		query += " AND " + photostore.RenditionHasSearchableTextSQL("b.build_id", postgres)
	}
	query += fmt.Sprintf(" ORDER BY (x.size > %d), x.size DESC, h.profile_fingerprint, x.artifact_id LIMIT 1", maxReportRenditionBytes)
	binding := report.TextBinding{Kind: "rendition", Document: info.Identity, NodeRevision: info.revision, GenerationID: generationID, ArtifactRole: processingstore.CatalogArtifactSanitizedMarkdown}
	var sourceHash, markdownHash, artifactChecksum string
	err := q.QueryRowContext(ctx, query, args...).Scan(&binding.ProfileFingerprint,
		&binding.AttachmentID, &binding.BuildID, &sourceHash, &markdownHash,
		&binding.ArtifactID, &binding.ArtifactSHA256, &binding.Size, &artifactChecksum)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if sourceHash != info.Identity.SHA256 || binding.ArtifactSHA256 != markdownHash ||
		binding.ArtifactSHA256 != artifactChecksum || binding.Size < 0 {
		return processingstore.ErrRenditionTextUnavailable
	}
	if binding.Size > maxReportRenditionBytes {
		// Without a named profile, one huge document must not fail the report.
		// Its terms still match; the text stays missing because dates can't be read from it.
		if matchProfile == nil {
			return nil
		}
		return fmt.Errorf("%w: rendition text exceeds per-document report limit", report.ErrReportLimit)
	}
	if _, err := budget.Reserve(ctx, 1024); err != nil {
		return err
	}
	binding.RenditionID = binding.ArtifactID
	frame.Texts = append(frame.Texts, binding)
	frame.Members[index].Coverage.SearchState = report.StateComplete
	return nil
}
