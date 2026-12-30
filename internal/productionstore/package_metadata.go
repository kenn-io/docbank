package productionstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
)

const (
	metadataCollectionSnapshotType               = "collection_snapshot"
	MetadataCollectionSnapshotMemberType         = "collection_snapshot_member"
	metadataCollectionSnapshotRepresentationType = "collection_snapshot_representation"
	metadataPackageType                          = "package"
	MetadataPackageVolumeType                    = "package_volume"
)

type metadataCollectionSnapshot struct {
	Type          string         `json:"type"`
	SnapshotID    string         `json:"snapshot_id"`
	VaultID       string         `json:"vault_id"`
	CanonicalJSON jsontext.Value `json:"canonical_json"`
	Checksum      string         `json:"checksum"`
}

type MetadataCollectionSnapshotMember struct {
	Type          string         `json:"type"`
	SnapshotID    string         `json:"snapshot_id"`
	Ordinal       int            `json:"ordinal"`
	CanonicalJSON jsontext.Value `json:"canonical_json"`
	Checksum      string         `json:"checksum"`
}

type metadataCollectionSnapshotRepresentation struct {
	Type          string         `json:"type"`
	SnapshotID    string         `json:"snapshot_id"`
	OccurrenceID  string         `json:"occurrence_id"`
	Role          string         `json:"role"`
	Ordinal       int            `json:"ordinal"`
	CanonicalJSON jsontext.Value `json:"canonical_json"`
	Checksum      string         `json:"checksum"`
}

type metadataPackage struct {
	Type          string         `json:"type"`
	PackageID     string         `json:"package_id"`
	CanonicalJSON jsontext.Value `json:"canonical_json"`
	Checksum      string         `json:"checksum"`
}

type MetadataPackageVolume struct {
	Type          string         `json:"type"`
	PackageID     string         `json:"package_id"`
	Ordinal       int            `json:"ordinal"`
	CanonicalJSON jsontext.Value `json:"canonical_json"`
	Checksum      string         `json:"checksum"`
}

type metadataPackageVolumePayload struct {
	PackageVolume

	PackageID string `json:"package_id"`
}

func ExportPackageMetadata(ctx context.Context, q corestore.MetadataQuerier, write corestore.MetadataWrite, postgres bool) error {
	snapshotIDs, err := processingstore.PageMetadataKeys(ctx, q, `SELECT snapshot_id FROM collection_snapshots ORDER BY snapshot_id`)
	if err != nil {
		return err
	}
	for _, id := range snapshotIDs {
		snapshot, err := loadCollectionSnapshotTx(ctx, q, id)
		if err != nil {
			return err
		}
		var vaultID string
		if err := q.QueryRowContext(ctx, `SELECT vault_uid FROM collection_snapshots WHERE snapshot_id=$1`, id).Scan(&vaultID); err != nil {
			return err
		}
		checksum, encoded, err := snapshotRowChecksum(snapshot)
		if err != nil || checksum != snapshot.Checksum {
			return querystore.ErrPackageConflict
		}
		if err := write(metadataCollectionSnapshot{
			Type: metadataCollectionSnapshotType, SnapshotID: id, VaultID: vaultID,
			CanonicalJSON: encoded, Checksum: checksum,
		}); err != nil {
			return err
		}
		ordinal := 0
		for {
			members, err := loadSnapshotMemberRows(ctx, q, id, ordinal, 250)
			if err != nil {
				return err
			}
			if len(members) == 0 {
				break
			}
			for _, member := range members {
				encoded, checksum, err := SnapshotRowBytes(member)
				if err != nil {
					return err
				}
				if err := write(MetadataCollectionSnapshotMember{
					Type: MetadataCollectionSnapshotMemberType, SnapshotID: id,
					Ordinal: member.Ordinal, CanonicalJSON: encoded, Checksum: checksum,
				}); err != nil {
					return err
				}
				representations, err := loadSnapshotRepresentationRows(ctx, q, id, member.OccurrenceID, postgres)
				if err != nil {
					return err
				}
				for _, rep := range representations {
					encoded, checksum, err := SnapshotRowBytes(rep)
					if err != nil {
						return err
					}
					if err := write(metadataCollectionSnapshotRepresentation{
						Type: metadataCollectionSnapshotRepresentationType, SnapshotID: id,
						OccurrenceID: rep.OccurrenceID, Role: rep.Role, Ordinal: rep.Ordinal,
						CanonicalJSON: encoded, Checksum: checksum,
					}); err != nil {
						return err
					}
				}
				ordinal = member.Ordinal
			}
		}
		if ordinal != snapshot.MemberCount {
			return querystore.ErrPackageConflict
		}
	}
	packageIDs, err := processingstore.PageMetadataKeys(ctx, q, `SELECT package_id FROM packages ORDER BY package_id`)
	if err != nil {
		return err
	}
	for _, id := range packageIDs {
		pkg, err := loadPackageTx(ctx, q, id)
		if err != nil {
			return err
		}
		volumes := pkg.Volumes
		pkg.Volumes = nil
		encoded, checksum, err := SnapshotRowBytes(pkg)
		if err != nil {
			return err
		}
		if err := write(metadataPackage{Type: metadataPackageType, PackageID: id,
			CanonicalJSON: encoded, Checksum: checksum}); err != nil {
			return err
		}
		for _, volume := range volumes {
			encoded, checksum, err := SnapshotRowBytes(metadataPackageVolumePayload{PackageID: id, PackageVolume: volume})
			if err != nil {
				return err
			}
			if err := write(MetadataPackageVolume{Type: MetadataPackageVolumeType, PackageID: id,
				Ordinal: volume.Ordinal, CanonicalJSON: encoded, Checksum: checksum}); err != nil {
				return err
			}
		}
	}
	return nil
}

