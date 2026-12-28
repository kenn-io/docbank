package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/report"
)

var ErrReportSelectionChanged = errors.New("report selection changed")

var ErrUnknownReportCollection = errors.New("unknown report collection")

const termReportSearchMissing = "missing"

var reportObservationTime = Now

type termReportVersion struct {
	identity           report.Identity
	size               int64
	mimeType           string
	revision           int64
	createdAt          string
	recordedAt         string
	earliestRecordedAt string
	name               string
	hasSourceMetadata  bool
}

// MaterializeTermReportFrame binds every term to one lexical generation and
// one consistent read snapshot. All current-version identities are captured before
// the read fence is released; later edits cannot alter its match bits.
// textBudget owns native bytes only and can close after date extraction.
func (s *Store) MaterializeTermReportFrame(
	ctx context.Context, request report.Request, selection report.CoverageSelection, budget, textBudget report.Budget,
) (report.Frame, error) {
	request, err := report.NormalizeRequest(request)
	if err != nil {
		return report.Frame{}, err
	}
	if budget == nil || textBudget == nil {
		return report.Frame{}, errors.New("missing report budget")
	}
	coverage, err := normalizeCoverageSelection(CoverageSelection{
		Configuration: selection.Configuration, ProfileFingerprint: selection.ProfileFingerprint,
	})
	if err != nil {
		return report.Frame{}, err
	}
	var frame report.Frame
	postgres := s.postgresSchema != ""
	err = s.withLexicalGenerationRead(ctx, func(q metadataQuerier, generation LexicalGeneration) error {
		if coverage.Configuration == "configured" {
			if err := validateSnapshotCoverageProfile(ctx, q, coverage); err != nil {
				return err
			}
		}
		frame = report.Frame{VaultID: s.VaultID(), Request: request, ObservedAt: reportObservationTime().UTC(),
			GenerationKind: "native", CoverageSelection: selection}
		if generation.ID != "" {
			frame.GenerationKind = "rendition"
			frame.GenerationID = generation.ID
		}
		matchProfile := &coverage.ProfileFingerprint
		var legacyProfileFingerprint string
		if generation.ID != "" && request.Profile == "" {
			legacyProfile, err := legacyPlainTextProfile()
			if err != nil {
				return err
			}
			legacyProfileFingerprint = legacyProfile.Fingerprint
			matchProfile = nil
		}
		witnesses, err := reportCollectionWitnesses(ctx, q, request, budget, postgres)
		if err != nil {
			return err
		}
		versions, versionInfo, err := readTermReportMembers(ctx, q, request, witnesses, budget, &frame, postgres)
		if err != nil {
			return err
		}
		if selected := request.SelectedDocuments; selected != nil {
			if len(selected.Documents) != len(frame.Members) {
				return ErrReportSelectionChanged
			}
			// Both lists are in node order. Check availability for the whole set
			// before classifying a wrong hash on an otherwise current version.
			for i, id := range selected.Documents {
				current := frame.Members[i].Identity
				if id.NodeID != current.NodeID || id.VersionID != current.VersionID {
					return ErrReportSelectionChanged
				}
			}
			for i, id := range selected.Documents {
				if id.SHA256 != frame.Members[i].Identity.SHA256 {
					return fmt.Errorf("%w: hash does not match current version", report.ErrInvalidSelection)
				}
			}
		}
		// A named profile reads one text. Otherwise a file's own texts count
		// together, and a sender's supplied text is tested apart from them.
		groups := []*bool{nil}
		if generation.ID != "" && matchProfile == nil {
			var supplied bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM rendition_lexical_generation_builds gb
				JOIN rendition_builds sb ON sb.build_id=gb.build_id
				WHERE gb.generation_id=$1 AND `+suppliedTextBuild(postgres)+`)`, generation.ID).Scan(&supplied); err != nil {
				return err
			}
			if supplied {
				groups = []*bool{new(false), new(true)}
			}
		}
		for row, term := range request.Terms {
			if err := ctx.Err(); err != nil {
				return err
			}
			value := query.Query{V: 1, Text: term.Expression, Syntax: term.Syntax,
				Mode: query.ModeLexical, Sort: query.Sort{Field: string(DocumentCatalogSortName), Direction: "asc"}}
			for i, group := range groups {
				compiled, err := (queryCompiler{supplied: group}).compile(ctx, value, queryResolver{q: q, postgres: postgres})
				if err != nil {
					return fmt.Errorf("term %d: %w", term.Number, err)
				}
				if i == 0 {
					for _, dependency := range compiled.Dependencies {
						frame.Dependencies = append(frame.Dependencies, report.Dependency{
							Kind: string(dependency.Kind), ID: dependency.ID, Revision: dependency.Revision,
						})
					}
				}
				population, err := matchedPopulation(compiled, generation.ID, matchProfile)
				if err != nil {
					return err
				}
				statement, args, err := bindQueryPopulationForBackend(population, coverage, generation.ID, postgres)
				if err != nil {
					return err
				}
				rows, err := q.QueryContext(ctx, `SELECT node_id,content_version_id FROM (`+bindCompiledRead(statement, postgres)+`) report_matches`, args...)
				if err != nil {
					return fmt.Errorf("term %d population: %w", term.Number, err)
				}
				for rows.Next() {
					var nodeID int64
					var versionID string
					if err := rows.Scan(&nodeID, &versionID); err != nil {
						_ = rows.Close() //nolint:sqlclosecheck // Close the cursor immediately on scan failure.
						return err
					}
					if index, exists := versions[nodeID]; exists && frame.Members[index].Identity.VersionID == versionID {
						frame.Members[index].RawMatches[row] = true
					}
				}
				if err := errors.Join(rows.Err(), rows.Close()); err != nil {
					return err
				}
			}
		}
		for i, info := range versionInfo {
			if err := ctx.Err(); err != nil {
				return err
			}
			if info.hasSourceMetadata {
				// ponytail: load one metadata authority at a time; batch if measured
				// metadata-heavy reports outgrow the preparation deadline.
				if err := s.readTermReportDateAuthority(ctx, q, info, budget, &frame); err != nil {
					return fmt.Errorf("document %d date evidence: %w", info.identity.NodeID, err)
				}
			}
			switch generation.ID {
			case "":
				if err := readTermReportNativeText(ctx, q, info, i, budget, textBudget, &frame, postgres); err != nil {
					return fmt.Errorf("document %d native text: %w", info.identity.NodeID, err)
				}
			default:
				if request.Profile == "" {
					if err := readTermReportLegacyPlainText(ctx, q, info, i, legacyProfileFingerprint, generation.ID, budget, textBudget, &frame, postgres); err != nil {
						return fmt.Errorf("document %d native text: %w", info.identity.NodeID, err)
					}
				}
				if err := readTermReportRendition(ctx, q, info, i, matchProfile, generation.ID, budget, &frame, postgres); err != nil {
					return fmt.Errorf("document %d rendition text: %w", info.identity.NodeID, err)
				}
			}
		}
		metadata := budget.Child()
		defer func() { _ = metadata.Close() }()
		records, reachable, err := readTermPackageRecords(ctx, q, metadata, &frame, postgres)
		if err != nil {
			return err
		}
		for _, r := range records {
			if err := r.addDates(ctx, budget, &frame); err != nil {
				return err
			}
		}
		return readTermReportFamilies(ctx, q, budget, &frame, postgres, records, reachable)
	})
	if err != nil {
		return report.Frame{}, err
	}
	return frame, nil
}

func reportCollectionWitnesses(ctx context.Context, q metadataQuerier, request report.Request, budget report.Budget, postgres bool) (map[int64][]report.CollectionWitness, error) {
	result := make(map[int64][]report.CollectionWitness)
	if len(request.CollectionIDs) == 0 {
		return result, nil
	}
	collectionIDs, err := json.Marshal(request.CollectionIDs)
	if err != nil {
		return nil, err
	}
	ids := (metadataJSONDialect{postgres}).arrayValues("$1")
	d := provenanceSQLDialect{postgres: postgres}
	var found int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM ingests
		WHERE NOT (`+d.embedded("source_kind")+`) AND id IN (SELECT value FROM `+ids+`)`,
		string(collectionIDs)).Scan(&found); err != nil {
		return nil, err
	}
	if found != len(request.CollectionIDs) {
		return nil, ErrUnknownReportCollection
	}
	rows, err := q.QueryContext(ctx, `SELECT p.ingest_id,p.node_id,p.identity,p.original_path,
		COALESCE(p.original_mtime,''),COALESCE(p.supersedes,'')
		FROM provenance p JOIN ingests i ON i.id=p.ingest_id JOIN nodes n ON n.id=p.node_id
		WHERE NOT (`+d.embedded("i.source_kind")+`) AND n.kind='file' AND n.trashed_at IS NULL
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
		witness := report.CollectionWitness{
			CollectionID: id, MembershipID: identity, OriginalPath: path,
			OriginalMTime: mtime, Supersedes: supersedes,
		}
		witness.MembershipSHA256 = report.WitnessDigest(nodeID, witness)
		result[nodeID] = append(result[nodeID], witness)
	}
	return result, errors.Join(rows.Err(), rows.Close())
}

func readTermReportMembers(ctx context.Context, q metadataQuerier, request report.Request,
	witnesses map[int64][]report.CollectionWitness, budget report.Budget, frame *report.Frame, postgres bool,
) (map[int64]int, []termReportVersion, error) {
	index := make(map[int64]int)
	versions := make([]termReportVersion, 0)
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
		scope = ` AND n.id IN (SELECT CAST(value AS BIGINT) FROM ` + (metadataJSONDialect{postgres}).arrayValues("$1") + `)`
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
		var version termReportVersion
		if err := rows.Scan(&version.identity.NodeID, &version.identity.VersionID, &version.identity.SHA256,
			&version.size, &version.mimeType, &version.revision, &version.createdAt,
			&version.recordedAt, &version.earliestRecordedAt, &version.name, &version.hasSourceMetadata); err != nil {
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
		member := report.Member{Identity: version.identity,
			Kind:                string(DocumentEventKindForMIMEType(version.mimeType)),
			CollectionWitnesses: witnesses[version.identity.NodeID],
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
		digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s", version.identity.NodeID, basis, date)))
		member.Candidates = []report.DateCandidate{{
			ID: hex.EncodeToString(digest[:]), Document: version.identity,
			Role: role, SourceClass: sourceClass, Raw: date, Value: date,
			Precision: "second", Confidence: "source_asserted", ClaimBasis: basis,
			Locator: report.Locator{EvidenceID: basis, EvidenceSHA256: hex.EncodeToString(digest[:])},
		}}
		index[version.identity.NodeID] = len(frame.Members)
		versions = append(versions, version)
		frame.Members = append(frame.Members, member)
	}
	return index, versions, errors.Join(rows.Err(), rows.Close())
}

func (s *Store) readTermReportDateAuthority(ctx context.Context, q metadataQuerier,
	info termReportVersion, budget report.Budget, frame *report.Frame,
) error {
	target := DocumentEventTarget{ContentVersionID: info.identity.VersionID,
		BlobHash: info.identity.SHA256, MIMEType: info.mimeType, RecordedAt: info.recordedAt,
		NodeID: info.identity.NodeID, Size: info.size}
	snapshot, err := s.loadDocumentEventEvidenceTx(ctx, q, target, true)
	if err != nil {
		return err
	}
	for _, field := range snapshot.Metadata.Fields {
		if field.Sensitive {
			continue
		}
		var raw, normalized, precision, timezone string
		if stamp := field.Value.Timestamp; stamp != nil {
			raw, normalized = stamp.Raw, stamp.Normalized
			precision, timezone = string(stamp.Precision), string(stamp.Timezone)
		} else if field.Value.String != nil && strings.HasSuffix(field.Key, ".raw") {
			raw = *field.Value.String
		} else {
			continue
		}
		if _, err := budget.Reserve(ctx, int64(1024+len(raw)+len(normalized))); err != nil {
			return err
		}
		frame.RawDateFields = append(frame.RawDateFields, report.RawDateField{
			Document: info.identity, Namespace: field.Namespace, SourceField: field.SourceField,
			Key: field.Key, Raw: raw, Normalized: normalized,
			Precision: precision, Timezone: timezone,
			GenerationID:     snapshot.MetadataGeneration.GenerationID,
			GenerationSHA256: snapshot.MetadataGeneration.Checksum,
			InputFingerprint: snapshot.InputsSHA256, ProjectionState: "raw",
		})
	}
	return nil
}

func readTermReportNativeText(ctx context.Context, q metadataQuerier, info termReportVersion,
	index int, budget, textBudget report.Budget, frame *report.Frame, postgres bool,
) error {
	var extractionID, textBytes int64
	var extractor, status string
	err := q.QueryRowContext(ctx, `SELECT e.id,e.extractor,e.status,COALESCE(`+documentCatalogByteLength(postgres, "e.text")+`,0)
		FROM text_searchable_versions sv JOIN extracted_text e
		ON e.blob_hash=$1 WHERE sv.version_id=$2
		ORDER BY e.status='ok' DESC,e.extracted_at DESC,e.extractor DESC LIMIT 1`,
		info.identity.SHA256, info.identity.VersionID).Scan(&extractionID, &extractor, &status, &textBytes)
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
		Kind: "native", Document: info.identity, NodeRevision: info.revision,
		Size: int64(len(bytes)), Native: &report.NativeText{
			Text: bytes, TextSHA256: hex.EncodeToString(digest[:]),
			ExtractorID: extractor, Status: status, SearchableVersionID: info.identity.VersionID,
		},
	})
	frame.Members[index].Coverage.SearchState = report.StateComplete
	return nil
}

// readTermReportLegacyPlainText binds a migrated plain-text document serving in
// generationID under the built-in plain-text/legacy-v1 profile. Those builds
// carry no physical rendition_artifacts blobs; their verified text remains in
// extracted_text and must match the serving build's markdown_checksum.
func readTermReportLegacyPlainText(ctx context.Context, q metadataQuerier, info termReportVersion,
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
		generationID, info.identity.VersionID, profileFingerprint, storedString(postgres, legacyPlainTextProvider),
	).Scan(&attachmentID, &buildID, &sourceHash, &markdownHash)
	if errors.Is(err, sql.ErrNoRows) {
		frame.Members[index].Coverage.SearchState = termReportSearchMissing
		return nil
	}
	if err != nil {
		return err
	}
	if sourceHash != info.identity.SHA256 {
		return ErrRenditionTextUnavailable
	}
	var extractionID, textBytes int64
	var status string
	err = q.QueryRowContext(ctx, `SELECT e.id,e.status,COALESCE(`+documentCatalogByteLength(postgres, "e.text")+`,0)
		FROM text_searchable_versions sv JOIN extracted_text e
		ON e.blob_hash=$1 AND e.extractor=$2 AND e.extractor_version=$3
		WHERE sv.version_id=$4 LIMIT 1`,
		info.identity.SHA256, storedString(postgres, legacyPlainTextExtractor),
		legacyPlainTextExtractorVersion, info.identity.VersionID,
	).Scan(&extractionID, &status, &textBytes)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != ExtractionOK {
		return ErrRenditionTextUnavailable
	}
	if err != nil {
		return err
	}
	if textBytes == 0 {
		empty := sha256.Sum256(nil)
		if hex.EncodeToString(empty[:]) != markdownHash {
			return ErrRenditionTextUnavailable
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
		return ErrRenditionTextUnavailable
	}
	frame.Texts = append(frame.Texts, report.TextBinding{
		Kind: "native", Document: info.identity, NodeRevision: info.revision,
		ProfileFingerprint: profileFingerprint, GenerationID: generationID,
		AttachmentID: attachmentID, BuildID: buildID,
		Size: int64(len(bytes)), Native: &report.NativeText{
			Text: bytes, TextSHA256: textSHA,
			ExtractorID: legacyPlainTextExtractor, Status: status, SearchableVersionID: info.identity.VersionID,
		},
	})
	frame.Members[index].Coverage.SearchState = report.StateComplete
	return nil
}

const maxReportRenditionBytes = 16 << 20

// readTermReportRendition captures the entire authority tuple while the lexical
// generation and metadata snapshot are held. Physical reads later use only this
// immutable artifact hash, never a live rendition head.
func readTermReportRendition(ctx context.Context, q metadataQuerier, info termReportVersion,
	index int, matchProfile *string, generationID string, budget report.Budget, frame *report.Frame, postgres bool,
) error {
	if frame.Members[index].Coverage.SearchState == report.StateComplete {
		return nil
	}
	// Keep SQLite on this version's heads instead of scanning the generation for each document.
	join := orderedSQLiteJoin(postgres)
	query := `SELECT h.profile_fingerprint,h.attachment_id,a.build_id,b.source_sha256,b.markdown_checksum,
 x.artifact_id,x.blob_hash,x.size,x.checksum
 FROM rendition_heads h
		` + join + ` rendition_attachments a ON a.attachment_id=h.attachment_id
			AND a.content_version_id=h.content_version_id AND a.profile_fingerprint=h.profile_fingerprint
		` + join + ` rendition_builds b ON b.build_id=a.build_id AND b.vault_uid=a.vault_uid
		` + join + ` rendition_lexical_generation_builds gb ON gb.build_id=b.build_id AND gb.generation_id=$1
		` + join + ` rendition_artifacts x ON x.build_id=b.build_id AND x.role=$2
		WHERE h.content_version_id=$3`
	args := []any{generationID, catalogArtifactSanitizedMarkdown, info.identity.VersionID}
	if matchProfile != nil {
		query += " AND h.profile_fingerprint=$4"
		args = append(args, *matchProfile)
	} else {
		query += " AND " + renditionHasSearchableTextSQL("b.build_id", postgres)
	}
	query += fmt.Sprintf(" ORDER BY (x.size > %d), x.size DESC, h.profile_fingerprint, x.artifact_id LIMIT 1", maxReportRenditionBytes)
	binding := report.TextBinding{Kind: "rendition", Document: info.identity, NodeRevision: info.revision, GenerationID: generationID, ArtifactRole: catalogArtifactSanitizedMarkdown}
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
	if sourceHash != info.identity.SHA256 || binding.ArtifactSHA256 != markdownHash ||
		binding.ArtifactSHA256 != artifactChecksum || binding.Size < 0 {
		return ErrRenditionTextUnavailable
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
