package processingstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const (
	EmbeddingVectorSpaceContractV2 = "embedding-vector-space/v2"
	EmbeddingVectorSpaceContractV1 = "embedding-vector-space/v1"
	EmbeddingVectorSetContractV1   = "vector-set/v1"

	MaxEmbeddingCatalogRows    = 100_000
	MaxEmbeddingDimensions     = 1_048_576
	MaxEmbeddingCatalogIDBytes = 1 << 10
	maxEmbeddingDescriptorJSON = 1 << 16
)

// ErrEmbeddingAuthorityStale identifies a superseded source, attachment, or publication token.
var ErrEmbeddingAuthorityStale = errors.New("embedding authority is stale")

// EmbeddingInputKind is the canonical E1 evidence-kind vocabulary. Keep the
// alias so store callers do not need to translate a document contract token.
type EmbeddingInputKind = document.EmbeddingInputKind

// EmbeddingVectorSpaceRecord seals every identity that makes vectors mutually
// comparable. Credentials and provider request payloads are deliberately not
// part of durable catalog authority.
type EmbeddingVectorSpaceRecord struct {
	ID                    string
	ContractVersion       string
	Descriptor            document.EmbeddingDescriptor
	ProviderDescriptor    string
	ProviderRevision      string
	DescriptorFingerprint string
	CompatibilityID       string
	Dimensions            int
	Metric                string
	Normalization         string
	ScalarEncoding        string
	DocumentFormatter     string
	QueryFormatter        string
	ModelInputFingerprint string
}

// EmbeddingInputReference retains only bounded identity and rendered checksum;
// exact rendered text remains in the E2 artifact outside SQLite.
type EmbeddingInputReference struct {
	ID               string
	RenderedChecksum string
}

// EmbeddingInputGenerationRecord is the bounded catalog projection of one E2
// generation. AttachmentID fences eligibility; a non-empty context fingerprint
// additionally prevents reuse under another attachment identity.
type EmbeddingInputGenerationRecord struct {
	ID                           string
	SourceVersionID              string
	ProcessingProfileFingerprint string
	GenerationJSON               []byte
	// EvidenceJSON supplies canonical normalized evidence for chunk staging only.
	// Its hash is retained as EvidenceFingerprint; the bytes live in blob storage.
	EvidenceJSON                 []byte
	GenerationBlobHash           string
	GenerationEncodedSize        int64
	GenerationChecksum           string
	EvidenceFingerprint          string
	TokenizerFingerprint         string
	ChunkPolicyFingerprint       string
	FormatterFingerprint         string
	AttachmentContextFingerprint string
	AttachmentID                 string
	Inputs                       []EmbeddingInputReference
	CreatedAt                    string
	AdmissionOrigin              string
}

const (
	EmbeddingAdmissionOriginExplicit       = "explicit"
	EmbeddingAdmissionOriginAutomaticWatch = "automatic_watch"
)

// EmbeddingVectorRowRecord binds one canonical vector-set row to one exact E2
// input without storing vector scalar values in SQLite.
type EmbeddingVectorRowRecord struct {
	RowID      string
	InputID    string
	Dimensions int
	Checksum   string
}

// EmbeddingVectorSetRecord references one canonical vector-set/v1 payload.
type EmbeddingVectorSetRecord struct {
	ID               string
	ContractVersion  string
	VectorSpaceID    string
	PayloadBlobHash  string
	PayloadSize      int64
	PayloadChecksum  string
	Payload          []byte
	ManifestChecksum string
	RowCount         int
	Dimensions       int
	Rows             []EmbeddingVectorRowRecord `json:"-"`
}

// EmbeddingSetRecord is one immutable content/profile/binding membership.
type EmbeddingSetRecord struct {
	ID                           string
	VaultID                      string
	BindingID                    string
	InputKind                    EmbeddingInputKind
	ContentVersionID             string
	ProcessingProfileFingerprint string
	EmbeddingInputFingerprint    string
	VectorSpace                  EmbeddingVectorSpaceRecord
	InputGeneration              EmbeddingInputGenerationRecord
	VectorSet                    EmbeddingVectorSetRecord
	CreatedAt                    string
}

// EmbeddingHeadKey identifies one independently activated binding.
type EmbeddingHeadKey struct {
	ContentVersionID string
	BindingID        string
	InputKind        EmbeddingInputKind
}

// EmbeddingHeadRecord is the mutable pointer to one immutable set.
type EmbeddingHeadRecord struct {
	Key                          EmbeddingHeadKey
	SetID                        string
	VectorSpaceID                string
	ProcessingProfileFingerprint string
	PublishedAt                  string
	// FencingToken is assigned before work starts and increases for each
	// attempt in this version/profile/binding/input-kind scope.
	FencingToken int64
}

// EmbeddingFailureRecord records provider-neutral coverage failure only.
type EmbeddingFailureRecord struct {
	ContentVersionID             string
	ProcessingProfileFingerprint string
	BindingID                    string
	InputKind                    EmbeddingInputKind
	FailureCode                  EmbeddingFailureCode
	FailedAt                     string
	// AttachmentID names the rendition used by a chunk attempt and is empty
	// for original-file attempts.
	AttachmentID string
	// FencingToken uses the same attempt sequence as EmbeddingHeadRecord.
	FencingToken int64
}

// EmbeddingFailureCode is a closed provider-neutral outcome vocabulary. It is
// deliberately too small to carry provider messages, request fragments, or
// credentials into catalog metadata.
type EmbeddingFailureCode string

const (
	EmbeddingFailureProviderUnavailable EmbeddingFailureCode = "provider_unavailable"
	EmbeddingFailureAuthorization       EmbeddingFailureCode = "authorization"
	EmbeddingFailureInvalidResponse     EmbeddingFailureCode = "invalid_response"
	EmbeddingFailureInputRejected       EmbeddingFailureCode = "input_rejected"
	EmbeddingFailureStaleAuthority      EmbeddingFailureCode = "stale_authority"
)

// StageEmbeddingSet atomically records or exactly reuses every immutable
// authority named by a completed embedding set.
func (s *Processing) StageEmbeddingSet(ctx context.Context, record EmbeddingSetRecord) error {
	record, err := s.prepareEmbeddingSetRecord(record)
	if err != nil {
		return err
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return stageEmbeddingSetTx(ctx, tx, record, s.PostgresSchema != "")
	})
}