// PackageMetadataTables registers the snapshot and package envelopes for import.
var PackageMetadataTables = []corestore.MetadataRecordCodec{
	corestore.NewMetadataTable(corestore.MetadataTable[metadataCollectionSnapshot]{
		Record: metadataCollectionSnapshot{Type: metadataCollectionSnapshotType}, Table: "collection_snapshots",
		Insert: importCollectionSnapshotMetadata}),
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataCollectionSnapshotMember]{
		Record: MetadataCollectionSnapshotMember{Type: MetadataCollectionSnapshotMemberType},
		Table:  "collection_snapshot_members", Insert: importCollectionSnapshotMemberMetadata}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataCollectionSnapshotRepresentation]{
		Record: metadataCollectionSnapshotRepresentation{Type: metadataCollectionSnapshotRepresentationType},
		Table:  "collection_snapshot_representations", Insert: importCollectionSnapshotRepresentationMetadata}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPackage]{Record: metadataPackage{Type: metadataPackageType},
		Table: "packages", Insert: importPackageRecordMetadata}),
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataPackageVolume]{Record: MetadataPackageVolume{Type: MetadataPackageVolumeType},
		Table: "package_volumes", Insert: importPackageVolumeMetadata}),
}

func importCollectionSnapshotMetadata(ctx context.Context, tx *sql.Tx, record metadataCollectionSnapshot, postgres bool) error {
	if processingstore.PageChecksum(record.CanonicalJSON) != record.Checksum || corestore.ValidateUUIDv4(record.SnapshotID) != nil {
		return querystore.ErrPackageConflict
	}
	snapshot, err := canonical.Decode[CollectionSnapshot](record.CanonicalJSON)
	if err != nil || snapshot.SnapshotID != record.SnapshotID || snapshot.Checksum != "" {
		return querystore.ErrPackageConflict
	}
	sourceJSON, err := canonical.Marshal(snapshot.SourceCollectionIDs)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO collection_snapshots(
		snapshot_id,vault_uid,predecessor_id,source_collection_ids_json,
		member_count,page_count,member_hash,manifest_sha256,canonical_json,checksum,sealed_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, snapshot.SnapshotID, record.VaultID,
		photostore.NullableString(snapshot.PredecessorID), sourceJSON, snapshot.MemberCount,
		snapshot.PageCount, snapshot.MemberHash, snapshot.ManifestSHA256,
		[]byte(record.CanonicalJSON), record.Checksum, snapshot.SealedAt)
	return err
}

