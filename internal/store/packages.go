package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/loadfile"
)

const (
	MaxSnapshotMembers = 100_000
	MaxSnapshotPages   = 1_000_000
	maxInlineSnapshot  = 64 << 10
)

var ErrPackageConflict = errors.New("package_conflict: package request conflicts with recorded authority")

var ErrPackageRetained = errors.New("package_retained: package authority retains this content version")

// CollectionSnapshotRepresentation freezes one verified role of an occurrence.
type CollectionSnapshotRepresentation struct {
	OccurrenceID        string `json:"occurrence_id"`
	Role                string `json:"role"`
	Ordinal             int    `json:"ordinal"`
	Status              string `json:"status"`
	TextAuthority       string `json:"text_authority"`
	ContentVersionID    string `json:"content_version_id"`
	BlobSHA256          string `json:"blob_sha256"`
	MediaType           string `json:"media_type"`
	Size                int64  `json:"size"`
	PageNumber          int    `json:"page_number"`
	VerifiedPageCount   int    `json:"verified_page_count"`
	RecipeSHA256        string `json:"recipe_sha256"`
	RenditionBuildID    string `json:"rendition_build_id"`
	LexicalGenerationID string `json:"lexical_generation_id"`
}

// CollectionSnapshotMember is durable package membership. Query snapshots use
// a separate SnapshotMember projection and have a different lifetime.
type CollectionSnapshotMember struct {
	Ordinal             int                                `json:"ordinal"`
	OccurrenceID        string                             `json:"occurrence_id"`
	NodeID              int64                              `json:"node_id"`
	ContentVersionID    string                             `json:"content_version_id"`
	BlobSHA256          string                             `json:"blob_sha256"`
	Size                int64                              `json:"size"`
	FamilyID            string                             `json:"family_id"`
	ParentOccurrenceID  string                             `json:"parent_occurrence_id"`
	FamilyOrder         int                                `json:"family_order"`
	DisplayName         string                             `json:"display_name"`
	FrozenFieldsJSON    string                             `json:"frozen_fields_json"`
	DocumentKind        string                             `json:"document_kind"`
	SelectedSourcePages []int                              `json:"selected_source_pages"`
	SelectedPDFSHA256   string                             `json:"selected_pdf_sha256"`
	SourcePageCount     int                                `json:"source_page_count"`
	SourceCollectionIDs []string                           `json:"source_collection_ids"`
	Representations     []CollectionSnapshotRepresentation `json:"representations"`
}

type SnapshotSealRequest struct {
	SnapshotID          string                     `json:"snapshot_id"`
	PredecessorID       string                     `json:"predecessor_id"`
	SourceCollectionIDs []string                   `json:"source_collection_ids"`
	Members             []CollectionSnapshotMember `json:"members"`
}

// CollectionSnapshot is the immutable header of a sealed package selection.
type CollectionSnapshot struct {
	SnapshotID          string   `json:"snapshot_id"`
	PredecessorID       string   `json:"predecessor_id"`
	SourceCollectionIDs []string `json:"source_collection_ids"`
	MemberHash          string   `json:"member_hash"`
	ManifestSHA256      string   `json:"manifest_sha256"`
	Checksum            string   `json:"checksum"`
	SealedAt            string   `json:"sealed_at"`
	MemberCount         int      `json:"member_count"`
	PageCount           int      `json:"page_count"`
}