func stageEmbeddingSetTx(ctx context.Context, tx *sql.Tx, record EmbeddingSetRecord, postgres bool) error {
	if err := ValidateEmbeddingSetFencesTx(ctx, tx, record); err != nil {
		return err
	}
	if err := requireEmbeddingPurgeAuthorityTx(ctx, tx, record); err != nil {
		return err
	}
	if err := requireEmbeddingPhysicalAuthorityTx(ctx, tx, record); err != nil {
		return err
	}
	// Payload bytes are validated before the transaction writes catalog
	// authority. SQLite retains only the immutable blob reference and the
	// canonical row projection derived from those bytes.
	record.VectorSet.Payload = nil
	record.InputGeneration.GenerationJSON = nil
	record.InputGeneration.EvidenceJSON = nil
	if err := insertVectorSpaceTx(ctx, tx, record.VectorSpace, postgres); err != nil {
		return err
	}
	if err := InsertInputGenerationTx(ctx, tx, record.InputGeneration, postgres); err != nil {
		return err
	}
	if err := insertVectorSetTx(ctx, tx, record.VectorSet, postgres); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO embedding_sets(
		embedding_set_id,vault_uid,binding_id,input_kind,content_version_id,
		profile_fingerprint,embedding_input_fingerprint,vector_space_id,input_generation_id,vector_set_id,created_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`, record.ID, record.VaultID, record.BindingID,
		record.InputKind, record.ContentVersionID, record.ProcessingProfileFingerprint,
		record.EmbeddingInputFingerprint, record.VectorSpace.ID, record.InputGeneration.ID, record.VectorSet.ID, record.CreatedAt)
	if err != nil {
		return fmt.Errorf("inserting embedding set %s: %w", record.ID, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking embedding set insertion: %w", err)
	}
	if inserted == 0 {
		stored, err := LoadEmbeddingSetTx(ctx, tx, record.ID)
		if err != nil {
			return err
		}
		if record.VectorSpace.ContractVersion == EmbeddingVectorSpaceContractV2 && SameEmbeddingVectorSemantics(stored.VectorSpace.Descriptor, record.VectorSpace.Descriptor) {
			record.VectorSpace = stored.VectorSpace
		}
		storedComparable := stored
		recordComparable := record
		storedComparable.InputGeneration.AdmissionOrigin = ""
		recordComparable.InputGeneration.AdmissionOrigin = ""
		if !reflect.DeepEqual(storedComparable, recordComparable) {
			return fmt.Errorf("embedding set %s names different immutable authority", record.ID)
		}
	}
	return nil
}

func NormalizeEmbeddingSetRecord(record EmbeddingSetRecord) (EmbeddingSetRecord, error) {
	if !reflect.DeepEqual(record.VectorSpace.Descriptor, document.EmbeddingDescriptor{}) {
		descriptor, err := document.NewEmbeddingDescriptor(record.VectorSpace.Descriptor)
		if err != nil {
			return EmbeddingSetRecord{}, fmt.Errorf("invalid E1 descriptor: %w", err)
		}
		if !reflect.DeepEqual(descriptor, record.VectorSpace.Descriptor) {
			return EmbeddingSetRecord{}, errors.New("E1 descriptor is not canonical")
		}
		record.VectorSpace.ProviderDescriptor = descriptor.ID
		record.VectorSpace.ProviderRevision = descriptor.ModelRevision
		record.VectorSpace.DescriptorFingerprint = descriptor.Fingerprint
		record.VectorSpace.CompatibilityID = descriptor.CompatibilityID
		record.VectorSpace.Dimensions = descriptor.Dimension
		record.VectorSpace.Metric = descriptor.Metric
		record.VectorSpace.Normalization = descriptor.Normalization
		record.VectorSpace.ScalarEncoding = descriptor.ScalarEncoding
		record.VectorSpace.DocumentFormatter = descriptor.DocumentFormatter
		record.VectorSpace.QueryFormatter = descriptor.QueryFormatter
		record.VectorSpace.ModelInputFingerprint = descriptor.ModelInput.Fingerprint
	}
	if record.InputKind == document.EmbeddingInputRenditionChunk {
		if len(record.InputGeneration.GenerationJSON) == 0 {
			return EmbeddingSetRecord{}, errors.New("canonical E2 generation JSON is required")
		}
		generation, err := document.DecodeEmbeddingInputGeneration(record.InputGeneration.GenerationJSON, document.EmbeddingInputGenerationDecodeBounds{
			MaxEncodedBytes: 64 << 20, MaxInputs: MaxEmbeddingCatalogRows,
		})
		if err != nil {
			return EmbeddingSetRecord{}, fmt.Errorf("decoding canonical E2 generation JSON: %w", err)
		}
		canonical, err := document.MarshalEmbeddingInputGeneration(generation)
		if err != nil {
			return EmbeddingSetRecord{}, fmt.Errorf("encoding canonical E2 generation JSON: %w", err)
		}
		if !bytes.Equal(canonical, record.InputGeneration.GenerationJSON) {
			return EmbeddingSetRecord{}, errors.New("E2 generation JSON is not canonical")
		}
		generationBlobHash := hashCatalogBytes(record.InputGeneration.GenerationJSON)
		if record.InputGeneration.GenerationBlobHash != "" && record.InputGeneration.GenerationBlobHash != generationBlobHash {
			return EmbeddingSetRecord{}, errors.New("E2 generation blob hash does not match exact bytes")
		}
		if record.InputGeneration.GenerationEncodedSize != 0 && record.InputGeneration.GenerationEncodedSize != int64(len(record.InputGeneration.GenerationJSON)) {
			return EmbeddingSetRecord{}, errors.New("E2 generation encoded size does not match exact bytes")
		}
		if record.InputGeneration.GenerationChecksum != "" && record.InputGeneration.GenerationChecksum != generation.Checksum {
			return EmbeddingSetRecord{}, errors.New("E2 generation checksum does not match exact artifact")
		}
		record.InputGeneration.GenerationBlobHash = generationBlobHash
		record.InputGeneration.GenerationEncodedSize = int64(len(record.InputGeneration.GenerationJSON))
		record.InputGeneration.GenerationChecksum = generation.Checksum
		expectedGenerationID := generation.Checksum
		if record.InputGeneration.AttachmentID != "" {
			expectedGenerationID = HashCatalogText("embedding-generation-attachment/v1\x00" + generation.Checksum + "\x00" + record.InputGeneration.AttachmentID)
		}
		if record.InputGeneration.ID != expectedGenerationID {
			return EmbeddingSetRecord{}, errors.New("E2 generation ID does not match its canonical checksum")
		}
		record.InputGeneration.EvidenceFingerprint = generation.EvidenceChecksum
		record.InputGeneration.TokenizerFingerprint = tokenizerCatalogFingerprint(document.TokenizerIdentity{
			Name: generation.Chunk.Tokenizer, Revision: generation.Chunk.TokenizerRevision,
		})
		record.InputGeneration.ChunkPolicyFingerprint = generation.PolicyFingerprint
		record.InputGeneration.FormatterFingerprint = HashCatalogText(generation.Chunk.Formatter)
		record.InputGeneration.AttachmentContextFingerprint = ""
		if generation.AttachmentContext != nil {
			encodedContext, marshalErr := json.Marshal(generation.AttachmentContext, jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
			if marshalErr != nil {
				return EmbeddingSetRecord{}, marshalErr
			}
			record.InputGeneration.AttachmentContextFingerprint = HashCatalogText(string(encodedContext))
		}
		record.InputGeneration.Inputs = make([]EmbeddingInputReference, len(generation.Inputs))
		for index, input := range generation.Inputs {
			record.InputGeneration.Inputs[index] = EmbeddingInputReference{ID: input.Key, RenderedChecksum: input.Checksum}
		}
	}
	if len(record.VectorSet.Payload) == 0 {
		return EmbeddingSetRecord{}, errors.New("canonical vector payload is required")
	}
	decoded, _, err := document.DecodeVectorSetV1(record.VectorSet.Payload, document.VectorBounds{
		MaxRows: MaxEmbeddingCatalogRows, MaxDimension: MaxEmbeddingDimensions, MaxBytes: 64 << 20,
	})
	if err != nil {
		return EmbeddingSetRecord{}, fmt.Errorf("decoding canonical vector payload: %w", err)
	}
	canonicalPayload, checksum, err := document.EncodeVectorSetV1(decoded)
	if err != nil {
		return EmbeddingSetRecord{}, fmt.Errorf("encoding canonical vector payload: %w", err)
	}
	if !bytes.Equal(canonicalPayload, record.VectorSet.Payload) {
		return EmbeddingSetRecord{}, errors.New("vector payload is not canonical vector-set/v1")
	}
	if record.VectorSet.ID != checksum || record.VectorSet.PayloadChecksum != checksum {
		return EmbeddingSetRecord{}, errors.New("vector payload checksum does not match vector-set identity")
	}
	payloadHash := hashCatalogBytes(record.VectorSet.Payload)
	if record.VectorSet.PayloadBlobHash != payloadHash {
		return EmbeddingSetRecord{}, errors.New("vector payload blob hash does not match exact bytes")
	}
	record.VectorSet.PayloadSize = int64(len(record.VectorSet.Payload))
	if record.VectorSet.VectorSpaceID != decoded.VectorSpaceFingerprint || record.VectorSpace.ID != decoded.VectorSpaceFingerprint {
		return EmbeddingSetRecord{}, errors.New("vector payload names a different vector space")
	}
	if decoded.Metric != record.VectorSpace.Metric || decoded.Normalization != record.VectorSpace.Normalization {
		return EmbeddingSetRecord{}, errors.New("vector payload metric or normalization does not match vector space")
	}
	record.VectorSet.RowCount = len(decoded.Vectors)
	record.VectorSet.Dimensions = decoded.Dimension
	canonicalRows := make([]EmbeddingVectorRowRecord, len(decoded.Vectors))
	for index := range decoded.Vectors {
		canonicalRows[index] = EmbeddingVectorRowRecord{
			RowID: decoded.InputKeys[index], InputID: decoded.InputKeys[index],
			Dimensions: decoded.Dimension, Checksum: decoded.InputChecksums[index],
		}
	}
	record.VectorSet.Rows = canonicalRows
	record.VectorSet.ManifestChecksum = EmbeddingVectorManifestChecksum(canonicalRows)
	return record, nil
}

func ValidateExactEmbeddingGenerationArtifact(record EmbeddingInputGenerationRecord, data []byte) error {
	if int64(len(data)) != record.GenerationEncodedSize || hashCatalogBytes(data) != record.GenerationBlobHash {
		return errors.New("E2 generation artifact bytes do not match catalog authority")
	}
	generation, err := document.DecodeEmbeddingInputGeneration(data, document.EmbeddingInputGenerationDecodeBounds{
		MaxEncodedBytes: record.GenerationEncodedSize, MaxInputs: MaxEmbeddingCatalogRows,
	})
	if err != nil {
		return err
	}
	canonical, err := document.MarshalEmbeddingInputGeneration(generation)
	if err != nil || !bytes.Equal(canonical, data) {
		return errors.New("E2 generation artifact is not canonical")
	}
	expectedID := generation.Checksum
	if record.AttachmentID != "" {
		expectedID = HashCatalogText("embedding-generation-attachment/v1\x00" + generation.Checksum + "\x00" + record.AttachmentID)
	}
	if record.ID != expectedID || record.GenerationChecksum != generation.Checksum ||
		record.EvidenceFingerprint != generation.EvidenceChecksum ||
		record.TokenizerFingerprint != tokenizerCatalogFingerprint(document.TokenizerIdentity{
			Name: generation.Chunk.Tokenizer, Revision: generation.Chunk.TokenizerRevision,
		}) ||
		record.ChunkPolicyFingerprint != generation.PolicyFingerprint ||
		record.FormatterFingerprint != HashCatalogText(generation.Chunk.Formatter) {
		return errors.New("E2 generation catalog projection does not match exact artifact")
	}
	contextFingerprint := ""
	if generation.AttachmentContext != nil {
		encoded, marshalErr := json.Marshal(generation.AttachmentContext, jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
		if marshalErr != nil {
			return marshalErr
		}
		contextFingerprint = hashCatalogBytes(encoded)
	}
	if record.AttachmentContextFingerprint != contextFingerprint || len(record.Inputs) != len(generation.Inputs) {
		return errors.New("E2 generation context or input count does not match exact artifact")
	}
	for index, input := range generation.Inputs {
		if record.Inputs[index] != (EmbeddingInputReference{ID: input.Key, RenderedChecksum: input.Checksum}) {
			return errors.New("E2 generation inputs do not match exact artifact")
		}
	}
	return nil
}

func ValidateExactEmbeddingVectorArtifact(vectorSet EmbeddingVectorSetRecord, space EmbeddingVectorSpaceRecord, data []byte) error {
	_, err := decodeExactEmbeddingVectorArtifact(vectorSet, space, data)
	return err
}

func decodeExactEmbeddingVectorArtifact(
	vectorSet EmbeddingVectorSetRecord, space EmbeddingVectorSpaceRecord,
	data []byte,
) (document.VectorSetV1, error) {
	if int64(len(data)) != vectorSet.PayloadSize || hashCatalogBytes(data) != vectorSet.PayloadBlobHash {
		return document.VectorSetV1{}, errors.New("vector-set artifact bytes do not match catalog authority")
	}
	decoded, _, err := document.DecodeVectorSetV1(data, document.VectorBounds{
		MaxRows: MaxEmbeddingCatalogRows, MaxDimension: MaxEmbeddingDimensions, MaxBytes: len(data),
	})
	if err != nil {
		return document.VectorSetV1{}, err
	}
	canonical, checksum, err := document.EncodeVectorSetV1(decoded)
	if err != nil || !bytes.Equal(canonical, data) {
		return document.VectorSetV1{}, errors.New("vector-set artifact is not canonical")
	}
	if vectorSet.ID != checksum || vectorSet.PayloadChecksum != checksum ||
		decoded.VectorSpaceFingerprint != space.ID || decoded.Dimension != space.Dimensions ||
		decoded.Metric != space.Metric || decoded.Normalization != space.Normalization ||
		len(decoded.InputKeys) != len(vectorSet.Rows) {
		return document.VectorSetV1{}, errors.New("vector-set artifact header or count does not match catalog authority")
	}
	for index, row := range vectorSet.Rows {
		if row != (EmbeddingVectorRowRecord{
			RowID: decoded.InputKeys[index], InputID: decoded.InputKeys[index],
			Dimensions: decoded.Dimension, Checksum: decoded.InputChecksums[index],
		}) {
			return document.VectorSetV1{}, errors.New("vector-set artifact rows do not match catalog authority")
		}
	}
	if vectorSet.ManifestChecksum != EmbeddingVectorManifestChecksum(vectorSet.Rows) {
		return document.VectorSetV1{}, errors.New("vector-set artifact manifest checksum does not match rows")
	}
	return decoded, nil
}

func tokenizerCatalogFingerprint(identity document.TokenizerIdentity) string {
	return HashCatalogText(identity.Name + "\x00" + identity.Revision)
}

func HashCatalogText(value string) string { return hashCatalogBytes([]byte(value)) }

func hashCatalogBytes(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func nullableCatalogString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// PublishEmbeddingHead activates exactly one binding without changing any
// other chunk/direct-file head or the independent rendition head.
func (s *Processing) PublishEmbeddingHead(ctx context.Context, record EmbeddingHeadRecord) error {
	if err := validateEmbeddingHeadRecord(record); err != nil {
		return fmt.Errorf("publishing embedding head: %w", err)
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return publishEmbeddingHeadTx(ctx, tx, record, s.PostgresSchema != "")
	})
}

func publishEmbeddingHeadTx(ctx context.Context, tx *sql.Tx, record EmbeddingHeadRecord, postgres bool) error {
	set, err := LoadEmbeddingSetTx(ctx, tx, record.SetID)
	if err != nil {
		return fmt.Errorf("publishing embedding head: %w", err)
	}
	if set.ContentVersionID != record.Key.ContentVersionID || set.BindingID != record.Key.BindingID ||
		set.InputKind != record.Key.InputKind || set.VectorSpace.ID != record.VectorSpaceID ||
		set.ProcessingProfileFingerprint != record.ProcessingProfileFingerprint {
		return fmt.Errorf("publishing embedding head: stale source, profile, binding, or vector-space fence: %w", ErrEmbeddingAuthorityStale)
	}
	if err := requireEmbeddingPurgeAuthorityTx(ctx, tx, set); err != nil {
		return err
	}
	if err := requireEmbeddingPhysicalAuthorityTx(ctx, tx, set); err != nil {
		return err
	}
	eligible, err := embeddingSetEligibleTx(ctx, tx, set)
	if err != nil {
		return err
	}
	if !eligible {
		return fmt.Errorf("publishing embedding head: source or attachment is not eligible: %w", ErrEmbeddingAuthorityStale)
	}
	var newerFailure bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM embedding_failures
		WHERE content_version_id=$1 AND profile_fingerprint=$2 AND binding_id=$3 AND input_kind=$4
		AND fencing_token>=$5)`, record.Key.ContentVersionID, record.ProcessingProfileFingerprint,
		record.Key.BindingID, record.Key.InputKind, record.FencingToken).Scan(&newerFailure); err != nil {
		return fmt.Errorf("checking embedding failure fence: %w", err)
	}
	if newerFailure {
		return fmt.Errorf("publishing embedding head: stale or reused fencing token: %w", ErrEmbeddingAuthorityStale)
	}
	var priorSet, priorSpace string
	if postgres {
		err := tx.QueryRowContext(ctx, `SELECT embedding_set_id,vector_space_id FROM embedding_heads
		 WHERE content_version_id=$1 AND profile_fingerprint=$2 AND binding_id=$3 AND input_kind=$4`,
			record.Key.ContentVersionID, record.ProcessingProfileFingerprint, record.Key.BindingID, record.Key.InputKind).Scan(&priorSet, &priorSpace)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO embedding_heads(
		content_version_id,binding_id,input_kind,embedding_set_id,vector_space_id,
		profile_fingerprint,published_at,fencing_token
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(content_version_id,profile_fingerprint,binding_id,input_kind)
	DO UPDATE SET embedding_set_id=excluded.embedding_set_id,
	vector_space_id=excluded.vector_space_id,profile_fingerprint=excluded.profile_fingerprint,
	published_at=excluded.published_at,fencing_token=excluded.fencing_token
	WHERE excluded.fencing_token>embedding_heads.fencing_token OR (
		excluded.fencing_token=embedding_heads.fencing_token AND
		excluded.embedding_set_id=embedding_heads.embedding_set_id AND
		excluded.published_at=embedding_heads.published_at
	)`, record.Key.ContentVersionID, record.Key.BindingID,
		record.Key.InputKind, record.SetID, record.VectorSpaceID,
		record.ProcessingProfileFingerprint, record.PublishedAt, record.FencingToken)
	if err != nil {
		return fmt.Errorf("publishing embedding head: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking embedding publication: %w", err)
	}
	if changed != 1 {
		return fmt.Errorf("publishing embedding head: stale or reused fencing token: %w", ErrEmbeddingAuthorityStale)
	}
	if postgres && (priorSet != record.SetID || priorSpace != record.VectorSpaceID) {
		if err := corestore.InvalidateVectorMembershipTx(ctx, tx, true, `SELECT CAST($1 AS TEXT) AS vector_space_id
		 UNION SELECT $2 WHERE $2<>''`, record.VectorSpaceID, priorSpace); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM embedding_failures
		WHERE content_version_id=$1 AND profile_fingerprint=$2 AND binding_id=$3 AND input_kind=$4`,
		record.Key.ContentVersionID, record.ProcessingProfileFingerprint,
		record.Key.BindingID, record.Key.InputKind)
	return err
}

// RecordEmbeddingFailure records provider-neutral plan status without
// disturbing any rendition or sibling embedding head. Active purge suppression
// blocks reports until an explicit rebuild is authorized for the binding.
func (s *Processing) RecordEmbeddingFailure(ctx context.Context, record EmbeddingFailureRecord) error {
	if err := validateEmbeddingFailureRecord(record); err != nil {
		return err
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error { return recordEmbeddingFailureTx(ctx, tx, record) })
}

func recordEmbeddingFailureTx(ctx context.Context, tx *sql.Tx, record EmbeddingFailureRecord) error {
	if err := validateEmbeddingFailureBinding(ctx, tx, record); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM content_versions v
		JOIN processing_profiles p ON p.profile_fingerprint=$1 WHERE v.version_id=$2`,
		record.ProcessingProfileFingerprint, record.ContentVersionID).Scan(&count); err != nil {
		return err
	}
	if count != 1 {
		return corestore.ErrNotFound
	}
	suppression, err := loadEmbeddingPurgeSuppressionTx(ctx, tx,
		EmbeddingHeadKey{record.ContentVersionID, record.BindingID, record.InputKind},
		record.ProcessingProfileFingerprint)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return fmt.Errorf("checking embedding failure purge suppression: %w", err)
	}
	if err == nil && suppression.Active {
		return errors.New("embedding failure binding has an active purge suppression")
	}
	if err := validateEmbeddingFailureEligibility(ctx, tx, record); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO embedding_failures(
		content_version_id,profile_fingerprint,binding_id,input_kind,failure_code,failed_at,fencing_token,attachment_id
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(content_version_id,profile_fingerprint,binding_id,input_kind)
	DO UPDATE SET failure_code=excluded.failure_code,failed_at=excluded.failed_at,
	fencing_token=excluded.fencing_token,attachment_id=excluded.attachment_id
	WHERE excluded.fencing_token>embedding_failures.fencing_token OR (
		excluded.fencing_token=embedding_failures.fencing_token AND
		excluded.failure_code=embedding_failures.failure_code AND
		excluded.attachment_id=embedding_failures.attachment_id AND
		excluded.failed_at=embedding_failures.failed_at
	)`, record.ContentVersionID,
		record.ProcessingProfileFingerprint, record.BindingID, record.InputKind,
		record.FailureCode, record.FailedAt, record.FencingToken, record.AttachmentID)
	if err != nil {
		return fmt.Errorf("recording embedding failure: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking embedding failure write: %w", err)
	}
	if changed != 1 {
		return errors.New("recording embedding failure: stale or reused fencing token")
	}
	return nil
}