func importCollectionSnapshotMemberMetadata(ctx context.Context, tx *sql.Tx, record MetadataCollectionSnapshotMember, postgres bool) error {
	if processingstore.PageChecksum(record.CanonicalJSON) != record.Checksum {
		return querystore.ErrPackageConflict
	}
	member, err := canonical.Decode[querystore.CollectionSnapshotMember](record.CanonicalJSON)
	if err != nil || member.Ordinal != record.Ordinal || len(member.Representations) != 0 {
		return querystore.ErrPackageConflict
	}
	var selected any
	if len(member.SelectedSourcePages) > 0 {
		selected, err = canonical.Marshal(member.SelectedSourcePages)
		if err != nil {
			return err
		}
	}
	return insertSnapshotMemberTx(ctx, tx, record.SnapshotID, member, selected, record.CanonicalJSON, record.Checksum, postgres)
}

func insertSnapshotMemberTx(ctx context.Context, tx *sql.Tx, snapshotID string, member querystore.CollectionSnapshotMember, selected any, encoded []byte, checksum string, postgres bool) error {
	extraColumns, extraValues := "", ""
	args := []any{snapshotID, member.Ordinal,
		corestore.StoredString(postgres, member.OccurrenceID), member.NodeID, member.ContentVersionID, member.BlobSHA256,
		member.Size, corestore.StoredString(postgres, member.FamilyID), corestore.StoredString(postgres, member.ParentOccurrenceID), member.FamilyOrder,
		corestore.StoredString(postgres, member.DisplayName), member.FrozenFieldsJSON, corestore.StoredString(postgres, member.DocumentKind), selected,
		member.SelectedPDFSHA256, member.SourcePageCount, encoded, checksum}
	if postgres {
		sources, err := canonical.Marshal(member.SourceCollectionIDs)
		if err != nil {
			return err
		}
		extraColumns, extraValues = ",source_collection_ids_json", ",$19"
		args = append(args, string(sources))
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO collection_snapshot_members(
		snapshot_id,ordinal,occurrence_id,node_id,content_version_id,blob_sha256,size,
		family_id,parent_occurrence_id,family_order,display_name,frozen_fields_json,
		document_kind,selected_source_pages_json,selected_pdf_sha256,source_page_count,
		canonical_json,checksum`+extraColumns+`
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18`+extraValues+`)`, args...)
	return err
}

func importCollectionSnapshotRepresentationMetadata(ctx context.Context, tx *sql.Tx, record metadataCollectionSnapshotRepresentation, postgres bool) error {
	if processingstore.PageChecksum(record.CanonicalJSON) != record.Checksum {
		return querystore.ErrPackageConflict
	}
	rep, err := canonical.Decode[querystore.CollectionSnapshotRepresentation](record.CanonicalJSON)
	if err != nil || rep.OccurrenceID != record.OccurrenceID || rep.Role != record.Role || rep.Ordinal != record.Ordinal {
		return querystore.ErrPackageConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO collection_snapshot_representations(
		snapshot_id,occurrence_id,role,ordinal,status,text_authority,content_version_id,
		blob_sha256,size,media_type,page_number,verified_page_count,rendition_build_id,
		lexical_generation_id,recipe_sha256,canonical_json,checksum
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`, record.SnapshotID, corestore.StoredString(postgres, rep.OccurrenceID),
		corestore.StoredString(postgres, rep.Role), rep.Ordinal, rep.Status, rep.TextAuthority, photostore.NullableString(rep.ContentVersionID),
		photostore.NullableString(rep.BlobSHA256), rep.Size, corestore.StoredString(postgres, rep.MediaType), rep.PageNumber, rep.VerifiedPageCount,
		photostore.NullableString(rep.RenditionBuildID), photostore.NullableString(rep.LexicalGenerationID),
		photostore.NullableString(rep.RecipeSHA256), []byte(record.CanonicalJSON), record.Checksum)
	return err
}