func collectionSnapshotMemberHash(members []CollectionSnapshotMember) (string, error) {
	byNode := make(map[int64]string, len(members))
	for _, member := range members {
		if member.NodeID <= 0 || validateUUIDv4(member.ContentVersionID) != nil {
			return "", ErrPackageConflict
		}
		if version, ok := byNode[member.NodeID]; ok && version != member.ContentVersionID {
			return "", ErrPackageConflict
		}
		byNode[member.NodeID] = member.ContentVersionID
	}
	ids := make([]int64, 0, len(byNode))
	for id := range byNode {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	digest := sha256.New()
	for _, id := range ids {
		_, _ = fmt.Fprintf(digest, "%d:%s\n", id, byNode[id])
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func snapshotRowChecksum(snapshot CollectionSnapshot) (string, []byte, error) {
	snapshot.Checksum = ""
	encoded, err := canonical.Marshal(snapshot)
	if err != nil {
		return "", nil, err
	}
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:]), encoded, nil
}

func snapshotRowBytes(value any) ([]byte, string, error) {
	encoded, err := canonical.Marshal(value)
	if err != nil {
		return nil, "", err
	}
	hash := sha256.Sum256(encoded)
	return encoded, hex.EncodeToString(hash[:]), nil
}

func normalizeSnapshotMember(value CollectionSnapshotMember, ordinal int) (CollectionSnapshotMember, error) {
	member := &value
	member.Representations = slices.Clone(member.Representations)
	if member.SourceCollectionIDs != nil {
		member.SourceCollectionIDs = slices.Clone(member.SourceCollectionIDs)
	}
	slices.Sort(member.SourceCollectionIDs)
	member.SourceCollectionIDs = slices.Compact(member.SourceCollectionIDs)
	for _, id := range member.SourceCollectionIDs {
		if validateUUIDv4(id) != nil {
			return CollectionSnapshotMember{}, ErrPackageConflict
		}
	}
	if member.Ordinal != ordinal || member.OccurrenceID == "" || member.FamilyID == "" || member.FamilyOrder < 0 || member.DocumentKind == "" ||
		!canonical.IsSHA256Hex(member.BlobSHA256) || member.Size < 0 {
		return CollectionSnapshotMember{}, ErrPackageConflict
	}
	if member.SourcePageCount > 0 && member.SelectedSourcePages == nil {
		if member.SourcePageCount > MaxSnapshotPages {
			return CollectionSnapshotMember{}, ErrPackageConflict
		}
		member.SelectedSourcePages = make([]int, member.SourcePageCount)
		for page := range member.SelectedSourcePages {
			member.SelectedSourcePages[page] = page + 1
		}
	}
	if member.SelectedSourcePages != nil {
		member.SelectedSourcePages = slices.Clone(member.SelectedSourcePages)
		if len(member.SelectedSourcePages) == 0 || member.SourcePageCount <= 0 ||
			!canonical.IsSHA256Hex(member.SelectedPDFSHA256) {
			return CollectionSnapshotMember{}, ErrPackageConflict
		}
		for pageIndex, page := range member.SelectedSourcePages {
			if page < 1 || page > member.SourcePageCount ||
				pageIndex > 0 && page <= member.SelectedSourcePages[pageIndex-1] {
				return CollectionSnapshotMember{}, ErrPackageConflict
			}
		}
	} else if member.SourcePageCount != 0 || member.SelectedPDFSHA256 != "" {
		return CollectionSnapshotMember{}, ErrPackageConflict
	}
	roles := make(map[string]bool, len(member.Representations))
	slices.SortFunc(member.Representations, func(left, right CollectionSnapshotRepresentation) int {
		if order := strings.Compare(left.Role, right.Role); order != 0 {
			return order
		}
		if left.Ordinal < right.Ordinal {
			return -1
		}
		if left.Ordinal > right.Ordinal {
			return 1
		}
		return 0
	})
	for j := range member.Representations {
		rep := &member.Representations[j]
		if rep.OccurrenceID != member.OccurrenceID || rep.Role == "" || rep.Ordinal < 0 ||
			!slices.Contains([]string{roleAvailable, "missing", "omitted", mediaCoverageUnavailable}, rep.Status) ||
			!slices.Contains([]string{"supplied", "ocr", "ordinary", "none"}, rep.TextAuthority) {
			return CollectionSnapshotMember{}, ErrPackageConflict
		}
		roleKey := fmt.Sprintf("%s/%d", rep.Role, rep.Ordinal)
		if roles[roleKey] {
			return CollectionSnapshotMember{}, ErrPackageConflict
		}
		roles[roleKey] = true
		if rep.Status == roleAvailable && (!canonical.IsSHA256Hex(rep.BlobSHA256) || rep.Size < 0) {
			return CollectionSnapshotMember{}, ErrPackageConflict
		}
	}
	return value, nil
}

func normalizeSnapshotRequest(request SnapshotSealRequest) (SnapshotSealRequest, error) {
	if validateUUIDv4(request.SnapshotID) != nil || len(request.Members) == 0 || len(request.Members) > MaxSnapshotMembers || len(request.SourceCollectionIDs) > 64 {
		return request, ErrPackageConflict
	}
	if request.PredecessorID != "" && validateUUIDv4(request.PredecessorID) != nil {
		return request, ErrPackageConflict
	}
	request.SourceCollectionIDs = append([]string{}, request.SourceCollectionIDs...)
	slices.Sort(request.SourceCollectionIDs)
	request.SourceCollectionIDs = slices.Compact(request.SourceCollectionIDs)
	for _, id := range request.SourceCollectionIDs {
		if validateUUIDv4(id) != nil {
			return request, ErrPackageConflict
		}
	}
	request.Members = slices.Clone(request.Members)
	seen := make(map[string]bool, len(request.Members))
	seenNodes := make(map[int64]bool, len(request.Members))
	for i, member := range request.Members {
		normalized, err := normalizeSnapshotMember(member, i+1)
		if err == nil && len(normalized.SourceCollectionIDs) == 0 && len(request.SourceCollectionIDs) == 1 {
			normalized.SourceCollectionIDs = slices.Clone(request.SourceCollectionIDs)
		}
		if err != nil || seen[normalized.OccurrenceID] || seenNodes[normalized.NodeID] ||
			len(request.SourceCollectionIDs) == 0 && len(normalized.SourceCollectionIDs) != 0 ||
			len(request.SourceCollectionIDs) != 0 && (len(normalized.SourceCollectionIDs) == 0 ||
				!sourceIDsContained(request.SourceCollectionIDs, normalized.SourceCollectionIDs)) {
			return request, ErrPackageConflict
		}
		request.Members[i] = normalized
		seen[normalized.OccurrenceID] = true
		seenNodes[normalized.NodeID] = true
	}
	parents := make(map[string]string, len(request.Members))
	families := make(map[string]string, len(request.Members))
	for _, member := range request.Members {
		parents[member.OccurrenceID] = member.ParentOccurrenceID
		families[member.OccurrenceID] = member.FamilyID
	}
	if !validSnapshotFamilyGraph(parents, families) {
		return request, ErrPackageConflict
	}
	return request, nil
}

func sourceIDsContained(snapshotIDs, memberIDs []string) bool {
	for _, id := range memberIDs {
		if _, found := slices.BinarySearch(snapshotIDs, id); !found {
			return false
		}
	}
	return true
}

// SealCollectionSnapshot freezes exact content and origin before an import or
// export worker starts. Replaying the same ID with different contents fails.
func (s *Store) SealCollectionSnapshot(ctx context.Context, request SnapshotSealRequest) (result CollectionSnapshot, err error) {
	err = s.withLogicalTx(ctx, func(tx *sql.Tx) error {
		result, err = s.sealCollectionSnapshotTx(ctx, tx, request)
		return err
	})
	return result, err
}

func (s *Store) sealCollectionSnapshotTx(ctx context.Context, tx *sql.Tx, request SnapshotSealRequest) (CollectionSnapshot, error) {
	request, err := normalizeSnapshotRequest(request)
	if err != nil {
		return CollectionSnapshot{}, err
	}
	manifest, err := canonical.Marshal(struct {
		SourceCollectionIDs []string                   `json:"source_collection_ids"`
		Members             []CollectionSnapshotMember `json:"members"`
	}{request.SourceCollectionIDs, request.Members})
	if err != nil {
		return CollectionSnapshot{}, err
	}
	if len(manifest) > maxInlineSnapshot {
		return CollectionSnapshot{}, ErrPackageConflict
	}
	manifestHash := sha256.Sum256(manifest)
	memberHash, err := collectionSnapshotMemberHash(request.Members)
	if err != nil {
		return CollectionSnapshot{}, err
	}
	pageCount := 0
	for _, member := range request.Members {
		if member.SelectedSourcePages != nil {
			pageCount += len(member.SelectedSourcePages)
		} else {
			for _, rep := range member.Representations {
				if rep.Role == "page_image" && rep.Status == roleAvailable {
					pageCount++
				}
			}
		}
		if pageCount > MaxSnapshotPages {
			return CollectionSnapshot{}, ErrPackageConflict
		}
	}
	result := CollectionSnapshot{
		SnapshotID: request.SnapshotID, PredecessorID: request.PredecessorID,
		SourceCollectionIDs: request.SourceCollectionIDs, MemberCount: len(request.Members),
		PageCount: pageCount, MemberHash: memberHash,
		ManifestSHA256: hex.EncodeToString(manifestHash[:]), SealedAt: nowRFC3339(),
	}
	result.Checksum, _, err = snapshotRowChecksum(result)
	if err != nil {
		return CollectionSnapshot{}, err
	}
	err = func() error {
		existing, loadErr := loadCollectionSnapshotTx(ctx, tx, request.SnapshotID)
		if loadErr == nil {
			if existing.ManifestSHA256 != result.ManifestSHA256 || existing.PredecessorID != result.PredecessorID {
				return ErrPackageConflict
			}
			result = existing
			return nil
		}
		if !errors.Is(loadErr, ErrNotFound) {
			return loadErr
		}
		if err := validateSnapshotMembersTx(ctx, tx, request, s.postgresSchema != ""); err != nil {
			return err
		}
		return insertCollectionSnapshotTx(ctx, tx, s.vaultID, result, request.Members, s.postgresSchema != "")
	}()
	return result, err
}

// snapshotContentCheck names the retained content that one member or
// representation claims. Position is the member's index in its batch.
type snapshotContentCheck struct {
	Position   int    `json:"position"`
	VersionID  string `json:"version_id"`
	NodeID     int64  `json:"node_id"`
	BlobSHA256 string `json:"blob_sha256"`
	Size       int64  `json:"size"`
}

// firstSnapshotMismatch returns the position of the first member with a check
// that mismatch selects, or -1 when every check matches.
func firstSnapshotMismatch(ctx context.Context, tx metadataQuerier, checks []snapshotContentCheck, joins, mismatch string, postgres bool) (int, error) {
	if len(checks) == 0 {
		return -1, nil
	}
	encoded, err := json.Marshal(checks)
	if err != nil {
		return 0, err
	}
	requested := metadataJSONDialect{postgres: postgres}.recordRows("$1", "r",
		"position bigint", "version_id text", "node_id bigint", "blob_sha256 text", "size bigint")
	var position int
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(r.position),-1) FROM `+requested+` `+joins+` WHERE `+mismatch, string(encoded)).Scan(&position)
	return position, err
}

// snapshotPageDocuments returns which of the members' versions have a stored
// page document.
func snapshotPageDocuments(ctx context.Context, tx metadataQuerier, members []CollectionSnapshotMember, postgres bool) (map[string]bool, error) {
	var versions []string
	for _, member := range members {
		if member.SourcePageCount > 0 {
			versions = append(versions, member.ContentVersionID)
		}
	}
	stored := make(map[string]bool)
	if len(versions) == 0 {
		return stored, nil
	}
	encoded, err := json.Marshal(versions)
	if err != nil {
		return nil, err
	}
	keys, err := pageMetadataKeys(ctx, tx, `SELECT version_id FROM page_documents WHERE version_id IN (SELECT value FROM `+
		metadataJSONDialect{postgres: postgres}.arrayValues("$1")+`)`, string(encoded))
	if err != nil {
		return nil, err
	}
	for _, version := range keys {
		stored[version] = true
	}
	return stored, nil
}

func validateSnapshotMembersTx(ctx context.Context, tx metadataQuerier, request SnapshotSealRequest, postgres bool) error {
	versions := make([]snapshotContentCheck, len(request.Members))
	var representations []snapshotContentCheck
	for i, member := range request.Members {
		versions[i] = snapshotContentCheck{Position: i, VersionID: member.ContentVersionID,
			NodeID: member.NodeID, BlobSHA256: member.BlobSHA256, Size: member.Size}
		for _, rep := range member.Representations {
			if rep.Status != roleAvailable {
				continue
			}
			version := rep.ContentVersionID
			if version != "" && validateUUIDv4(version) != nil {
				// Matches no version. PostgreSQL rejects JSON text that holds a NUL.
				version = "malformed"
			}
			representations = append(representations, snapshotContentCheck{Position: i,
				VersionID: version, BlobSHA256: rep.BlobSHA256, Size: rep.Size})
		}
	}
	badVersion, err := firstSnapshotMismatch(ctx, tx, versions,
		`LEFT JOIN content_versions v ON v.version_id=r.version_id`,
		`v.version_id IS NULL OR v.node_id<>r.node_id OR v.blob_hash<>r.blob_sha256 OR v.size<>r.size`, postgres)
	if err != nil {
		return err
	}
	badRepresentation, err := firstSnapshotMismatch(ctx, tx, representations,
		`LEFT JOIN blobs b ON b.hash=r.blob_sha256 LEFT JOIN content_versions v ON v.version_id=r.version_id`,
		`b.hash IS NULL OR b.size<>r.size OR (r.version_id<>'' AND v.version_id IS NULL)`, postgres)
	if err != nil {
		return err
	}
	pageDocuments, err := snapshotPageDocuments(ctx, tx, request.Members, postgres)
	if err != nil {
		return err
	}
	// Page checks return their own errors, so report the first failure in
	// member order: content version, then pages, then representations.
	for i, member := range request.Members {
		if i == badVersion {
			return ErrPackageConflict
		}
		if member.SourcePageCount > 0 {
			pageDocument, pageErr := document.PageDocumentV1{}, ErrNotFound
			if pageDocuments[member.ContentVersionID] {
				pageDocument, pageErr = loadPageDocument(ctx, tx, member.ContentVersionID)
			}
			if errors.Is(pageErr, ErrNotFound) && snapshotPDFRepresentationValid(member) {
				pageErr = nil
			}
			if pageErr != nil {
				return pageErr
			}
			if pageDocument.PageCount != 0 && (pageDocument.PageCount != member.SourcePageCount ||
				pageDocument.Source.SHA256 != member.SelectedPDFSHA256 ||
				pageDocument.Source.Size != member.Size) {
				return ErrPackageConflict
			}
		}
		if i == badRepresentation {
			return ErrPackageConflict
		}
	}
	if len(request.SourceCollectionIDs) == 0 {
		return nil
	}
	matched := make(map[string]bool, len(request.SourceCollectionIDs))
	if err := matchSnapshotSourcesBatch(ctx, tx, request.SourceCollectionIDs, matched, request.Members, postgres); err != nil {
		return err
	}
	for _, id := range request.SourceCollectionIDs {
		if !matched[id] {
			return ErrPackageConflict
		}
	}
	return nil
}

func snapshotPDFRepresentationValid(member CollectionSnapshotMember) bool {
	for _, rep := range member.Representations {
		if rep.Status == roleAvailable && (rep.Role == "produced_pdf" || rep.Role == "native") &&
			rep.ContentVersionID == member.ContentVersionID && rep.BlobSHA256 == member.SelectedPDFSHA256 &&
			rep.Size == member.Size && rep.MediaType == "application/pdf" &&
			rep.VerifiedPageCount == member.SourcePageCount {
			return true
		}
	}
	return false
}

func insertCollectionSnapshotTx(ctx context.Context, tx *sql.Tx, vaultID string, snapshot CollectionSnapshot, members []CollectionSnapshotMember, postgres bool) error {
	if err := insertCollectionSnapshotHeaderTx(ctx, tx, vaultID, snapshot); err != nil {
		return err
	}
	return insertCollectionSnapshotMembersTx(ctx, tx, snapshot.SnapshotID, members, postgres)
}

func insertCollectionSnapshotHeaderTx(ctx context.Context, tx *sql.Tx, vaultID string, snapshot CollectionSnapshot) error {
	_, header, err := snapshotRowChecksum(snapshot)
	if err != nil {
		return err
	}
	sourceJSON, err := canonical.Marshal(snapshot.SourceCollectionIDs)
	if err != nil {
		return err
	}
	var predecessor any
	if snapshot.PredecessorID != "" {
		predecessor = snapshot.PredecessorID
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO collection_snapshots(
		snapshot_id,vault_uid,predecessor_id,source_collection_ids_json,
		member_count,page_count,member_hash,manifest_sha256,canonical_json,checksum,sealed_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, snapshot.SnapshotID, vaultID, predecessor,
		sourceJSON, snapshot.MemberCount, snapshot.PageCount, snapshot.MemberHash,
		snapshot.ManifestSHA256, header, snapshot.Checksum, snapshot.SealedAt)
	if err != nil {
		return err
	}
	return nil
}

func insertCollectionSnapshotMembersTx(ctx context.Context, tx *sql.Tx, snapshotID string, members []CollectionSnapshotMember, postgres bool) error {
	for _, member := range members {
		representations := member.Representations
		member.Representations = nil
		encoded, checksum, err := snapshotRowBytes(member)
		if err != nil {
			return err
		}
		selectedJSON, err := canonical.Marshal(member.SelectedSourcePages)
		if err != nil {
			return err
		}
		var selected any
		if member.SelectedSourcePages != nil {
			selected = selectedJSON
		}
		err = insertSnapshotMemberTx(ctx, tx, snapshotID, member, selected, encoded, checksum, postgres)
		if err != nil {
			return err
		}
		for _, rep := range representations {
			encoded, checksum, err := snapshotRowBytes(rep)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO collection_snapshot_representations(
				snapshot_id,occurrence_id,role,ordinal,status,text_authority,content_version_id,
				blob_sha256,size,media_type,page_number,verified_page_count,rendition_build_id,
				lexical_generation_id,recipe_sha256,canonical_json,checksum
			) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`, snapshotID, storedString(postgres, rep.OccurrenceID),
				storedString(postgres, rep.Role), rep.Ordinal, rep.Status, rep.TextAuthority, rep.ContentVersionID,
				rep.BlobSHA256, rep.Size, storedString(postgres, rep.MediaType), rep.PageNumber, rep.VerifiedPageCount,
				rep.RenditionBuildID, rep.LexicalGenerationID, rep.RecipeSHA256, encoded, checksum)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func loadCollectionSnapshotTx(ctx context.Context, tx metadataQuerier, id string) (CollectionSnapshot, error) {
	var encoded []byte
	var checksum string
	err := tx.QueryRowContext(ctx, `SELECT canonical_json,checksum FROM collection_snapshots WHERE snapshot_id=$1`, id).Scan(&encoded, &checksum)
	if errors.Is(err, sql.ErrNoRows) {
		return CollectionSnapshot{}, ErrNotFound
	}
	if err != nil {
		return CollectionSnapshot{}, err
	}
	snapshot, err := canonical.Decode[CollectionSnapshot](encoded)
	if err != nil {
		return CollectionSnapshot{}, err
	}
	hash := sha256.Sum256(encoded)
	if hex.EncodeToString(hash[:]) != checksum || snapshot.SnapshotID != id {
		return CollectionSnapshot{}, ErrPackageConflict
	}
	snapshot.Checksum = checksum
	return snapshot, nil
}