func validateEmbeddingFailureEligibility(ctx context.Context, query corestore.MetadataQuerier, record EmbeddingFailureRecord) error {
	current, err := embeddingAttachmentEligible(ctx, query, record.ContentVersionID,
		record.ProcessingProfileFingerprint, record.AttachmentID)
	if err != nil {
		return fmt.Errorf("checking embedding failure attachment: %w", err)
	}
	if !current {
		return errors.New("embedding failure attachment is not current")
	}
	var newerHead bool
	if err := query.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM embedding_heads
		WHERE content_version_id=$1 AND profile_fingerprint=$2 AND binding_id=$3 AND input_kind=$4
		AND fencing_token>=$5)`, record.ContentVersionID, record.ProcessingProfileFingerprint,
		record.BindingID, record.InputKind, record.FencingToken).Scan(&newerHead); err != nil {
		return fmt.Errorf("checking embedding failure head fence: %w", err)
	}
	if newerHead {
		return errors.New("embedding failure fencing token is not newer than the published head")
	}
	return nil
}

func validateEmbeddingFailureBinding(ctx context.Context, query corestore.MetadataQuerier, record EmbeddingFailureRecord) error {
	binding, _, err := EmbeddingProfileBindingAuthority(ctx, query, record.ProcessingProfileFingerprint, record.BindingID)
	if err != nil {
		return err
	}
	if binding.InputKind != record.InputKind {
		return errors.New("embedding failure does not match processing profile binding kind")
	}
	return nil
}

func EmbeddingProfileBindingAuthority(ctx context.Context, query corestore.MetadataQuerier, profileFingerprint, bindingID string) (document.EmbeddingBindingV1, document.FingerprintSet, error) {
	record, err := LoadProcessingProfile(ctx, query, profileFingerprint)
	if err != nil {
		return document.EmbeddingBindingV1{}, document.FingerprintSet{}, fmt.Errorf("embedding processing profile: %w", err)
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(record.CanonicalProfile, &profile); err != nil {
		return document.EmbeddingBindingV1{}, document.FingerprintSet{}, fmt.Errorf("decoding embedding processing profile: %w", err)
	}
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	if err != nil || !bytes.Equal(canonical, record.CanonicalProfile) || fingerprints.Profile != profileFingerprint {
		return document.EmbeddingBindingV1{}, document.FingerprintSet{}, errors.New("embedding processing profile is not canonical")
	}
	for _, binding := range profile.Embeddings {
		if binding.Name == bindingID {
			return binding, fingerprints, nil
		}
	}
	return document.EmbeddingBindingV1{}, fingerprints, fmt.Errorf("processing profile binding %q: %w", bindingID, corestore.ErrNotFound)
}

func ValidateEmbeddingSetRecord(record EmbeddingSetRecord) error {
	if err := ValidateCatalogSHA256(record.ID, "embedding set ID"); err != nil {
		return err
	}
	if err := corestore.ValidateUUIDv4(record.VaultID); err != nil {
		return fmt.Errorf("embedding vault ID: %w", err)
	}
	if err := corestore.ValidateUUIDv4(record.ContentVersionID); err != nil {
		return fmt.Errorf("embedding content version ID: %w", err)
	}
	if err := ValidateCatalogSHA256(record.ProcessingProfileFingerprint, "embedding profile fingerprint"); err != nil {
		return err
	}
	if err := ValidateEmbeddingCatalogText(record.BindingID, "embedding binding ID"); err != nil {
		return err
	}
	if err := validateEmbeddingInputKind(record.InputKind); err != nil {
		return err
	}
	if err := validateEmbeddingVectorSpace(record.VectorSpace); err != nil {
		return err
	}
	if err := validateEmbeddingInputGeneration(record.InputGeneration); err != nil {
		return err
	}
	if err := ValidateEmbeddingVectorSet(record.VectorSet, record.VectorSpace, record.InputGeneration); err != nil {
		return err
	}
	if record.InputGeneration.SourceVersionID != record.ContentVersionID ||
		record.InputGeneration.ProcessingProfileFingerprint != record.ProcessingProfileFingerprint {
		return errors.New("embedding generation source/profile membership does not match set")
	}
	return corestore.CheckMetadataTime("embedding set created_at", record.CreatedAt)
}

func validateEmbeddingVectorSpace(record EmbeddingVectorSpaceRecord) error {
	if record.ContractVersion != EmbeddingVectorSpaceContractV1 && record.ContractVersion != EmbeddingVectorSpaceContractV2 {
		return errors.New("embedding vector-space contract version is unsupported")
	}
	for value, subject := range map[string]string{
		record.ID: "vector-space ID", record.DescriptorFingerprint: "descriptor fingerprint",
		record.ModelInputFingerprint: "model-input fingerprint",
	} {
		if err := ValidateCatalogSHA256(value, subject); err != nil {
			return err
		}
	}
	for value, subject := range map[string]string{
		record.ProviderDescriptor: "provider descriptor", record.ProviderRevision: "provider revision",
		record.CompatibilityID: "compatibility ID", record.Metric: "vector metric",
		record.Normalization: "vector normalization", record.ScalarEncoding: "scalar encoding",
		record.DocumentFormatter: "document formatter", record.QueryFormatter: "query formatter",
	} {
		if err := ValidateEmbeddingCatalogText(value, subject); err != nil {
			return err
		}
	}
	if record.Dimensions < 1 || record.Dimensions > MaxEmbeddingDimensions {
		return errors.New("embedding vector-space dimensions are invalid")
	}
	if err := validateEmbeddingVectorSpaceProjection(record); err != nil {
		return err
	}
	return nil
}

func validateEmbeddingVectorSpaceProjection(record EmbeddingVectorSpaceRecord) error {
	descriptor, err := document.NewEmbeddingDescriptor(record.Descriptor)
	if err != nil || !reflect.DeepEqual(descriptor, record.Descriptor) {
		return errors.New("embedding vector-space E1 descriptor is not canonical")
	}
	if record.ProviderDescriptor != descriptor.ID || record.ProviderRevision != descriptor.ModelRevision ||
		record.DescriptorFingerprint != descriptor.Fingerprint || record.CompatibilityID != descriptor.CompatibilityID ||
		record.Dimensions != descriptor.Dimension || record.Metric != descriptor.Metric ||
		record.Normalization != descriptor.Normalization || record.ScalarEncoding != descriptor.ScalarEncoding ||
		record.DocumentFormatter != descriptor.DocumentFormatter || record.QueryFormatter != descriptor.QueryFormatter ||
		record.ModelInputFingerprint != descriptor.ModelInput.Fingerprint {
		return errors.New("embedding vector-space projection does not match canonical E1 descriptor")
	}
	return nil
}

func validateEmbeddingInputGeneration(record EmbeddingInputGenerationRecord) error {
	if err := corestore.ValidateUUIDv4(record.SourceVersionID); err != nil {
		return fmt.Errorf("source version ID: %w", err)
	}
	if record.AdmissionOrigin != "" && record.AdmissionOrigin != EmbeddingAdmissionOriginExplicit && record.AdmissionOrigin != EmbeddingAdmissionOriginAutomaticWatch {
		return errors.New("invalid embedding admission origin")
	}
	for value, subject := range map[string]string{
		record.ID:                           "input-generation ID",
		record.ProcessingProfileFingerprint: "input-generation profile fingerprint",
		record.EvidenceFingerprint:          "evidence fingerprint", record.TokenizerFingerprint: "tokenizer fingerprint",
		record.ChunkPolicyFingerprint: "chunk policy fingerprint", record.FormatterFingerprint: "formatter fingerprint",
		record.GenerationChecksum: "input-generation checksum",
	} {
		if err := ValidateCatalogSHA256(value, subject); err != nil {
			return err
		}
	}
	if record.GenerationBlobHash != "" {
		if err := ValidateCatalogSHA256(record.GenerationBlobHash, "input-generation blob hash"); err != nil {
			return err
		}
		if record.GenerationEncodedSize < 2 || record.GenerationEncodedSize > 64<<20 {
			return errors.New("input-generation encoded size is invalid")
		}
	} else if record.GenerationEncodedSize != 0 {
		return errors.New("input-generation blob size requires a blob hash")
	}
	if record.AttachmentContextFingerprint != "" {
		if err := ValidateCatalogSHA256(record.AttachmentContextFingerprint, "attachment-context fingerprint"); err != nil {
			return err
		}
		if record.AttachmentID == "" {
			return errors.New("attachment context requires an attachment identity")
		}
	}
	if record.AttachmentID != "" {
		if err := ValidateCatalogSHA256(record.AttachmentID, "embedding attachment ID"); err != nil {
			return err
		}
	}
	if len(record.Inputs) < 1 || len(record.Inputs) > MaxEmbeddingCatalogRows {
		return errors.New("embedding input generation count is invalid")
	}
	seen := make(map[string]struct{}, len(record.Inputs))
	for _, input := range record.Inputs {
		if err := ValidateEmbeddingCatalogText(input.ID, "embedding input ID"); err != nil {
			return err
		}
		if err := ValidateCatalogSHA256(input.RenderedChecksum, "rendered input checksum"); err != nil {
			return err
		}
		if _, duplicate := seen[input.ID]; duplicate {
			return errors.New("embedding input generation contains duplicate input IDs")
		}
		seen[input.ID] = struct{}{}
	}
	return corestore.CheckMetadataTime("input-generation created_at", record.CreatedAt)
}

func ValidateEmbeddingVectorSet(vectorSet EmbeddingVectorSetRecord, space EmbeddingVectorSpaceRecord, generation EmbeddingInputGenerationRecord) error {
	if vectorSet.ContractVersion != EmbeddingVectorSetContractV1 {
		return errors.New("embedding vector-set contract version is unsupported")
	}
	for value, subject := range map[string]string{
		vectorSet.ID: "vector-set ID", vectorSet.PayloadBlobHash: "vector payload blob hash",
		vectorSet.PayloadChecksum: "vector payload checksum", vectorSet.ManifestChecksum: "vector manifest checksum",
		vectorSet.VectorSpaceID: "vector-set vector-space ID",
	} {
		if err := ValidateCatalogSHA256(value, subject); err != nil {
			return err
		}
	}
	if vectorSet.RowCount != len(vectorSet.Rows) || (vectorSet.RowCount != len(generation.Inputs) && generation.ChunkPolicyFingerprint != FaceEmbeddingPolicyFingerprint()) ||
		vectorSet.RowCount < 1 || vectorSet.RowCount > MaxEmbeddingCatalogRows {
		return errors.New("embedding vector-set row count does not match input generation")
	}
	if vectorSet.ID != vectorSet.PayloadChecksum {
		return errors.New("embedding vector-set ID does not match payload checksum")
	}
	if vectorSet.Dimensions != space.Dimensions || vectorSet.VectorSpaceID != space.ID {
		return errors.New("embedding vector-set dimensions do not match vector space")
	}
	if vectorSet.PayloadSize < 1 || vectorSet.PayloadSize > 64<<20 {
		return errors.New("embedding vector payload size is invalid")
	}
	inputs := make(map[string]struct{}, len(generation.Inputs))
	for _, input := range generation.Inputs {
		inputs[input.ID] = struct{}{}
	}
	seenRows := make(map[string]struct{}, len(vectorSet.Rows))
	seenInputs := make(map[string]struct{}, len(vectorSet.Rows))
	for index, row := range vectorSet.Rows {
		if err := ValidateEmbeddingCatalogText(row.RowID, "embedding vector row ID"); err != nil {
			return err
		}
		if err := ValidateCatalogSHA256(row.Checksum, "embedding vector row checksum"); err != nil {
			return err
		}
		if row.Dimensions != space.Dimensions {
			return errors.New("embedding vector row dimension mismatch")
		}
		if _, expected := inputs[row.InputID]; !expected {
			return errors.New("embedding vector set contains an unexpected input row")
		}
		if _, duplicate := seenRows[row.RowID]; duplicate {
			return errors.New("embedding vector set contains duplicate row IDs")
		}
		if _, duplicate := seenInputs[row.InputID]; duplicate {
			return errors.New("embedding vector set contains duplicate input rows")
		}
		if row.RowID != row.InputID {
			return errors.New("embedding vector row ID does not match canonical input key")
		}
		expectedIndex := index
		if generation.ChunkPolicyFingerprint == FaceEmbeddingPolicyFingerprint() {
			expectedIndex = slices.IndexFunc(generation.Inputs, func(input EmbeddingInputReference) bool { return input.ID == row.InputID })
			if expectedIndex < 0 || index > 0 && vectorSet.Rows[index-1].InputID >= row.InputID {
				return errors.New("face vector rows must follow input order")
			}
		}
		if row.InputID != generation.Inputs[expectedIndex].ID || row.Checksum != generation.Inputs[expectedIndex].RenderedChecksum {
			return errors.New("embedding vector rows do not match ordered generation inputs and checksums")
		}
		seenRows[row.RowID], seenInputs[row.InputID] = struct{}{}, struct{}{}
	}
	if EmbeddingVectorManifestChecksum(vectorSet.Rows) != vectorSet.ManifestChecksum {
		return errors.New("embedding vector-set manifest checksum mismatch")
	}
	return nil
}

func EmbeddingVectorManifestChecksum(rows []EmbeddingVectorRowRecord) string {
	hash := sha256.New()
	for _, row := range rows {
		_, _ = hash.Write([]byte(row.RowID))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(row.InputID))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(strconv.Itoa(row.Dimensions)))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(row.Checksum))
		_, _ = hash.Write([]byte{'\n'})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func validateEmbeddingGenerationEvidence(record EmbeddingInputGenerationRecord, generationJSON, evidenceJSON []byte) error {
	if len(evidenceJSON) == 0 || len(evidenceJSON) > 64<<20 {
		return errors.New("embedding generation requires bounded canonical evidence bytes")
	}
	if hashCatalogBytes(evidenceJSON) != record.EvidenceFingerprint {
		return errors.New("embedding generation canonical evidence hash mismatch")
	}
	var evidence document.NormalizedEvidenceV1
	if err := json.Unmarshal(evidenceJSON, &evidence, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("decoding embedding generation evidence: %w", err)
	}
	var generation document.EmbeddingInputGeneration
	if err := json.Unmarshal(generationJSON, &generation); err != nil {
		return err
	}
	return generation.ValidateEvidence(evidence)
}

func requireEmbeddingPhysicalAuthorityTx(ctx context.Context, tx *sql.Tx, record EmbeddingSetRecord) error {
	var source string
	if err := tx.QueryRowContext(ctx, `SELECT blob_hash FROM content_versions WHERE version_id=$1`,
		record.ContentVersionID).Scan(&source); err != nil {
		return fmt.Errorf("reading embedding source blob: %w", err)
	}
	hashes := []string{source, record.VectorSet.PayloadBlobHash, record.InputGeneration.GenerationBlobHash}
	if record.InputGeneration.GenerationBlobHash != "" {
		hashes = append(hashes, record.InputGeneration.EvidenceFingerprint)
	}
	for _, hash := range hashes {
		if hash == "" {
			continue // Original-file inputs have no separate generation artifact.
		}
		if _, err := corestore.RequirePhysicalAuthorityTx(ctx, tx, hash); err != nil {
			return fmt.Errorf("validating embedding blob physical authority: %w", err)
		}
	}
	return nil
}

func ValidateEmbeddingSetFencesTx(ctx context.Context, tx *sql.Tx, record EmbeddingSetRecord) error {
	profileRecord, err := LoadProcessingProfile(ctx, tx, record.ProcessingProfileFingerprint)
	if err != nil {
		return fmt.Errorf("embedding set processing profile: %w", err)
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(profileRecord.CanonicalProfile, &profile); err != nil {
		return fmt.Errorf("decoding embedding processing profile: %w", err)
	}
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	if err != nil || !bytes.Equal(canonical, profileRecord.CanonicalProfile) || fingerprints.Profile != record.ProcessingProfileFingerprint {
		return errors.New("embedding processing profile authority is not canonical")
	}
	var binding *document.EmbeddingBindingV1
	for index := range profile.Embeddings {
		if profile.Embeddings[index].Name == record.BindingID {
			binding = &profile.Embeddings[index]
			break
		}
	}
	if binding == nil {
		return fmt.Errorf("processing profile binding %q does not exist", record.BindingID)
	}
	if err := validateEmbeddingBindingAuthority(record, *binding, fingerprints); err != nil {
		return err
	}
	var versionCount, blobCount, blobSize int64
	if err := tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM content_versions WHERE version_id=$1),
		(SELECT COUNT(*) FROM blobs WHERE hash=$2),
		COALESCE((SELECT size FROM blobs WHERE hash=$3),-1)`, record.ContentVersionID,
		record.VectorSet.PayloadBlobHash, record.VectorSet.PayloadBlobHash).Scan(&versionCount, &blobCount, &blobSize); err != nil {
		return err
	}
	if versionCount != 1 || blobCount != 1 || blobSize != int64(len(record.VectorSet.Payload)) {
		return errors.New("embedding set references a missing source version or exact vector payload")
	}
	if record.InputKind == document.EmbeddingInputRenditionChunk {
		var generationBlobCount, generationBlobSize int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(size),-1) FROM blobs WHERE hash=$1`,
			record.InputGeneration.GenerationBlobHash).Scan(&generationBlobCount, &generationBlobSize); err != nil {
			return err
		}
		if generationBlobCount != 1 || generationBlobSize != int64(len(record.InputGeneration.GenerationJSON)) {
			return errors.New("embedding set references a missing exact E2 generation artifact")
		}
		if err := validateEmbeddingGenerationEvidence(record.InputGeneration,
			record.InputGeneration.GenerationJSON, record.InputGeneration.EvidenceJSON); err != nil {
			return err
		}
		var evidenceSize int64
		if err := tx.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash=$1`,
			record.InputGeneration.EvidenceFingerprint).Scan(&evidenceSize); err != nil {
			return fmt.Errorf("reading embedding evidence blob: %w", err)
		}
		if evidenceSize != int64(len(record.InputGeneration.EvidenceJSON)) {
			return errors.New("embedding evidence blob size mismatch")
		}
	}
	if record.InputKind == document.EmbeddingInputRenditionChunk && record.InputGeneration.AttachmentID == "" {
		return errors.New("chunk embedding set requires rendition attachment authority")
	}
	if record.InputKind == document.EmbeddingInputFace {
		if err := validateFaceEmbeddingPreviewTx(ctx, tx, record.InputGeneration); err != nil {
			return err
		}
	}
	if record.InputKind == document.EmbeddingInputImage {
		if err := validateImageEmbeddingPreviewTx(ctx, tx, record.InputGeneration); err != nil {
			return err
		}
	}
	if record.InputKind == document.EmbeddingInputOriginalFile {
		if record.InputGeneration.AttachmentID != "" || len(record.InputGeneration.GenerationJSON) != 0 || len(record.InputGeneration.EvidenceJSON) != 0 ||
			record.InputGeneration.GenerationBlobHash != "" || record.InputGeneration.GenerationEncodedSize != 0 ||
			len(record.InputGeneration.Inputs) != 1 {
			return errors.New("original-file input authority cannot claim rendition attachment or E2 generation")
		}
		var sourceHash string
		if err := tx.QueryRowContext(ctx, `SELECT blob_hash FROM content_versions WHERE version_id=$1`, record.ContentVersionID).Scan(&sourceHash); err != nil {
			return err
		}
		if record.InputGeneration.GenerationChecksum != sourceHash ||
			record.InputGeneration.Inputs[0] != (EmbeddingInputReference{ID: record.ContentVersionID, RenderedChecksum: sourceHash}) {
			return errors.New("original-file input authority must name the exact source version bytes")
		}
	} else if record.InputGeneration.AttachmentID != "" {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM rendition_attachments
			WHERE attachment_id=$1 AND content_version_id=$2 AND profile_fingerprint=$3`,
			record.InputGeneration.AttachmentID, record.ContentVersionID,
			record.ProcessingProfileFingerprint).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return errors.New("embedding generation attachment fence does not match source/profile")
		}
		var evidenceChecksum, sourceHash string
		if err := tx.QueryRowContext(ctx, `SELECT b.evidence_checksum,b.source_sha256
			FROM rendition_attachments a JOIN rendition_builds b ON b.build_id=a.build_id
			WHERE a.attachment_id=$1`, record.InputGeneration.AttachmentID).Scan(&evidenceChecksum, &sourceHash); err != nil {
			return err
		}
		var generation document.EmbeddingInputGeneration
		if err := json.Unmarshal(record.InputGeneration.GenerationJSON, &generation); err != nil {
			return err
		}
		if generation.EvidenceChecksum != evidenceChecksum {
			return errors.New("E2 generation evidence checksum does not match attachment authority")
		}
		var contentHash string
		if err := tx.QueryRowContext(ctx, `SELECT blob_hash FROM content_versions WHERE version_id=$1`, record.ContentVersionID).Scan(&contentHash); err != nil {
			return err
		}
		if contentHash != sourceHash {
			return errors.New("E2 attachment source does not match content version")
		}
	}
	return nil
}

func validateEmbeddingBindingAuthority(record EmbeddingSetRecord, binding document.EmbeddingBindingV1, fingerprints document.FingerprintSet) error {
	space := record.VectorSpace
	if record.InputKind != binding.InputKind || record.EmbeddingInputFingerprint != fingerprints.EmbeddingInput[binding.Name] ||
		(space.ContractVersion == EmbeddingVectorSpaceContractV1 && space.ID != fingerprints.VectorSpace[binding.Name]) {
		return errors.New("embedding set does not match processing profile binding identity")
	}
	descriptor := space.Descriptor
	if space.ContractVersion == EmbeddingVectorSpaceContractV1 && (descriptor.Fingerprint != binding.Descriptor.Fingerprint || string(descriptor.TrustBoundary) != binding.TrustBoundary) {
		return errors.New("E1 descriptor does not match exact processing profile embedding binding")
	}
	if descriptor.ID != binding.Descriptor.ID || descriptor.Model != binding.Model || descriptor.Dimension != binding.Dimensions ||
		descriptor.Metric != binding.Metric || descriptor.Normalization != binding.Normalization || descriptor.ScalarEncoding != binding.ScalarEncoding ||
		descriptor.DocumentFormatter != binding.DocumentFormatter || descriptor.QueryFormatter != binding.QueryFormatter ||
		descriptor.CompatibilityID != binding.CompatibilityID || descriptor.ModelInput != binding.ModelInput || !slices.Contains(descriptor.InputKinds, binding.InputKind) {
		return errors.New("embedding descriptor differs from binding")
	}
	if record.InputKind == document.EmbeddingInputFace {
		if err := ValidateFaceEmbeddingGeneration(record.InputGeneration, binding.Name); err != nil {
			return err
		}
	}
	if record.InputKind == document.EmbeddingInputImage {
		if err := ValidateImageEmbeddingGeneration(record.InputGeneration, binding.Name); err != nil {
			return err
		}
	}
	if record.InputKind == document.EmbeddingInputRenditionChunk {
		if len(record.InputGeneration.GenerationJSON) == 0 {
			return nil
		}
		var generation document.EmbeddingInputGeneration
		if err := json.Unmarshal(record.InputGeneration.GenerationJSON, &generation); err != nil {
			return err
		}
		if binding.Chunk == nil || generation.ModelInputFingerprint != binding.ModelInput.Fingerprint ||
			generation.LexicalEvidenceFingerprint != fingerprints.EvidenceLexical ||
			generation.Chunk != *binding.Chunk ||
			generation.MaxInputTokens != binding.MaxInputTokens ||
			generation.MaxInputBytes != binding.MaxInputBytes {
			return errors.New("E2 generation does not match exact processing profile embedding binding")
		}
		if _, err := generation.ToEmbeddingInputs(binding.ModelInput); err != nil {
			return fmt.Errorf("E2 generation model-input contract: %w", err)
		}
		for _, input := range generation.Inputs {
			if input.ContentTokens > binding.Chunk.MaxTokens {
				return errors.New("E2 generation exceeds processing profile chunk token bound")
			}
		}
	}
	return nil
}

func insertVectorSpaceTx(ctx context.Context, tx *sql.Tx, record EmbeddingVectorSpaceRecord, postgres bool) error {
	descriptorJSON, err := encodeCanonicalEmbeddingDescriptor(record.Descriptor)
	if err != nil {
		return fmt.Errorf("encoding E1 descriptor: %w", err)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO embedding_vector_spaces(
		vector_space_id,contract_version,descriptor_json,
		provider_descriptor,provider_revision,
		descriptor_fingerprint,compatibility_id,dimensions,metric,normalization,
		scalar_encoding,document_formatter,query_formatter,model_input_fingerprint
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) ON CONFLICT DO NOTHING`, record.ID, record.ContractVersion, descriptorJSON,
		corestore.StoredString(postgres, record.ProviderDescriptor), corestore.StoredString(postgres, record.ProviderRevision), record.DescriptorFingerprint,
		corestore.StoredString(postgres, record.CompatibilityID), record.Dimensions, record.Metric, record.Normalization,
		record.ScalarEncoding, corestore.StoredString(postgres, record.DocumentFormatter), corestore.StoredString(postgres, record.QueryFormatter),
		record.ModelInputFingerprint)
	if err != nil {
		return fmt.Errorf("inserting embedding vector space: %w", err)
	}
	inserted, _ := result.RowsAffected()
	if inserted == 0 {
		stored, err := LoadVectorSpaceTx(ctx, tx, record.ID)
		if err != nil || stored.ContractVersion != record.ContractVersion || !SameEmbeddingVectorSemantics(stored.Descriptor, record.Descriptor) ||
			(record.ContractVersion == EmbeddingVectorSpaceContractV1 && !reflect.DeepEqual(stored, record)) {
			return fmt.Errorf("embedding vector space %s names different immutable authority", record.ID)
		}
	}
	return nil
}