func importPackageRecordMetadata(ctx context.Context, tx *sql.Tx, record metadataPackage, postgres bool) error {
	if processingstore.PageChecksum(record.CanonicalJSON) != record.Checksum {
		return querystore.ErrPackageConflict
	}
	pkg, err := canonical.Decode[Package](record.CanonicalJSON)
	if err != nil || pkg.PackageID != record.PackageID || len(pkg.Volumes) != 0 || validatePackageRequest(pkg.PackageRequest) != nil {
		return querystore.ErrPackageConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO packages(
		package_id,snapshot_id,direction,package_name,party_label,profile_sha256,profile_json,
		mapping_sha256,mapping_json,manifest_sha256,manifest_blob_sha256,
		predecessor_package_id,relation,ingest_id,export_plan_id,state,produced_on,created_at,completed_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`, pkg.PackageID, photostore.NullableString(pkg.SnapshotID),
		pkg.Direction, pkg.PackageName, corestore.StoredString(postgres, pkg.PartyLabel), pkg.ProfileSHA256, pkg.ProfileJSON,
		pkg.MappingSHA256, pkg.MappingJSON, pkg.ManifestSHA256, pkg.ManifestBlobSHA256,
		photostore.NullableString(pkg.PredecessorPackageID), corestore.StoredString(postgres, pkg.Relation), photostore.NullableString(pkg.IngestID),
		photostore.NullableString(pkg.ExportPlanID), pkg.State, corestore.StoredNullableString(postgres, pkg.ProducedOn),
		pkg.CreatedAt, photostore.NullableString(pkg.CompletedAt))
	return err
}

func importPackageVolumeMetadata(ctx context.Context, tx *sql.Tx, record MetadataPackageVolume, postgres bool) error {
	if processingstore.PageChecksum(record.CanonicalJSON) != record.Checksum {
		return querystore.ErrPackageConflict
	}
	volume, err := canonical.Decode[metadataPackageVolumePayload](record.CanonicalJSON)
	if err != nil || volume.PackageID != record.PackageID || volume.Ordinal != record.Ordinal {
		return querystore.ErrPackageConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO package_volumes(
		package_id,ordinal,volume_name,declared_root,mapped_root,resolved_root_sha256
	) VALUES($1,$2,$3,$4,$5,$6)`, record.PackageID, volume.Ordinal, corestore.StoredString(postgres, volume.VolumeName),
		corestore.StoredString(postgres, volume.DeclaredRoot), corestore.StoredString(postgres, volume.MappedRoot), volume.ResolvedRootSHA256)
	return err
}

func ValidatePackageMetadataState(ctx context.Context, q corestore.MetadataQuerier, vaultID string, postgres bool) error {
	if err := ExportPackageMetadata(ctx, q, func(any) error { return nil }, postgres); err != nil {
		return fmt.Errorf("validating package metadata: %w", err)
	}
	var foreignVault bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM collection_snapshots WHERE vault_uid<>$1)`, vaultID).Scan(&foreignVault); err != nil {
		return err
	}
	if foreignVault {
		return querystore.ErrPackageConflict
	}
	snapshotIDs, err := processingstore.PageMetadataKeys(ctx, q, `SELECT snapshot_id FROM collection_snapshots ORDER BY snapshot_id`)
	if err != nil {
		return err
	}
	for _, id := range snapshotIDs {
		snapshot, err := loadCollectionSnapshotTx(ctx, q, id)
		if err != nil {
			return err
		}
		if snapshot.MemberCount < 1 || snapshot.MemberCount > MaxSnapshotMembers ||
			snapshot.PageCount < 0 || snapshot.PageCount > MaxSnapshotPages ||
			!canonical.IsSHA256Hex(snapshot.MemberHash) || !canonical.IsSHA256Hex(snapshot.ManifestSHA256) ||
			len(snapshot.SourceCollectionIDs) > 64 || !slices.IsSorted(snapshot.SourceCollectionIDs) ||
			!slices.Equal(slices.Compact(slices.Clone(snapshot.SourceCollectionIDs)), snapshot.SourceCollectionIDs) ||
			corestore.ValidateUUIDv4(snapshot.SnapshotID) != nil ||
			snapshot.PredecessorID != "" && corestore.ValidateUUIDv4(snapshot.PredecessorID) != nil {
			return querystore.ErrPackageConflict
		}
		for _, sourceID := range snapshot.SourceCollectionIDs {
			if corestore.ValidateUUIDv4(sourceID) != nil {
				return querystore.ErrPackageConflict
			}
			var exists bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ingests WHERE id=$1)`, sourceID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return querystore.ErrPackageConflict
			}
		}
		if err := ValidateSnapshotMetadataRows(ctx, q, snapshot, postgres); err != nil {
			return err
		}
	}
	packageIDs, err := processingstore.PageMetadataKeys(ctx, q, `SELECT package_id FROM packages ORDER BY package_id`)
	if err != nil {
		return err
	}
	for _, id := range packageIDs {
		pkg, err := loadPackageTx(ctx, q, id)
		if err != nil {
			return err
		}
		if validatePackageRequest(pkg.PackageRequest) != nil {
			return querystore.ErrPackageConflict
		}
		var exists bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM blobs WHERE hash=$1)`, pkg.ManifestBlobSHA256).Scan(&exists); err != nil || !exists {
			return querystore.ErrPackageConflict
		}
	}
	return nil
}

// ValidateSnapshotMetadataRows keeps only one member page and compact graph
// and version indexes while checking the same canonical manifest as sealing.
// Historical collection membership is intentionally not rechecked here: an
// immutable snapshot keeps its original source IDs after membership changes.
func ValidateSnapshotMetadataRows(ctx context.Context, q corestore.MetadataQuerier, snapshot CollectionSnapshot, postgres bool) error {
	digest := sha256.New()
	_, _ = digest.Write([]byte(`{"members":[`))
	parents := make(map[string]string)
	families := make(map[string]string)
	nodeVersions := make(map[int64]string)
	count, pages := 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch, err := loadSnapshotMemberRows(ctx, q, snapshot.SnapshotID, count, 250)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for i := range batch {
			member := &batch[i]
			member.Representations, err = loadSnapshotRepresentationRows(ctx, q, snapshot.SnapshotID, member.OccurrenceID, postgres)
			if err != nil {
				return err
			}
			if count == MaxSnapshotMembers || member.Ordinal != count+1 ||
				member.NodeID <= 0 || corestore.ValidateUUIDv4(member.ContentVersionID) != nil {
				return querystore.ErrPackageConflict
			}
			if _, exists := parents[member.OccurrenceID]; exists || nodeVersions[member.NodeID] != "" {
				return querystore.ErrPackageConflict
			}
			normalized, err := normalizeSnapshotMember(*member, count+1)
			if err != nil {
				return err
			}
			encoded, err := canonical.Marshal(member)
			if err != nil {
				return err
			}
			normalizedJSON, err := canonical.Marshal(normalized)
			if err != nil {
				return err
			}
			if !bytes.Equal(encoded, normalizedJSON) {
				return querystore.ErrPackageConflict
			}
			if count > 0 {
				_, _ = digest.Write([]byte{','})
			}
			_, _ = digest.Write(encoded)
			parents[member.OccurrenceID] = member.ParentOccurrenceID
			families[member.OccurrenceID] = member.FamilyID
			nodeVersions[member.NodeID] = member.ContentVersionID
			count++
			if member.SelectedSourcePages != nil {
				pages += len(member.SelectedSourcePages)
			} else {
				for _, rep := range member.Representations {
					if rep.Role == "page_image" && rep.Status == RoleAvailable {
						pages++
					}
				}
			}
			if pages > MaxSnapshotPages {
				return querystore.ErrPackageConflict
			}
		}
		// The batch remains bounded while exact content versions and role blobs
		// are checked against the restored tables.
		if err := ValidateSnapshotMembersTx(ctx, q, SnapshotSealRequest{Members: batch}, postgres); err != nil {
			return err
		}
	}
	if count != snapshot.MemberCount || pages != snapshot.PageCount ||
		!ValidSnapshotFamilyGraph(parents, families) ||
		snapshotNodeVersionHash(nodeVersions) != snapshot.MemberHash {
		return querystore.ErrPackageConflict
	}
	sourceJSON, err := canonical.Marshal(snapshot.SourceCollectionIDs)
	if err != nil {
		return err
	}
	_, _ = digest.Write([]byte(`],"source_collection_ids":`))
	_, _ = digest.Write(sourceJSON)
	_, _ = digest.Write([]byte{'}'})
	if hex.EncodeToString(digest.Sum(nil)) != snapshot.ManifestSHA256 {
		return querystore.ErrPackageConflict
	}
	return nil
}