func (s *Store) CollectionSnapshot(ctx context.Context, id string) (CollectionSnapshot, error) {
	if validateUUIDv4(id) != nil {
		return CollectionSnapshot{}, ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return CollectionSnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	snapshot, err := loadCollectionSnapshotTx(ctx, tx, id)
	if err != nil {
		return CollectionSnapshot{}, err
	}
	return snapshot, tx.Commit()
}

func (s *Store) SnapshotMembers(ctx context.Context, id string, afterOrdinal, limit int) ([]CollectionSnapshotMember, error) {
	if validateUUIDv4(id) != nil || afterOrdinal < 0 || limit < 1 || limit > 250 {
		return nil, ErrPackageConflict
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	members, err := loadSnapshotMembersTx(ctx, tx, id, afterOrdinal, limit, s.postgresSchema != "")
	if err != nil {
		return nil, err
	}
	return members, tx.Commit()
}

func loadSnapshotMembersTx(ctx context.Context, tx metadataQuerier, id string, afterOrdinal, limit int, postgres bool) ([]CollectionSnapshotMember, error) {
	members, err := loadSnapshotMemberRows(ctx, tx, id, afterOrdinal, limit)
	if err != nil {
		return nil, err
	}
	for i := range members {
		members[i].Representations, err = loadSnapshotRepresentationRows(ctx, tx, id, members[i].OccurrenceID, postgres)
		if err != nil {
			return nil, err
		}
	}
	return members, nil
}

// PackageFrozenField retains the import mapping's disclosure decision.
type PackageFrozenField struct {
	Field     loadfile.Field `json:"field"`
	Sensitive bool           `json:"sensitive"`
}

func decodeSnapshotMember(encoded []byte, checksum string) (CollectionSnapshotMember, error) {
	member, err := canonical.Decode[CollectionSnapshotMember](encoded)
	if err != nil {
		return CollectionSnapshotMember{}, err
	}
	hash := sha256.Sum256(encoded)
	if hex.EncodeToString(hash[:]) != checksum {
		return CollectionSnapshotMember{}, ErrPackageConflict
	}
	return member, nil
}

func loadSnapshotMemberRows(ctx context.Context, tx metadataQuerier, id string, afterOrdinal, limit int) ([]CollectionSnapshotMember, error) {
	rows, err := tx.QueryContext(ctx, `SELECT canonical_json,checksum,selected_source_pages_json FROM collection_snapshot_members
		WHERE snapshot_id=$1 AND ordinal>$2 ORDER BY ordinal LIMIT $3`, id, afterOrdinal, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	members := make([]CollectionSnapshotMember, 0)
	for rows.Next() {
		var encoded []byte
		var checksum string
		var selected []byte
		if err := rows.Scan(&encoded, &checksum, &selected); err != nil {
			return nil, err
		}
		member, err := decodeSnapshotMember(encoded, checksum)
		if err != nil {
			return nil, err
		}
		if selected == nil {
			member.SelectedSourcePages = nil
		}
		if len(member.SourceCollectionIDs) == 0 {
			member.SourceCollectionIDs = nil
		}
		members = append(members, member)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return members, nil
}

func loadSnapshotRepresentationRows(ctx context.Context, tx metadataQuerier, snapshotID, occurrenceID string, postgres bool) ([]CollectionSnapshotRepresentation, error) {
	rows, err := tx.QueryContext(ctx, `SELECT canonical_json,checksum FROM collection_snapshot_representations
		WHERE snapshot_id=$1 AND occurrence_id=$2 ORDER BY role,ordinal`, snapshotID, storedString(postgres, occurrenceID))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var representations []CollectionSnapshotRepresentation
	for rows.Next() {
		var encoded []byte
		var checksum string
		if err := rows.Scan(&encoded, &checksum); err != nil {
			return nil, err
		}
		rep, err := canonical.Decode[CollectionSnapshotRepresentation](encoded)
		if err != nil {
			return nil, err
		}
		hash := sha256.Sum256(encoded)
		if hex.EncodeToString(hash[:]) != checksum || rep.OccurrenceID != occurrenceID {
			return nil, ErrPackageConflict
		}
		representations = append(representations, rep)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return representations, nil
}