func InsertInputGenerationTx(ctx context.Context, tx *sql.Tx, record EmbeddingInputGenerationRecord, postgres bool) error {
	var attachment any
	if record.AttachmentID != "" {
		attachment = record.AttachmentID
	}
	hasOrigin, err := embeddingInputGenerationHasAdmissionOrigin(ctx, tx)
	if err != nil {
		return err
	}
	columns := `INSERT INTO embedding_input_generations(
		generation_id,generation_blob_hash,generation_encoded_size,generation_checksum,source_version_id,profile_fingerprint,
		evidence_fingerprint,tokenizer_fingerprint,chunk_policy_fingerprint,
		formatter_fingerprint,attachment_context_fingerprint,attachment_id,
		input_count,created_at`
	values := `) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`
	args := []any{record.ID, nullableCatalogString(record.GenerationBlobHash), record.GenerationEncodedSize, record.GenerationChecksum,
		record.SourceVersionID, record.ProcessingProfileFingerprint, record.EvidenceFingerprint,
		record.TokenizerFingerprint, record.ChunkPolicyFingerprint, record.FormatterFingerprint,
		record.AttachmentContextFingerprint, attachment,
		len(record.Inputs), record.CreatedAt}
	if hasOrigin {
		columns += `,admission_origin`
		values = `) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`
		args = append(args, record.AdmissionOrigin)
	}
	result, err := tx.ExecContext(ctx, columns+values+` ON CONFLICT DO NOTHING`, args...)
	if err != nil {
		return fmt.Errorf("inserting embedding input generation: %w", err)
	}
	inserted, _ := result.RowsAffected()
	if inserted == 0 {
		stored, err := LoadInputGenerationTx(ctx, tx, record.ID)
		// Admission origin belongs to the consent authority of a job, not to
		// the immutable E2 bytes. Explicit processing may resume a generation
		// first admitted by the watch lane; preserve the stored origin.
		storedComparable := stored
		recordComparable := record
		storedComparable.AdmissionOrigin = ""
		recordComparable.AdmissionOrigin = ""
		if err != nil || !reflect.DeepEqual(storedComparable, recordComparable) {
			return fmt.Errorf("embedding input generation %s names different immutable authority", record.ID)
		}
		return nil
	}
	for order, input := range record.Inputs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO embedding_generation_inputs(
			generation_id,input_id,input_order,rendered_checksum) VALUES($1,$2,$3,$4)`,
			record.ID, corestore.StoredString(postgres, input.ID), order, input.RenderedChecksum); err != nil {
			return fmt.Errorf("inserting embedding input: %w", err)
		}
	}
	return nil
}

func insertVectorSetTx(ctx context.Context, tx *sql.Tx, record EmbeddingVectorSetRecord, postgres bool) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO embedding_vector_sets(
		vector_set_id,contract_version,vector_space_id,payload_blob_hash,payload_size,payload_checksum,
		manifest_checksum,row_count,dimensions) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING`, record.ID,
		record.ContractVersion, record.VectorSpaceID, record.PayloadBlobHash, record.PayloadSize, record.PayloadChecksum,
		record.ManifestChecksum, record.RowCount, record.Dimensions)
	if err != nil {
		return fmt.Errorf("inserting embedding vector set: %w", err)
	}
	inserted, _ := result.RowsAffected()
	if inserted == 0 {
		stored, err := loadVectorSetTx(ctx, tx, record.ID)
		if err != nil || !reflect.DeepEqual(stored, record) {
			return fmt.Errorf("embedding vector set %s names different immutable authority", record.ID)
		}
		return nil
	}
	for order, row := range record.Rows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO embedding_vector_rows(
			vector_set_id,row_id,row_order,input_id,dimensions,checksum) VALUES($1,$2,$3,$4,$5,$6)`,
			record.ID, corestore.StoredString(postgres, row.RowID), order, corestore.StoredString(postgres, row.InputID), row.Dimensions, row.Checksum); err != nil {
			return fmt.Errorf("inserting embedding vector row: %w", err)
		}
	}
	return nil
}

func LoadEmbeddingSetTx(ctx context.Context, tx corestore.MetadataQuerier, id string) (EmbeddingSetRecord, error) {
	records, err := LoadEmbeddingSetsTx(ctx, tx, []string{id})
	if err != nil {
		return EmbeddingSetRecord{}, err
	}
	record, ok := records[id]
	if !ok {
		return record, corestore.ErrNotFound
	}
	return record, nil
}

func LoadEmbeddingSetsTx(ctx context.Context, tx corestore.MetadataQuerier, ids []string) (map[string]EmbeddingSetRecord, error) {
	if len(ids) == 0 {
		return map[string]EmbeddingSetRecord{}, nil
	}
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	records := map[string]EmbeddingSetRecord{}
	var inputs, vectors []string
	err := QueryInChunks(ctx, tx, `SELECT embedding_set_id,vault_uid,binding_id,input_kind,
 content_version_id,profile_fingerprint,embedding_input_fingerprint,vector_space_id,input_generation_id,
 vector_set_id,created_at FROM embedding_sets WHERE embedding_set_id IN (`, ids, func(rows *sql.Rows) error {
		var r EmbeddingSetRecord
		if err := rows.Scan(&r.ID, &r.VaultID, &r.BindingID, &r.InputKind, &r.ContentVersionID, &r.ProcessingProfileFingerprint, &r.EmbeddingInputFingerprint, &r.VectorSpace.ID, &r.InputGeneration.ID, &r.VectorSet.ID, &r.CreatedAt); err != nil {
			return err
		}
		records[r.ID] = r
		inputs = append(inputs, r.InputGeneration.ID)
		vectors = append(vectors, r.VectorSet.ID)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("loading embedding set: %w", err)
	}
	generations, err := loadInputGenerationsTx(ctx, tx, inputs)
	if err != nil {
		return nil, err
	}
	sets, err := loadVectorSetsTx(ctx, tx, vectors)
	if err != nil {
		return nil, err
	}
	spaces := map[string]EmbeddingVectorSpaceRecord{}
	for id, r := range records {
		space, ok := spaces[r.VectorSpace.ID]
		if !ok {
			space, err = LoadVectorSpaceTx(ctx, tx, r.VectorSpace.ID)
			if err != nil {
				return nil, err
			}
			spaces[space.ID] = space
		}
		r.VectorSpace = space
		if r.InputGeneration, ok = generations[r.InputGeneration.ID]; !ok {
			return nil, corestore.ErrNotFound
		}
		if r.VectorSet, ok = sets[r.VectorSet.ID]; !ok {
			return nil, corestore.ErrNotFound
		}
		records[id] = r
	}
	return records, nil
}

func LoadVectorSpaceTx(ctx context.Context, tx corestore.MetadataQuerier, id string) (EmbeddingVectorSpaceRecord, error) {
	var record EmbeddingVectorSpaceRecord
	var descriptorJSON []byte
	err := tx.QueryRowContext(ctx, `SELECT vector_space_id,contract_version,
		descriptor_json,provider_descriptor,provider_revision,descriptor_fingerprint,compatibility_id,
		dimensions,metric,normalization,scalar_encoding,document_formatter,query_formatter,
		model_input_fingerprint FROM embedding_vector_spaces WHERE vector_space_id=$1`, id).Scan(
		&record.ID, &record.ContractVersion, &descriptorJSON, &record.ProviderDescriptor, &record.ProviderRevision,
		&record.DescriptorFingerprint, &record.CompatibilityID, &record.Dimensions, &record.Metric,
		&record.Normalization, &record.ScalarEncoding, &record.DocumentFormatter,
		&record.QueryFormatter, &record.ModelInputFingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return record, corestore.ErrNotFound
	}
	if err == nil {
		record.Descriptor, err = decodeCanonicalEmbeddingDescriptor(descriptorJSON)
	}
	return record, err
}

func encodeCanonicalEmbeddingDescriptor(descriptor document.EmbeddingDescriptor) ([]byte, error) {
	canonical, err := document.NewEmbeddingDescriptor(descriptor)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(canonical, descriptor) {
		return nil, errors.New("E1 descriptor is not canonical")
	}
	encoded, err := json.Marshal(canonical, json.Deterministic(true), json.FormatNilSliceAsNull(true), jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
	if err != nil {
		return nil, err
	}
	if len(encoded) < 2 || len(encoded) > maxEmbeddingDescriptorJSON {
		return nil, errors.New("E1 descriptor JSON exceeds bounds")
	}
	return encoded, nil
}

func decodeCanonicalEmbeddingDescriptor(data []byte) (document.EmbeddingDescriptor, error) {
	if len(data) < 2 || len(data) > maxEmbeddingDescriptorJSON {
		return document.EmbeddingDescriptor{}, errors.New("E1 descriptor JSON exceeds bounds")
	}
	var descriptor document.EmbeddingDescriptor
	if err := json.Unmarshal(data, &descriptor, json.RejectUnknownMembers(true)); err != nil {
		return document.EmbeddingDescriptor{}, fmt.Errorf("decoding strict E1 descriptor JSON: %w", err)
	}
	encoded, err := encodeCanonicalEmbeddingDescriptor(descriptor)
	if err != nil {
		return document.EmbeddingDescriptor{}, err
	}
	if !bytes.Equal(encoded, data) {
		return document.EmbeddingDescriptor{}, errors.New("E1 descriptor JSON is not the canonical staged encoding")
	}
	return descriptor, nil
}

func LoadInputGenerationTx(ctx context.Context, tx corestore.MetadataQuerier, id string) (EmbeddingInputGenerationRecord, error) {
	records, err := loadInputGenerationsTx(ctx, tx, []string{id})
	if err != nil {
		return EmbeddingInputGenerationRecord{}, err
	}
	record, ok := records[id]
	if !ok {
		return record, corestore.ErrNotFound
	}
	return record, nil
}

func loadInputGenerationsTx(ctx context.Context, tx corestore.MetadataQuerier, ids []string) (map[string]EmbeddingInputGenerationRecord, error) {
	if len(ids) == 0 {
		return map[string]EmbeddingInputGenerationRecord{}, nil
	}
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	records := map[string]EmbeddingInputGenerationRecord{}
	counts := map[string]int{}
	hasOrigin, err := embeddingInputGenerationHasAdmissionOrigin(ctx, tx)
	if err != nil {
		return nil, err
	}
	columns := `SELECT generation_id,COALESCE(generation_blob_hash,''),generation_encoded_size,generation_checksum,source_version_id,
 profile_fingerprint,evidence_fingerprint,tokenizer_fingerprint,chunk_policy_fingerprint,formatter_fingerprint,attachment_context_fingerprint,
	COALESCE(attachment_id,''),input_count,created_at`
	if hasOrigin {
		columns += `,admission_origin`
	}
	columns += ` FROM embedding_input_generations WHERE generation_id IN (`
	err = QueryInChunks(ctx, tx, columns, ids, func(rows *sql.Rows) error {
		var r EmbeddingInputGenerationRecord
		var count int
		values := []any{&r.ID, &r.GenerationBlobHash, &r.GenerationEncodedSize, &r.GenerationChecksum, &r.SourceVersionID, &r.ProcessingProfileFingerprint, &r.EvidenceFingerprint, &r.TokenizerFingerprint, &r.ChunkPolicyFingerprint, &r.FormatterFingerprint, &r.AttachmentContextFingerprint, &r.AttachmentID, &count, &r.CreatedAt}
		if hasOrigin {
			values = append(values, &r.AdmissionOrigin)
		}
		if err := rows.Scan(values...); err != nil {
			return err
		}
		records[r.ID], counts[r.ID] = r, count
		return nil
	})
	if err != nil {
		return nil, err
	}
	for chunk := range slices.Chunk(ids, PhotoSelectionChunkSize) {
		err = corestore.QueryRows(ctx, tx, `SELECT generation_id,input_id,rendered_checksum FROM embedding_generation_inputs WHERE generation_id IN (`+corestore.NumberedPlaceholders(len(chunk), 0)+`) ORDER BY generation_id,input_order`, auditstore.AnyArgs(chunk), func(rows *sql.Rows) error {
			var id string
			var input EmbeddingInputReference
			if err := rows.Scan(&id, &input.ID, &input.RenderedChecksum); err != nil {
				return err
			}
			r := records[id]
			r.Inputs = append(r.Inputs, input)
			if len(r.Inputs) > MaxEmbeddingCatalogRows {
				return errors.New("embedding input generation exceeds bounded count")
			}
			records[id] = r
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for id, r := range records {
		if len(r.Inputs) != counts[id] {
			return nil, errors.New("embedding input generation count is corrupt")
		}
	}
	return records, nil
}

// Released SQLite layouts before schema 50 have no admission_origin column.
// Probe the column directly so this helper remains valid on PostgreSQL, whose
// transaction paths do not expose SQLite's pragma_table_info table function.
func embeddingInputGenerationHasAdmissionOrigin(ctx context.Context, query corestore.MetadataQuerier) (bool, error) {
	rows, err := query.QueryContext(ctx, `SELECT admission_origin FROM embedding_input_generations LIMIT 0`)
	if err == nil {
		defer func() { _ = rows.Close() }()
		if err := rows.Err(); err != nil {
			return false, err
		}
		return true, nil
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "admission_origin") &&
		(strings.Contains(message, "no such column") || strings.Contains(message, "does not exist")) {
		return false, nil
	}
	return false, err
}

// Released SQLite layouts before schema 50 have no embedding_explicit_requests table.
func embeddingHasExplicitRequestsTable(ctx context.Context, query corestore.MetadataQuerier) (bool, error) {
	rows, err := query.QueryContext(ctx, `SELECT 1 FROM embedding_explicit_requests LIMIT 0`)
	if err == nil {
		defer func() { _ = rows.Close() }()
		if err := rows.Err(); err != nil {
			return false, err
		}
		return true, nil
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "embedding_explicit_requests") &&
		(strings.Contains(message, "no such table") || strings.Contains(message, "does not exist")) {
		return false, nil
	}
	return false, err
}

func loadVectorSetTx(ctx context.Context, tx corestore.MetadataQuerier, id string) (EmbeddingVectorSetRecord, error) {
	records, err := loadVectorSetsTx(ctx, tx, []string{id})
	if err != nil {
		return EmbeddingVectorSetRecord{}, err
	}
	record, ok := records[id]
	if !ok {
		return record, corestore.ErrNotFound
	}
	return record, nil
}

func loadVectorSetsTx(ctx context.Context, tx corestore.MetadataQuerier, ids []string) (map[string]EmbeddingVectorSetRecord, error) {
	if len(ids) == 0 {
		return map[string]EmbeddingVectorSetRecord{}, nil
	}
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	records := map[string]EmbeddingVectorSetRecord{}
	err := QueryInChunks(ctx, tx, `SELECT vector_set_id,contract_version,vector_space_id,payload_blob_hash,payload_size,payload_checksum,manifest_checksum,row_count,dimensions FROM embedding_vector_sets WHERE vector_set_id IN (`, ids, func(rows *sql.Rows) error {
		var r EmbeddingVectorSetRecord
		if err := rows.Scan(&r.ID, &r.ContractVersion, &r.VectorSpaceID, &r.PayloadBlobHash, &r.PayloadSize, &r.PayloadChecksum, &r.ManifestChecksum, &r.RowCount, &r.Dimensions); err != nil {
			return err
		}
		if r.RowCount < 1 || r.RowCount > MaxEmbeddingCatalogRows {
			return errors.New("embedding vector-set count is corrupt")
		}
		records[r.ID] = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	for chunk := range slices.Chunk(ids, PhotoSelectionChunkSize) {
		err = corestore.QueryRows(ctx, tx, `SELECT vector_set_id,row_id,input_id,dimensions,checksum FROM embedding_vector_rows WHERE vector_set_id IN (`+corestore.NumberedPlaceholders(len(chunk), 0)+`) ORDER BY vector_set_id,row_order`, auditstore.AnyArgs(chunk), func(rows *sql.Rows) error {
			var id string
			var row EmbeddingVectorRowRecord
			if err := rows.Scan(&id, &row.RowID, &row.InputID, &row.Dimensions, &row.Checksum); err != nil {
				return err
			}
			r := records[id]
			r.Rows = append(r.Rows, row)
			if len(r.Rows) > r.RowCount {
				return errors.New("embedding vector-set rows exceed declared count")
			}
			records[id] = r
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for _, r := range records {
		if len(r.Rows) != r.RowCount || EmbeddingVectorManifestChecksum(r.Rows) != r.ManifestChecksum {
			return nil, errors.New("embedding vector-set manifest is corrupt")
		}
	}
	return records, nil
}

func embeddingSetEligibleTx(ctx context.Context, tx *sql.Tx, set EmbeddingSetRecord) (bool, error) {
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM content_versions v
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id AND n.trashed_at IS NULL
		WHERE v.version_id=$1`, set.ContentVersionID).Scan(&live); err != nil {
		return false, err
	}
	if live != 1 {
		return false, nil
	}
	if set.InputKind == document.EmbeddingInputFace {
		if err := validateFaceEmbeddingGenerationTx(ctx, tx, set.InputGeneration, set.BindingID); err != nil {
			if errors.Is(err, ErrEmbeddingJobFenced) || errors.Is(err, corestore.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
	}
	if set.InputKind == document.EmbeddingInputImage {
		if err := validateImageEmbeddingGenerationTx(ctx, tx, set.InputGeneration, set.BindingID); err != nil {
			if errors.Is(err, ErrEmbeddingJobFenced) || errors.Is(err, corestore.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
	}
	return embeddingAttachmentEligible(ctx, tx, set.ContentVersionID,
		set.ProcessingProfileFingerprint, set.InputGeneration.AttachmentID)
}

// Heads and failures share the attachment fence, including during restore.
// Source visibility is checked on publication, not restore: historical and
// trashed versions may retain their independently published heads.
func embeddingAttachmentEligible(ctx context.Context, tx corestore.MetadataQuerier, versionID, profileFingerprint, attachmentID string) (bool, error) {
	var eligible bool
	err := tx.QueryRowContext(ctx, `SELECT `+EmbeddingAttachmentEligibilitySQL("$1", "$2", "$3"),
		versionID, profileFingerprint, attachmentID).Scan(&eligible)
	return eligible, err
}

func EmbeddingAttachmentEligibilitySQL(version, profile, attachment string) string {
	return `((SELECT COUNT(*) FROM rendition_heads h
		JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		WHERE h.content_version_id=` + version + ` AND h.profile_fingerprint=` + profile + ` AND h.attachment_id=` + attachment + `)=1 OR COALESCE(` + attachment + `,'')='')`
}

func validateEmbeddingHeadKey(key EmbeddingHeadKey) error {
	if err := corestore.ValidateUUIDv4(key.ContentVersionID); err != nil {
		return fmt.Errorf("embedding head content version: %w", err)
	}
	if err := ValidateEmbeddingCatalogText(key.BindingID, "embedding head binding"); err != nil {
		return err
	}
	return validateEmbeddingInputKind(key.InputKind)
}

func validateEmbeddingHeadRecord(record EmbeddingHeadRecord) error {
	if err := validateEmbeddingHeadKey(record.Key); err != nil {
		return err
	}
	if record.FencingToken < 1 {
		return errors.New("embedding head fencing token must be positive")
	}
	for value, subject := range map[string]string{
		record.SetID: "embedding head set ID", record.VectorSpaceID: "embedding head vector-space ID",
		record.ProcessingProfileFingerprint: "embedding head profile fingerprint",
	} {
		if err := ValidateCatalogSHA256(value, subject); err != nil {
			return err
		}
	}
	return corestore.CheckMetadataTime("embedding head published_at", record.PublishedAt)
}

func validateEmbeddingFailureRecord(record EmbeddingFailureRecord) error {
	if record.FencingToken < 1 {
		return errors.New("embedding failure fencing token must be positive")
	}
	if err := validateEmbeddingHeadKey(EmbeddingHeadKey{record.ContentVersionID, record.BindingID, record.InputKind}); err != nil {
		return err
	}
	if err := ValidateCatalogSHA256(record.ProcessingProfileFingerprint, "embedding failure profile"); err != nil {
		return err
	}
	if record.InputKind == document.EmbeddingInputRenditionChunk {
		if err := ValidateCatalogSHA256(record.AttachmentID, "embedding failure attachment ID"); err != nil {
			return err
		}
	} else if record.AttachmentID != "" {
		return errors.New("original-file embedding failure must not name an attachment")
	}
	switch record.FailureCode {
	case EmbeddingFailureProviderUnavailable, EmbeddingFailureAuthorization,
		EmbeddingFailureInvalidResponse, EmbeddingFailureInputRejected, EmbeddingFailureStaleAuthority:
	default:
		return errors.New("embedding failure code is not in the provider-neutral vocabulary")
	}
	return corestore.CheckMetadataTime("embedding failure failed_at", record.FailedAt)
}

func validateEmbeddingInputKind(kind EmbeddingInputKind) error {
	switch kind {
	case document.EmbeddingInputRenditionChunk, document.EmbeddingInputOriginalFile, document.EmbeddingInputImage, document.EmbeddingInputFace:
		return nil
	default:
		return fmt.Errorf("embedding input kind %q is unsupported", kind)
	}
}

func ValidateEmbeddingCatalogText(value, subject string) error {
	if strings.TrimSpace(value) == "" || len(value) > MaxEmbeddingCatalogIDBytes {
		return fmt.Errorf("%s must be bounded non-empty text", subject)
	}
	return nil
}

type EmbeddingCatalogTableSchema struct {
	Name    string
	Columns []string
}

var EmbeddingCatalogSchema = []EmbeddingCatalogTableSchema{
	{"embedding_vector_spaces", []string{metadataEmbeddingVectorSpaceIDField, "contract_version", "descriptor_json", "provider_descriptor", "provider_revision", "descriptor_fingerprint", "compatibility_id", "dimensions", "metric", "normalization", "scalar_encoding", "document_formatter", "query_formatter", "model_input_fingerprint"}},
	{"embedding_input_generations", []string{metadataGenerationIDField, "generation_blob_hash", "generation_encoded_size", "generation_checksum", audithistory.AuditSourceVersionIDField, metadataEmbeddingProfileField, "evidence_fingerprint", "tokenizer_fingerprint", "chunk_policy_fingerprint", "formatter_fingerprint", "attachment_context_fingerprint", "attachment_id", "input_count", vaultrecord.MetadataCreatedAtField, "admission_origin"}},
	{"embedding_generation_inputs", []string{metadataGenerationIDField, "input_id", "input_order", "rendered_checksum"}},
	{"embedding_explicit_requests", []string{metadataGenerationIDField, "binding_id"}},
	{"embedding_vector_sets", []string{"vector_set_id", "contract_version", metadataEmbeddingVectorSpaceIDField, "payload_blob_hash", "payload_size", "payload_checksum", "manifest_checksum", "row_count", "dimensions"}},
	{"embedding_vector_rows", []string{"vector_set_id", "row_id", "row_order", "input_id", "dimensions", "checksum"}},
	{"embedding_sets", []string{"embedding_set_id", "vault_uid", "binding_id", "input_kind", metadataContentVersionIDField, metadataEmbeddingProfileField, "embedding_input_fingerprint", metadataEmbeddingVectorSpaceIDField, "input_generation_id", "vector_set_id", vaultrecord.MetadataCreatedAtField}},
	{"embedding_heads", []string{metadataContentVersionIDField, "binding_id", "input_kind", "embedding_set_id", metadataEmbeddingVectorSpaceIDField, metadataEmbeddingProfileField, "published_at", "fencing_token"}},
	{"embedding_failures", []string{metadataContentVersionIDField, metadataEmbeddingProfileField, "binding_id", "input_kind", "failure_code", "failed_at", "fencing_token", "attachment_id"}},
}

func ValidateEmbeddingCatalogSchemaTx(ctx context.Context, tx *sql.Tx) error {
	return ValidateEmbeddingCatalogSchema(ctx, tx)
}

func ValidateEmbeddingCatalogSchema(ctx context.Context, query corestore.RowsQuerier) error {
	for _, table := range EmbeddingCatalogSchema {
		got, err := embeddingCatalogSchemaColumns(ctx, query, table.Name)
		if err != nil {
			return fmt.Errorf("validating embedding catalog schema %s: %w", table.Name, err)
		}
		if !slices.Equal(got, table.Columns) {
			return fmt.Errorf("embedding catalog schema %s columns are invalid", table.Name)
		}
	}
	return nil
}

func embeddingCatalogSchemaColumns(
	ctx context.Context, query corestore.RowsQuerier, table string,
) (_ []string, retErr error) {
	rows, err := query.QueryContext(ctx, `SELECT name FROM pragma_table_info($1) ORDER BY cid`, table)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return nil, err
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return columns, nil
}

func (s *Processing) prepareEmbeddingSetRecord(record EmbeddingSetRecord) (EmbeddingSetRecord, error) {
	record, err := NormalizeEmbeddingSetRecord(record)
	if err != nil {
		return EmbeddingSetRecord{}, fmt.Errorf("staging embedding set: %w", err)
	}
	if err := ValidateEmbeddingSetRecord(record); err != nil {
		return EmbeddingSetRecord{}, fmt.Errorf("staging embedding set: %w", err)
	}
	if record.VaultID != s.Vault {
		return EmbeddingSetRecord{}, errors.New("staging embedding set: vault identity does not match store")
	}
	return record, nil
}

func (s *Processing) StageEmbeddingSetWithLease(ctx context.Context, record EmbeddingSetRecord,
	rootID string, fencingToken int64, at time.Time,
) error {
	record, err := s.prepareEmbeddingSetRecord(record)
	if err != nil {
		return err
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := RequireEmbeddingWorkerLeaseTx(ctx, tx, rootID, fencingToken,
			record.InputGeneration.ID, at, s.PostgresSchema != ""); err != nil {
			return err
		}
		// Retrying publication may stage the same content again. Its first
		// creation time remains authoritative; every other immutable field is
		// still compared by stageEmbeddingSetTx.
		var createdAt string
		err := tx.QueryRowContext(ctx, `SELECT created_at FROM embedding_sets WHERE embedding_set_id=$1`, record.ID).Scan(&createdAt)
		if err == nil {
			record.CreatedAt = createdAt
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return stageEmbeddingSetTx(ctx, tx, record, s.PostgresSchema != "")
	})
}

func HydrateEmbeddingInputGeneration(record EmbeddingInputGenerationRecord, data, evidence []byte) (EmbeddingInputGenerationRecord, error) {
	if err := ValidateExactEmbeddingGenerationArtifact(record, data); err != nil {
		return EmbeddingInputGenerationRecord{}, fmt.Errorf("hydrating exact artifact: %w", err)
	}
	if err := validateEmbeddingGenerationEvidence(record, data, evidence); err != nil {
		return EmbeddingInputGenerationRecord{}, err
	}
	record.GenerationJSON = bytes.Clone(data)
	record.EvidenceJSON = bytes.Clone(evidence)
	return record, nil
}

func (s *Processing) PublishEmbeddingHeadWithLease(ctx context.Context, record EmbeddingHeadRecord,
	consent ProviderOperationAuthorizationRequest, prior ProviderOperationAuthorization,
	rootID string, fencingToken int64, at time.Time,
) (ProviderOperationAuthorization, error) {
	if err := validateEmbeddingHeadRecord(record); err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("publishing leased embedding head: %w", err)
	}
	var authorization ProviderOperationAuthorization
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		authorization, err = publishEmbeddingHeadWithLeaseTx(ctx, tx, s.Vault, record, consent, prior, rootID, fencingToken, at, s.PostgresSchema != "")
		return err
	})
	return authorization, err
}

func publishEmbeddingHeadWithLeaseTx(ctx context.Context, tx *sql.Tx, vaultID string, record EmbeddingHeadRecord,
	consent ProviderOperationAuthorizationRequest, prior ProviderOperationAuthorization,
	rootID string, fencingToken int64, at time.Time, postgres bool,
) (ProviderOperationAuthorization, error) {
	set, err := LoadEmbeddingSetTx(ctx, tx, record.SetID)
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	if err := RequireEmbeddingWorkerLeaseTx(ctx, tx, rootID, fencingToken, set.InputGeneration.ID, at, postgres); err != nil {
		return ProviderOperationAuthorization{}, err
	}
	consent.PriorAuthorization = &prior
	authorization, err := AuthorizeProviderOperationTx(ctx, tx, vaultID, consent, at.UTC(), postgres)
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	return authorization, publishEmbeddingHeadTx(ctx, tx, record, postgres)
}

func RequireEmbeddingWorkerLeaseTx(ctx context.Context, tx *sql.Tx, rootID string,
	fencingToken int64, generationID string, at time.Time, postgres bool,
) error {
	if rootID == "" || fencingToken <= 0 || generationID == "" || at.IsZero() {
		return ErrCurrentRenditionRootFenced
	}
	var expiresAt string
	err := tx.QueryRowContext(ctx, `SELECT expires_at FROM current_rendition_roots
		WHERE root_id=$1 AND root_kind=$2 AND target_kind=$3 AND target_id=$4
		  AND fencing_token=$5 AND active=1`, corestore.StoredString(postgres, rootID), RenditionRootWorkerLease,
		RenditionRootEmbeddingGeneration, generationID, fencingToken).Scan(&expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCurrentRenditionRootFenced
	}
	if err != nil {
		return fmt.Errorf("checking embedding worker lease: %w", err)
	}
	expires, err := time.Parse(corestore.TimestampLayout, expiresAt)
	if err != nil || !expires.After(at.UTC()) {
		return ErrCurrentRenditionRootFenced
	}
	return nil
}

func SameEmbeddingVectorSemantics(left, right document.EmbeddingDescriptor) bool {
	return reflect.DeepEqual(document.EmbeddingVectorProjection(left), document.EmbeddingVectorProjection(right))
}

// SelectEmbeddingVectorSpace validates existing authority before choosing a runtime ID.
func (s *Processing) SelectEmbeddingVectorSpace(ctx context.Context, legacy, semantic string, descriptor document.EmbeddingDescriptor) (string, error) {
	if err := ValidateCatalogSHA256(semantic, "runtime vector identity"); err != nil {
		return "", err
	}
	selected := semantic
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for _, id := range []string{legacy, semantic} {
			record, err := LoadVectorSpaceTx(ctx, tx, id)
			if errors.Is(err, corestore.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if err := validateEmbeddingVectorSpace(record); err != nil {
				return err
			}
			if id == semantic {
				if record.ContractVersion != EmbeddingVectorSpaceContractV2 || !SameEmbeddingVectorSemantics(record.Descriptor, descriptor) {
					return errors.New("semantic vector space authority differs from runtime")
				}
			} else if record.ContractVersion != EmbeddingVectorSpaceContractV1 || record.DescriptorFingerprint != descriptor.Fingerprint {
				return errors.New("legacy vector space authority differs from runtime")
			}
			selected = id
			return nil
		}
		return nil
	})
	return selected, err
}

const ReusableEmbeddingCandidatesSQL = `SELECT s.embedding_set_id
			FROM embedding_generation_inputs g CROSS JOIN embedding_sets s
			JOIN embedding_input_generations gen ON gen.generation_id=s.input_generation_id
			WHERE g.rendered_checksum=$1 AND g.input_order=0 AND s.input_generation_id=g.generation_id AND s.vault_uid=$2 AND s.binding_id=$3 AND s.input_kind=$4 AND s.embedding_set_id>$5 AND s.embedding_input_fingerprint=$6
			AND EXISTS (SELECT 1 FROM embedding_generation_inputs last WHERE last.generation_id=s.input_generation_id AND last.input_order=$7 AND last.rendered_checksum=$8)
			AND gen.input_count=$9
			AND (s.input_kind<>$10 OR EXISTS (SELECT 1 FROM content_versions v WHERE v.version_id=s.content_version_id AND COALESCE(v.mime_type,'')=$11))
			ORDER BY s.embedding_set_id LIMIT 64`

// FindReusableEmbeddingSet finds retained values with exactly the same ordered
// rendered inputs. The worker must verify the referenced payload before use.
func (s *Processing) FindReusableEmbeddingSet(ctx context.Context, work EmbeddingJobWork, after, semanticID string, matchIDs bool) (EmbeddingSetRecord, error) {
	var found EmbeddingSetRecord
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		selected, err := LoadVectorSpaceTx(ctx, tx, work.VectorSpaceID)
		if err != nil {
			return err
		}
		if len(work.InputGeneration.Inputs) == 0 {
			return corestore.ErrNotFound
		}
		for {
			ids, err := StringColumnTx(ctx, tx, "reusable embedding sets", ReusableEmbeddingCandidatesSQL, work.InputGeneration.Inputs[0].RenderedChecksum, work.VaultID, work.Binding.Name, work.Binding.InputKind, after, work.EmbeddingInputFingerprint, len(work.InputGeneration.Inputs)-1, work.InputGeneration.Inputs[len(work.InputGeneration.Inputs)-1].RenderedChecksum, len(work.InputGeneration.Inputs), string(document.EmbeddingInputOriginalFile), work.SourceMediaType)
			if err != nil {
				return err
			}
			for _, id := range ids {
				candidate, err := LoadEmbeddingSetTx(ctx, tx, id)
				if err != nil {
					return err
				}
				compatible := candidate.VectorSpace.ID == work.VectorSpaceID || selected.ContractVersion == EmbeddingVectorSpaceContractV1 && candidate.VectorSpace.ContractVersion == EmbeddingVectorSpaceContractV2 && candidate.VectorSpace.ID == semanticID
				if candidate.VectorSpace.ContractVersion == EmbeddingVectorSpaceContractV1 && work.Descriptor.ID == "openai-compatible.embeddings-v1" {
					compatible = SameEmbeddingVectorSemantics(candidate.VectorSpace.Descriptor, work.Descriptor)
					if work.Descriptor.ModelInput.Profile == document.ModelInputProfileBGEM3 || work.Descriptor.ModelInput.Profile == document.ModelInputProfileQwen3 {
						compatible = candidate.VectorSpace.Descriptor.Fingerprint == work.Descriptor.Fingerprint
					}
				}
				if candidate.ContentVersionID != work.ContentVersionID && candidate.VectorSpace.Descriptor.PolicyFingerprint != work.Descriptor.PolicyFingerprint {
					continue
				}
				if !compatible || candidate.EmbeddingInputFingerprint != work.EmbeddingInputFingerprint || !ReusableEmbeddingInputs(candidate.InputGeneration.Inputs, work.InputGeneration.Inputs, matchIDs) ||
					ValidateEmbeddingVectorSet(candidate.VectorSet, candidate.VectorSpace, candidate.InputGeneration) != nil {
					continue
				}
				found = candidate
				return nil
			}
			if len(ids) < 64 {
				return corestore.ErrNotFound
			}
			after = ids[len(ids)-1]
		}
	})
	return found, err
}

func ReusableEmbeddingInputs(a, b []EmbeddingInputReference, matchIDs bool) bool {
	if matchIDs {
		return slices.Equal(a, b)
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].RenderedChecksum != b[i].RenderedChecksum {
			return false
		}
	}
	return true
}

// ValidateReusableEmbeddingPayload checks both the catalog checksums and every
// ordered input against the canonical vector payload.
func ValidateReusableEmbeddingPayload(record EmbeddingSetRecord, payload []byte) (document.VectorSetV1, error) {
	return decodeExactEmbeddingVectorArtifact(record.VectorSet, record.VectorSpace, payload)
}
