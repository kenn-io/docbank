package media

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/csv"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	webparse "github.com/tdewolff/parse/v2"
	csslexer "github.com/tdewolff/parse/v2/css"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/internal/formatdetect"
	"go.kenn.io/docbank/document/internal/mhtmlparse"
)

const (
	capabilityRecordVersion = 1
	// MaxInspectionSourceBytes bounds inspectors that materialize a document.
	// Streaming audio uses MaxMediaSourceBytes instead.
	MaxInspectionSourceBytes = int64(1 << 30)

	ooxmlWorksheetType = "application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"
	ooxmlSlideType     = "application/vnd.openxmlformats-officedocument.presentationml.slide+xml"
	maxID3v2TagBytes   = 1 << 20
)

// CapabilityReason is a stable capability inspection outcome.
type CapabilityReason string

const (
	CapabilityReasonEligible            CapabilityReason = "eligible"
	CapabilityReasonUnsupported         CapabilityReason = "unsupported_media_type"
	CapabilityReasonUnboundedFamily     CapabilityReason = "unbounded_media_family"
	CapabilityReasonMalformed           CapabilityReason = "malformed_input"
	CapabilityReasonSourceBytes         CapabilityReason = "source_bytes_exceeded"
	CapabilityReasonExpandedBytes       CapabilityReason = "expanded_bytes_exceeded"
	CapabilityReasonEntryBytes          CapabilityReason = "entry_bytes_exceeded"
	CapabilityReasonEntryCount          CapabilityReason = "entry_count_exceeded"
	CapabilityReasonNestedContainer     CapabilityReason = "nested_container"
	CapabilityReasonEncryptedContainer  CapabilityReason = "encrypted_container"
	CapabilityReasonPDFPasswordRequired CapabilityReason = "pdf_password_required"
	CapabilityReasonExternalReference   CapabilityReason = "external_reference"
	CapabilityReasonSemanticUnits       CapabilityReason = "semantic_units_exceeded"
	CapabilityReasonVisualBounds        CapabilityReason = "visual_bounds_exceeded"
	// CapabilityReasonOfficeExternalReference requires a decision for this run.
	CapabilityReasonOfficeExternalReference CapabilityReason = "office_external_reference"
	// CapabilityReasonEmptySource marks a zero-byte source. InspectCapability
	// rejects such a policy outright; callers report this reason instead.
	CapabilityReasonEmptySource CapabilityReason = "empty_source"
	// CapabilityReasonNoReadableText marks nonempty text that yields no rendition.
	CapabilityReasonNoReadableText CapabilityReason = "no_readable_text"
)

// InspectionPolicy binds finite preflight limits and downstream authority to
// one exact source. Every supported family must have an enforceable bound.
type InspectionPolicy struct {
	// AllowOfficeExternalReferences permits external Office relationships for this source.
	AllowOfficeExternalReferences bool `json:"allow_office_external_references,omitzero"`

	PDFTextOnly       bool     `json:"pdf_text_only,omitzero"`
	PDFImageStreams   bool     `json:"pdf_image_streams,omitzero"`
	PDFPasswords      []string `json:"-"`
	pdfPassword       *string
	UnlockPDF         bool   `json:"-"`
	Filename          string `json:"filename"`
	DeclaredMediaType string `json:"declared_media_type"`
	ExpectedBytes     int64  `json:"expected_bytes"`
	ExpectedSHA256    string `json:"expected_sha256"`

	DescriptorFingerprint string                      `json:"descriptor_fingerprint"`
	ProfileFingerprint    string                      `json:"profile_fingerprint"`
	DisclosureFingerprint string                      `json:"disclosure_fingerprint"`
	InputKind             document.RenditionInputKind `json:"input_kind"`

	MaxSourceBytes   int64 `json:"max_source_bytes"`
	MaxExpandedBytes int64 `json:"max_expanded_bytes"`
	MaxEntryBytes    int64 `json:"max_entry_bytes"`
	MaxEntries       int64 `json:"max_entries"`
	MaxNestingDepth  int64 `json:"max_nesting_depth"`
	MaxTextLines     int64 `json:"max_text_lines"`
	MaxCharacters    int64 `json:"max_characters"`
	MaxRecords       int64 `json:"max_records"`
	MaxPages         int64 `json:"max_pages"`
	MaxSlides        int64 `json:"max_slides"`
	MaxSheets        int64 `json:"max_sheets"`
	MaxCells         int64 `json:"max_cells"`
	MaxSpineItems    int64 `json:"max_spine_items"`
	MaxResources     int64 `json:"max_resources"`
	MaxPixels        int64 `json:"max_pixels"`
	MaxFrames        int64 `json:"max_frames"`
	MaxDurationMS    int64 `json:"max_duration_ms"`
	// VideoAudioTrack streams qualified MP4 sound tracks for video ASR.
	VideoAudioTrack bool `json:"video_audio_track,omitzero"`
	// QuickTimeAudioTrack streams qualified MOV sound tracks for video ASR.
	QuickTimeAudioTrack bool `json:"quicktime_audio_track,omitzero"`
}

// CapabilityMeasurements records only finite, locally verified measurements.
type CapabilityMeasurements struct {
	CompressedBytes int64 `json:"compressed_bytes"`
	ExpandedBytes   int64 `json:"expanded_bytes"`
	Entries         int64 `json:"entries"`
	MaxEntryBytes   int64 `json:"max_entry_bytes"`
	NestingDepth    int64 `json:"nesting_depth"`
	TextLines       int64 `json:"text_lines"`
	Characters      int64 `json:"characters"`
	Records         int64 `json:"records"`
	Pages           int64 `json:"pages"`
	Slides          int64 `json:"slides"`
	Sheets          int64 `json:"sheets"`
	Cells           int64 `json:"cells"`
	SpineItems      int64 `json:"spine_items"`
	Resources       int64 `json:"resources"`
	Pixels          int64 `json:"pixels"`
	Frames          int64 `json:"frames"`
	DurationMS      int64 `json:"duration_ms"`
}

// CapabilityRecord records a decision over exact source bytes. Its public
// checksum verifies portable integrity; a private inspection seal binds local
// upload authority to the original decision, including its policy and measurements.
type CapabilityRecord struct {
	Version      int                    `json:"version"`
	Eligible     bool                   `json:"eligible"`
	Reason       CapabilityReason       `json:"reason"`
	MediaFamily  string                 `json:"media_family"`
	MediaType    string                 `json:"media_type"`
	Format       string                 `json:"format"`
	SourceBytes  int64                  `json:"source_bytes"`
	SourceSHA256 string                 `json:"source_sha256"`
	Measurements CapabilityMeasurements `json:"measurements"`

	PolicyFingerprint     string                      `json:"policy_fingerprint"`
	DescriptorFingerprint string                      `json:"descriptor_fingerprint"`
	ProfileFingerprint    string                      `json:"profile_fingerprint"`
	DisclosureFingerprint string                      `json:"disclosure_fingerprint"`
	InputKind             document.RenditionInputKind `json:"input_kind"`
	Policy                InspectionPolicy            `json:"policy"`
	Checksum              string                      `json:"checksum"`

	// Captured only by inspection, never from caller-supplied public fields.
	inspectionChecksum        string
	videoAudioTrackProven     bool
	quickTimeAudioTrackProven bool
}

type capabilityRecordIdentity CapabilityRecord

// InspectCapability reads one bounded source, verifies its declared identity, and
// returns a checksum-sealed finite capability decision.
func InspectCapability(ctx context.Context, reader io.Reader, policy InspectionPolicy) (CapabilityRecord, error) {
	if err := ctx.Err(); err != nil {
		return CapabilityRecord{}, err
	}
	if reader == nil {
		return CapabilityRecord{}, errors.New("media: inspection source is required")
	}
	if err := validateInspectionPolicy(policy); err != nil {
		return CapabilityRecord{}, err
	}
	// Only seal approval when inspection actually requires it. A worker
	// inspecting an ordinary file must reproduce the same checksum without it.
	allowOfficeReferences := policy.AllowOfficeExternalReferences
	policy.AllowOfficeExternalReferences = false
	baseType, _, _ := mime.ParseMediaType(policy.DeclaredMediaType)
	ext := strings.ToLower(filepath.Ext(policy.Filename))
	if quickTimeAudioCandidate(policy, baseType, ext) || streamingAudio(baseType, ext) || policy.VideoAudioTrack && baseType == "video/mp4" && ext == ".mp4" {
		return inspectAudio(reader, policy, baseType, ext)
	}
	data, err := io.ReadAll(io.LimitReader(reader, policy.MaxSourceBytes+1))
	if err != nil {
		return CapabilityRecord{}, fmt.Errorf("media: read inspection source: %w", err)
	}
	digest := sha256.Sum256(data)
	digestHex := hex.EncodeToString(digest[:])
	if int64(len(data)) > policy.MaxSourceBytes {
		return sealCapabilityRecord(policy, int64(len(data)), digestHex, CapabilityRecord{
			Eligible: false, Reason: CapabilityReasonSourceBytes,
		})
	}
	if int64(len(data)) != policy.ExpectedBytes {
		return CapabilityRecord{}, fmt.Errorf("media: source byte length %d does not match declared %d",
			len(data), policy.ExpectedBytes)
	}
	if digestHex != policy.ExpectedSHA256 {
		return CapabilityRecord{}, errors.New("media: source SHA-256 does not match declaration")
	}

	record := CapabilityRecord{Eligible: false, Reason: CapabilityReasonUnsupported}
	textFamily := isTextFamily(ext, baseType)
	switch {
	case baseType == mhtmlparse.MediaType:
		record = inspectMHTML(ctx, data, policy)
		if record.Eligible && !IsMHTMLFilename(policy.Filename) {
			record.Eligible, record.Reason = false, CapabilityReasonMalformed
		}
	case textFamily:
		record = inspectText(data, ext, baseType, policy)
	case isZIPFamily(ext, baseType, data):
		record = inspectZIP(data, ext, baseType, policy)
		if record.Reason == CapabilityReasonOfficeExternalReference && allowOfficeReferences {
			policy.AllowOfficeExternalReferences = true
			record.Eligible, record.Reason = true, CapabilityReasonEligible
		}
	case strings.HasPrefix(baseType, "image/") || strings.HasPrefix(baseType, "video/"):
		record = inspectVisualCapability(data, baseType, policy)
	case baseType == "application/pdf" || ext == ".pdf":
		record = inspectPDF(ctx, data, &policy)
	case strings.HasPrefix(baseType, "audio/"):
		record = CapabilityRecord{Eligible: false, Reason: CapabilityReasonUnboundedFamily,
			MediaFamily: "audio", MediaType: baseType, Format: strings.TrimPrefix(ext, ".")}
	case baseType == "application/msword" || baseType == "application/vnd.ms-powerpoint" ||
		baseType == "application/vnd.ms-excel":
		record = CapabilityRecord{Eligible: false, Reason: CapabilityReasonUnboundedFamily,
			MediaFamily: "document", MediaType: baseType, Format: strings.TrimPrefix(ext, ".")}
	}
	if (record.Eligible || record.Reason == CapabilityReasonOfficeExternalReference) && baseType != mhtmlparse.MediaType && requiresDocumentFormatDetection(record.MediaFamily) {
		detected, detectErr := formatdetect.DetectFormat(
			bytes.NewReader(data), int64(len(data)), baseType)
		if detectErr != nil || !filenameAllowsFormat(ext, detected.ID) {
			record.Eligible = false
			record.Reason = CapabilityReasonMalformed
		} else {
			record.MediaFamily = detected.Family
			record.MediaType = detected.MediaType
			record.Format = detected.ID
			if textFamily && !document.HasReadableText(data, record.Format == "markdown") {
				record.Eligible, record.Reason = false, CapabilityReasonNoReadableText
			}
		}
	}
	if record.Eligible && (record.MediaFamily == string(KindImage) ||
		record.MediaFamily == string(KindVideo)) {
		quickTimeIdentity := record.MediaFamily == string(KindVideo) &&
			baseType == "video/quicktime" && ext == ".mov"
		if !quickTimeIdentity && (baseType != record.MediaType || !filenameAllowsVisualFormat(ext, record.Format)) {
			record.Eligible = false
			record.Reason = CapabilityReasonMalformed
		}
	}
	if err := ctx.Err(); err != nil {
		return CapabilityRecord{}, err
	}
	return sealCapabilityRecord(policy, int64(len(data)), digestHex, record)
}

// ValidateCapabilityRecord verifies canonical authority fields and checksum.
func ValidateCapabilityRecord(record CapabilityRecord) error {
	if record.Version != capabilityRecordVersion {
		return errors.New("media: capability record version is invalid")
	}
	for subject, value := range map[string]string{
		"source SHA-256": record.SourceSHA256, "policy fingerprint": record.PolicyFingerprint,
		"descriptor fingerprint": record.DescriptorFingerprint,
		"profile fingerprint":    record.ProfileFingerprint,
		"disclosure fingerprint": record.DisclosureFingerprint, "checksum": record.Checksum,
	} {
		if !validSHA256(value) {
			return fmt.Errorf("media: capability record %s is invalid", subject)
		}
	}
	if record.SourceBytes <= 0 {
		return errors.New("media: capability record source bytes are invalid")
	}
	if err := validateInspectionPolicy(record.Policy); err != nil {
		return fmt.Errorf("media: capability record policy is invalid: %w", err)
	}
	policyEncoded, err := json.Marshal(record.Policy, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("media: encode capability record policy: %w", err)
	}
	if sha256Hex(policyEncoded) != record.PolicyFingerprint {
		return errors.New("media: capability record policy fingerprint does not match policy")
	}
	if record.DescriptorFingerprint != record.Policy.DescriptorFingerprint ||
		record.ProfileFingerprint != record.Policy.ProfileFingerprint ||
		record.DisclosureFingerprint != record.Policy.DisclosureFingerprint ||
		record.InputKind != record.Policy.InputKind {
		return errors.New("media: capability record authority does not match policy")
	}
	identity := record
	identity.Checksum = ""
	identity.inspectionChecksum = ""
	encoded, err := json.Marshal(capabilityRecordIdentity(identity), json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("media: encode capability record: %w", err)
	}
	if sha256Hex(encoded) != record.Checksum {
		return errors.New("media: capability record checksum is invalid")
	}
	if record.Eligible != (record.Reason == CapabilityReasonEligible) {
		return errors.New("media: capability eligibility and reason disagree")
	}
	return nil
}

// InspectionPolicy returns the policy sealed into a locally produced record.
// Records decoded from an external representation deliberately lack this
// authority and cannot authorize an upload. Recomputing the public checksum
// after changing source identity, policy, or measurements cannot renew the seal.
func (record CapabilityRecord) InspectionPolicy() (InspectionPolicy, bool) {
	if record.inspectionChecksum == "" || record.inspectionChecksum != record.Checksum ||
		ValidateCapabilityRecord(record) != nil {
		return InspectionPolicy{}, false
	}
	return record.Policy, true
}

// UnmarshalJSON decodes a portable record. Local upload authority is not part
// of the representation and is never restored by decoding, including when the
// destination already held it.
func (record *CapabilityRecord) UnmarshalJSON(data []byte) error {
	type portable CapabilityRecord
	var decoded portable
	if err := json.Unmarshal(data, &decoded); err != nil {
		return fmt.Errorf("media: decode capability record: %w", err)
	}
	*record = CapabilityRecord(decoded)
	return nil
}

func sealCapabilityRecord(
	policy InspectionPolicy, sourceBytes int64, sourceSHA256 string, record CapabilityRecord,
) (CapabilityRecord, error) {
	policyEncoded, err := json.Marshal(policy, json.Deterministic(true))
	if err != nil {
		return CapabilityRecord{}, fmt.Errorf("media: encode inspection policy: %w", err)
	}
	record.Version = capabilityRecordVersion
	record.SourceBytes = sourceBytes
	record.SourceSHA256 = sourceSHA256
	record.PolicyFingerprint = sha256Hex(policyEncoded)
	record.DescriptorFingerprint = policy.DescriptorFingerprint
	record.ProfileFingerprint = policy.ProfileFingerprint
	record.DisclosureFingerprint = policy.DisclosureFingerprint
	record.InputKind = policy.InputKind
	record.Policy = policy
	record.Checksum = ""
	record.inspectionChecksum = ""
	encoded, err := json.Marshal(capabilityRecordIdentity(record), json.Deterministic(true))
	if err != nil {
		return CapabilityRecord{}, fmt.Errorf("media: encode capability record: %w", err)
	}
	record.Checksum = sha256Hex(encoded)
	record.inspectionChecksum = record.Checksum
	return record, nil
}

func validateInspectionPolicy(policy InspectionPolicy) error {
	if policy.Filename == "" || policy.Filename == "." || policy.Filename == ".." ||
		strings.ContainsAny(policy.Filename, "/\\\x00") ||
		filepath.Base(policy.Filename) != policy.Filename {
		return errors.New("media: inspection filename must be a base name")
	}
	baseType, _, err := mime.ParseMediaType(policy.DeclaredMediaType)
	if err != nil || baseType == "" {
		return errors.New("media: declared media type is invalid")
	}
	ceiling := InspectionSourceByteCeiling(policy.Filename, policy.DeclaredMediaType)
	if policy.ExpectedBytes <= 0 || policy.ExpectedBytes > ceiling ||
		policy.MaxSourceBytes <= 0 || policy.MaxSourceBytes > ceiling ||
		policy.ExpectedBytes > policy.MaxSourceBytes {
		return errors.New("media: source byte bounds are invalid")
	}
	for subject, value := range map[string]string{
		"expected SHA-256":       policy.ExpectedSHA256,
		"descriptor fingerprint": policy.DescriptorFingerprint,
		"profile fingerprint":    policy.ProfileFingerprint,
		"disclosure fingerprint": policy.DisclosureFingerprint,
	} {
		if !validSHA256(value) {
			return fmt.Errorf("media: %s is invalid", subject)
		}
	}
	if policy.InputKind != document.RenditionInputOriginalFile &&
		policy.InputKind != document.RenditionInputDerivedUpload {
		return errors.New("media: inspection input kind is invalid")
	}
	limits := []int64{policy.MaxExpandedBytes, policy.MaxEntryBytes, policy.MaxEntries,
		policy.MaxNestingDepth, policy.MaxTextLines, policy.MaxCharacters, policy.MaxPages, policy.MaxSlides,
		policy.MaxSheets, policy.MaxCells, policy.MaxSpineItems, policy.MaxResources}
	for _, limit := range limits {
		if limit <= 0 {
			return errors.New("media: every finite inspection limit must be positive")
		}
	}
	if baseType != mhtmlparse.MediaType && policy.MaxNestingDepth != 1 {
		return errors.New("media: the registered container inspector requires max nesting depth one")
	}
	if policy.MaxDurationMS < 0 || policy.MaxFrames < 0 || policy.MaxPixels < 0 || policy.MaxRecords < 0 {
		return errors.New("media: optional inspection limits must not be negative")
	}
	return nil
}

// MHTMLMaxDepth bounds MIME nesting independently of other container formats.
const MHTMLMaxDepth = mhtmlparse.MaxDepth

// MHTMLHeaderBytes is how much of a file IsMHTML needs.
const MHTMLHeaderBytes = mhtmlparse.MaxHeaderBytes

// IsMHTML reports whether a file starting with these bytes declares a web archive.
func IsMHTML(head []byte) bool { return mhtmlparse.IsArchive(head) }

func inspectMHTML(ctx context.Context, data []byte, policy InspectionPolicy) CapabilityRecord {
	record := CapabilityRecord{MediaFamily: "text", MediaType: mhtmlparse.MediaType, Format: "mhtml"}
	archive, err := mhtmlparse.Parse(ctx, data, mhtmlparse.Limits{
		MaxDepth: policy.MaxNestingDepth, MaxPageBytes: min(policy.MaxEntryBytes, policy.MaxExpandedBytes),
	})
	record.Measurements = CapabilityMeasurements{
		CompressedBytes: int64(len(data)), ExpandedBytes: archive.PageBytes,
		Entries: archive.Parts, MaxEntryBytes: archive.PageBytes, NestingDepth: archive.Depth,
	}
	switch {
	case errors.Is(err, mhtmlparse.ErrNotArchive):
		record.Reason = CapabilityReasonUnsupported
	case archive.Parts > policy.MaxEntries:
		record.Reason = CapabilityReasonEntryCount
	case errors.Is(err, mhtmlparse.ErrDepth):
		record.Reason = CapabilityReasonNestedContainer
	case errors.Is(err, mhtmlparse.ErrPageBytes):
		record.Reason = CapabilityReasonEntryBytes
	case err != nil:
		record.Reason = CapabilityReasonMalformed
	default:
		text, err := document.RenditionMarkdownFromHTML(ctx, archive.HTML, archive.XHTML, int(min(policy.MaxCharacters, math.MaxInt)))
		record.Measurements.Characters = int64(utf8.RuneCountInString(text))
		record.Measurements.TextLines = int64(strings.Count(text, "\n"))
		if text != "" && !strings.HasSuffix(text, "\n") {
			record.Measurements.TextLines++
		}
		switch {
		case errors.Is(err, document.ErrRenditionXHTMLBudget), record.Measurements.TextLines > policy.MaxTextLines:
			record.Reason = CapabilityReasonSemanticUnits
		case err != nil || text == "":
			record.Reason = CapabilityReasonMalformed
		default:
			record.Eligible, record.Reason = true, CapabilityReasonEligible
		}
	}
	return record
}

func inspectText(data []byte, ext, mediaType string, policy InspectionPolicy) CapabilityRecord {
	record := CapabilityRecord{MediaFamily: "text", MediaType: mediaType,
		Format: strings.TrimPrefix(ext, ".")}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		record.Reason = CapabilityReasonMalformed
		return record
	}
	record.Measurements.Characters = int64(utf8.RuneCount(data))
	record.Measurements.TextLines = int64(bytes.Count(data, []byte{'\n'}))
	if len(data) != 0 && data[len(data)-1] != '\n' {
		record.Measurements.TextLines++
	}
	switch mediaType {
	case "text/csv":
		csvReader := csv.NewReader(bytes.NewReader(data))
		csvReader.FieldsPerRecord = -1
		for {
			_, err := csvReader.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				record.Reason = CapabilityReasonMalformed
				return record
			}
			record.Measurements.Records++
		}
	case "application/x-ndjson", "application/jsonl":
		for line := range bytes.SplitSeq(data, []byte{'\n'}) {
			if len(bytes.TrimSpace(line)) != 0 {
				record.Measurements.Records++
			}
		}
	case "application/json", "application/xml", "message/rfc822":
		record.Measurements.Records = 1
	}
	if mediaType == "application/xml" {
		external, err := inspectXML(bytes.TrimPrefix(data, []byte("\ufeff")), &record.Measurements, xmlMeasureNone, "", nil)
		if err != nil {
			record.Reason = CapabilityReasonMalformed
			return record
		}
		if external {
			record.Reason = CapabilityReasonExternalReference
			return record
		}
	}
	if record.Measurements.TextLines > policy.MaxTextLines ||
		record.Measurements.Characters > policy.MaxCharacters ||
		(policy.MaxRecords > 0 && record.Measurements.Records > policy.MaxRecords) {
		record.Reason = CapabilityReasonSemanticUnits
		return record
	}
	record.Eligible, record.Reason = true, CapabilityReasonEligible
	return record
}

func inspectZIP(data []byte, ext, mediaType string, policy InspectionPolicy) CapabilityRecord {
	record := CapabilityRecord{MediaType: mediaType, Format: strings.TrimPrefix(ext, ".")}
	switch ext {
	case ".docx", ".odt":
		record.MediaFamily = "word"
	case ".pptx", ".odp":
		record.MediaFamily = "presentation"
	case ".xlsx", ".ods":
		record.MediaFamily = "spreadsheet"
	case extensionEPUB:
		record.MediaFamily = "ebook"
	default:
		record.Reason = CapabilityReasonUnboundedFamily
		return record
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		record.Reason = CapabilityReasonMalformed
		return record
	}
	record.Measurements.CompressedBytes = int64(len(data))
	record.Measurements.Entries = int64(len(zr.File))
	if record.Measurements.Entries > policy.MaxEntries {
		record.Reason = CapabilityReasonEntryCount
		return record
	}
	var archiveNames map[string]bool
	if ext == extensionEPUB || isODFExtension(ext) {
		policy.MaxNestingDepth = 0
		archiveNames = make(map[string]bool, len(zr.File))
	}
	if reason := boundZIPEntries(zr.File, policy, archiveNames, &record.Measurements); reason != "" {
		record.Reason = reason
		return record
	}
	if isODFExtension(ext) && !archiveNames["content.xml"] {
		record.Reason = CapabilityReasonMalformed
		return record
	}
	var epubPackages map[string]bool
	var declaredTypes contentDeclarations
	if ext == extensionEPUB {
		var err error
		epubPackages, declaredTypes, err = epubPackageManifest(zr.File, policy.MaxEntryBytes)
		if err != nil {
			record.Reason = CapabilityReasonMalformed
			return record
		}
	} else if isODFExtension(ext) {
		declaredTypes = odfDeclaredTypes(zr.File, policy.MaxEntryBytes)
	} else {
		declaredTypes = ooxmlDeclaredTypes(zr.File, policy.MaxEntryBytes)
	}
	container := zipContainer{
		ext: ext, epubPackages: epubPackages,
		declaredTypes: declaredTypes, archiveNames: archiveNames,
	}
	if ext == ".pptx" || ext == ".xlsx" || ext == ".docx" {
		container.links = make(officeLinks)
	}
	for _, file := range zr.File {
		reason := container.inspectEntry(file, policy, &record.Measurements)
		if reason == "" {
			continue
		}
		if reason == CapabilityReasonNestedContainer {
			record.Measurements.NestingDepth = 2
		}
		record.Reason = reason
		return record
	}
	if record.Measurements.Characters > policy.MaxCharacters || record.Measurements.TextLines > policy.MaxTextLines ||
		record.Measurements.Slides > policy.MaxSlides ||
		record.Measurements.Sheets > policy.MaxSheets || record.Measurements.Cells > policy.MaxCells ||
		record.Measurements.SpineItems > policy.MaxSpineItems ||
		record.Measurements.Resources > policy.MaxResources {
		record.Reason = CapabilityReasonSemanticUnits
		return record
	}
	if container.odfReview || container.links.needsReview() {
		record.Reason = CapabilityReasonOfficeExternalReference
		return record
	}
	record.Eligible, record.Reason = true, CapabilityReasonEligible
	return record
}

type xmlMeasurement uint8

const (
	xmlMeasureNone xmlMeasurement = iota
	xmlMeasureOOXMLSheet
	xmlMeasureWord
	xmlMeasureODSSheet
	xmlMeasureODPSlides
	xmlMeasureEPUBPackage
)

// inspectXML reports whether a document reaches outside itself. Every
// attribute that is not a namespace declaration or a compact URI is treated as
// a locator, so a resource attribute nobody enumerated still fails closed.
// Static inspection cannot be exhaustive: scripted, entity-split, and
// consumer-specific references remain out of reach. This narrows exposure; the
// provider contract, not this scan, is the boundary.
// boundZIPEntries enforces the per-entry and aggregate byte limits, recording
// what it measured. It returns the reason the container is disqualified, or an
// empty reason when every entry is within bounds.
func boundZIPEntries(
	files []*zip.File, policy InspectionPolicy,
	archiveNames map[string]bool, measurements *CapabilityMeasurements,
) CapabilityReason {
	for _, file := range files {
		if archiveNames != nil {
			archiveNames[file.Name] = true
		}
		if file.Flags&1 != 0 {
			return CapabilityReasonEncryptedContainer
		}
		if file.UncompressedSize64 > math.MaxInt64 {
			return CapabilityReasonEntryBytes
		}
		size := int64(file.UncompressedSize64) // #nosec G115 -- bounded above by MaxInt64
		if size > policy.MaxEntryBytes {
			return CapabilityReasonEntryBytes
		}
		if size > measurements.MaxEntryBytes {
			measurements.MaxEntryBytes = size
		}
		if size > policy.MaxExpandedBytes-measurements.ExpandedBytes {
			return CapabilityReasonExpandedBytes
		}
		measurements.ExpandedBytes += size
		if looksNestedContainer(file.Name) && !embeddedOfficeFile(file.Name, policy) {
			measurements.NestingDepth = 2
			return CapabilityReasonNestedContainer
		}
	}
	return ""
}

// zipContainer is what one entry needs to know about the container holding it:
// which format it is, and what that format declares about its parts.
type zipContainer struct {
	odfReview     bool
	links         officeLinks
	ext           string
	epubPackages  map[string]bool
	declaredTypes contentDeclarations
	archiveNames  map[string]bool
}

// inspectEntry scans one entry for references that leave the document and
// counts it toward its semantic limit. It returns the reason the entry
// disqualifies the container, or an empty reason.
func (container *zipContainer) inspectEntry(
	file *zip.File, policy InspectionPolicy, measurements *CapabilityMeasurements,
) CapabilityReason {
	body, err := readZIPEntry(file, policy.MaxEntryBytes)
	if err != nil {
		return CapabilityReasonMalformed
	}
	if embeddedOfficeFile(file.Name, policy) {
		if reason := container.inspectEmbedding(file.Name, body, policy, measurements); reason != "" {
			return reason
		}
	} else if hasZIPSignature(body) {
		return CapabilityReasonNestedContainer
	}
	isWorksheet, isSlide := container.countsAs(file.Name)
	if container.isMarkup(file.Name) {
		external, err := inspectXML(body, measurements, container.measurement(file.Name, isWorksheet),
			file.Name, container)
		if err != nil {
			return CapabilityReasonMalformed
		}
		if external {
			return CapabilityReasonExternalReference
		}
	}
	if container.isStylesheet(file.Name) {
		external, err := inspectEPUBCSS(body, file.Name, container.archiveNames)
		if err != nil {
			return CapabilityReasonMalformed
		}
		if external {
			return CapabilityReasonExternalReference
		}
	}
	if isSlide {
		measurements.Slides++
	}
	if isWorksheet {
		measurements.Sheets++
	}
	return ""
}

func embeddedOfficeFile(name string, policy InspectionPolicy) bool {
	if policy.MaxNestingDepth <= 0 {
		return false
	}
	switch path.Dir(name) {
	case "word/embeddings", "ppt/embeddings", "xl/embeddings":
		return strings.EqualFold(path.Ext(name), ".xlsx")
	}
	return false
}

func (container *zipContainer) inspectEmbedding(
	name string, body []byte, policy InspectionPolicy, measurements *CapabilityMeasurements,
) CapabilityReason {
	ext := strings.ToLower(path.Ext(name))
	format, _ := formatdetect.CandidateFormatByID(strings.TrimPrefix(ext, "."))
	policy.MaxNestingDepth = 0
	policy.MaxEntries -= measurements.Entries
	policy.MaxExpandedBytes -= measurements.ExpandedBytes
	measurements.NestingDepth = max(measurements.NestingDepth, 1)
	inner := inspectZIP(body, ext, format.MediaType, policy)
	measurements.Entries += inner.Measurements.Entries
	measurements.MaxEntryBytes = max(measurements.MaxEntryBytes, inner.Measurements.MaxEntryBytes)
	measurements.ExpandedBytes += inner.Measurements.ExpandedBytes
	if !inner.Eligible && inner.Reason != CapabilityReasonOfficeExternalReference {
		return inner.Reason
	}
	if _, err := formatdetect.DetectFormat(bytes.NewReader(body), int64(len(body)), format.MediaType); err != nil {
		return CapabilityReasonMalformed
	}
	if inner.Reason == CapabilityReasonOfficeExternalReference {
		container.links[officeLinkID{part: name}] = officeLink{external: true}
	}
	return ""
}

// referenceOrigin is the directory an entry's references resolve from. A
// relationship part describes another part, and its targets resolve from that
// part's directory rather than from the _rels directory holding the file.
func referenceOrigin(name string) string {
	directory := path.Dir(name)
	if path.Base(directory) == "_rels" {
		return path.Dir(directory)
	}
	return directory
}

// countsAs reports the semantic limit an entry counts toward. A part counts
// because of what it is, not where it sits. The package states that, so a
// declared part counts on its declaration alone and an undeclared one falls
// back to its name.
func (container *zipContainer) countsAs(name string) (worksheet, slide bool) {
	if container.ext == ".odp" {
		// Impress stores slides together in content.xml, never in OOXML parts.
		return false, false
	}
	lowered := strings.ToLower(name)
	worksheet = container.declaredTypes.decides(name, ooxmlWorksheetType,
		strings.HasPrefix(lowered, "xl/worksheets/") && strings.HasSuffix(lowered, ".xml"))
	slide = container.declaredTypes.decides(name, ooxmlSlideType,
		strings.HasPrefix(lowered, "ppt/slides/slide") && strings.HasSuffix(lowered, ".xml"))
	return worksheet, slide
}

// isMarkup reports whether a consumer parses the entry as XML.
func (container *zipContainer) isMarkup(name string) bool {
	lowered := strings.ToLower(name)
	return strings.HasSuffix(lowered, ".xml") || strings.HasSuffix(lowered, ".rels") ||
		strings.HasSuffix(lowered, ".opf") || container.declaredTypes.anyXML(name) ||
		container.ext == extensionEPUB && (strings.HasSuffix(lowered, ".xhtml") ||
			strings.HasSuffix(lowered, ".html") || strings.HasSuffix(lowered, ".htm") ||
			strings.HasSuffix(lowered, ".svg") || container.epubPackages[name])
}

// isStylesheet reports whether a consumer parses the entry as CSS.
func (container *zipContainer) isStylesheet(name string) bool {
	return container.ext == extensionEPUB && (strings.HasSuffix(strings.ToLower(name), ".css") ||
		container.declaredTypes.contains(name, "text/css"))
}

// measurement reports which semantic units the entry's markup carries.
func (container *zipContainer) measurement(name string, isWorksheet bool) xmlMeasurement {
	switch {
	case container.ext == ".docx" && (strings.HasPrefix(name, "word/") ||
		slices.ContainsFunc(container.declaredTypes[name], func(kind string) bool {
			return strings.HasPrefix(kind, "application/vnd.openxmlformats-officedocument.wordprocessingml.")
		})):
		return xmlMeasureWord
	case container.ext == ".odt" && (name == "content.xml" || name == "styles.xml"):
		return xmlMeasureWord
	case container.ext == ".odp" && name == "content.xml":
		return xmlMeasureODPSlides
	case isWorksheet:
		return xmlMeasureOOXMLSheet
	case strings.ToLower(name) == "content.xml" && container.ext == ".ods":
		return xmlMeasureODSSheet
	case container.ext == extensionEPUB && container.epubPackages[name]:
		return xmlMeasureEPUBPackage
	}
	return xmlMeasureNone
}

func inspectXML(
	data []byte, measurements *CapabilityMeasurements, mode xmlMeasurement, name string, container *zipContainer,
) (bool, error) {
	home := ""
	if name != "" {
		home = referenceOrigin(name)
	}
	var links officeLinks
	odf := container != nil && isODFExtension(container.ext)
	epubContent := container != nil && container.ext == extensionEPUB &&
		!container.epubPackages[name] && name != "META-INF/container.xml"
	if container != nil {
		links = container.links
	}
	relationships := false
	entryHome := home
	home = documentBaseOrigin(data, home, epubContent)
	decoder := xml.NewDecoder(bytes.NewReader(data))
	if epubContent {
		decoder.Entity = xml.HTMLEntity
	}
	depth, roots := 0, 0
	var seenDoctype bool
	var expectedDoctypeRoot string
	var odpBody, odpPresentation bool
	styleDepth := 0
	var styleText []byte
	bases := make([]xmlScope, 0, 8)
	type odsRow struct {
		depth, repeat, cells int64
	}
	rows := make([]odsRow, 0, 1)
	for {
		token, err := decoder.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if mode == xmlMeasureODPSlides && measurements.Slides == 0 {
					return false, errors.New("OpenDocument presentation has no slides")
				}
				if roots != 1 || depth != 0 {
					return false, errors.New("XML document must contain exactly one root element")
				}
				return false, nil
			}
			return false, fmt.Errorf("inspect XML token: %w", err)
		}
		switch value := token.(type) {
		case xml.Directive:
			external, standardRoot := inspectDoctypeDirective(value, epubContent)
			if external {
				return true, nil
			}
			if standardRoot != "" {
				if roots != 0 || depth != 0 || seenDoctype {
					return true, nil
				}
				expectedDoctypeRoot = standardRoot
			}
			if strings.Contains(strings.ToUpper(string(value)), "DOCTYPE") {
				seenDoctype = true
			}
		case xml.ProcInst:
			if strings.EqualFold(value.Target, "xml-stylesheet") {
				hrefs, wellFormed := procInstAttributes(value.Inst, "href")
				scope := xmlScope{home: home}
				if len(bases) != 0 {
					scope = bases[len(bases)-1]
				}
				if !wellFormed || len(hrefs) == 0 {
					return true, nil
				}
				for _, href := range hrefs {
					if isExternalXMLURI(href, scope.url, scope.home) {
						return true, nil
					}
				}
			}
		case xml.CharData:
			if mode == xmlMeasureWord && depth > 0 {
				measurements.Characters = saturatingAdd(measurements.Characters, int64(utf8.RuneCount(value)))
			}
			if depth == 0 && len(bytes.TrimSpace(value)) != 0 {
				return false, errors.New("XML document contains text outside its root element")
			}
			if styleDepth != 0 {
				styleText = append(styleText, value...)
			}
		case xml.StartElement:
			if depth == 0 {
				if mode == xmlMeasureWord && name == "word/document.xml" && (value.Name.Local != "document" ||
					value.Name.Space != wordNamespace && value.Name.Space != strictWordNamespace) {
					return false, errors.New("invalid Word document root")
				}
				if odf && name == "content.xml" && value.Name != (xml.Name{Space: odfOfficeNamespace, Local: "document-content"}) {
					return false, errors.New("invalid OpenDocument content root")
				}
				if expectedDoctypeRoot != "" && value.Name.Local != expectedDoctypeRoot {
					return true, nil
				}
				roots++
				if roots > 1 {
					return false, errors.New("XML document contains multiple root elements")
				}
			}
			inherited := xmlScope{home: home}
			if len(bases) != 0 {
				inherited = bases[len(bases)-1]
			}
			enclosing := inherited.home
			if isHTMLBase(value) {
				// The document base has already moved home. Its own href says
				// where the document resolves from, so it resolves from where
				// the document sits rather than from its own answer.
				inherited.home = entryHome
			}
			if links != nil {
				if depth == 0 {
					inherited.sheetData = container.declaredTypes.sheetData(name, value.Name)
					relationships = path.Base(path.Dir(name)) == "_rels" && strings.HasSuffix(name, ".rels") &&
						value.Name == (xml.Name{Space: packageRelationships, Local: "Relationships"})
				}
				if relationships && depth == 1 && links.externalRelationship(name, value) {
					value.Attr = nil
				} else {
					value.Attr = links.inspectUse(name, value)
				}
			}
			scope, external, attrErr := inspectXMLAttributes(value, inherited, container, name)
			if attrErr != nil {
				return false, attrErr
			}
			if external {
				return true, nil
			}
			if isHTMLBase(value) {
				// That exemption covers the href alone. Markup nested inside the
				// element resolves from the base like the rest of the document,
				// so it must not inherit the unshifted directory.
				scope.home = enclosing
			}
			bases = append(bases, scope)
			depth++

			name := strings.ToLower(value.Name.Local)
			if styleDepth == 0 && name == "style" && markupStyleNamespace(value.Name.Space) {
				styleDepth = depth
				styleText = styleText[:0]
			}
			switch {
			case mode == xmlMeasureWord && odf && value.Name == (xml.Name{Space: odfTextNamespace, Local: "s"}):
				repeat, err := xmlPositiveRepeat(value.Attr, odfTextNamespace, "c")
				if err != nil {
					return false, err
				}
				measurements.Characters = saturatingAdd(measurements.Characters, repeat)
			case mode == xmlMeasureWord && (name == "p" || name == "h"):
				measurements.TextLines = saturatingAdd(measurements.TextLines, 1)
			case mode == xmlMeasureODPSlides:
				switch {
				case value.Name == (xml.Name{Space: "urn:oasis:names:tc:opendocument:xmlns:drawing:1.0", Local: "page"}):
					if depth != 4 || !odpPresentation {
						return false, errors.New("misplaced OpenDocument slide")
					}
					measurements.Slides++
				case depth == 2:
					odpBody = value.Name == (xml.Name{Space: odfOfficeNamespace, Local: "body"})
				case depth == 3:
					odpPresentation = odpBody && value.Name == (xml.Name{Space: odfOfficeNamespace, Local: "presentation"})
				}
			case mode == xmlMeasureOOXMLSheet && name == "c":
				measurements.Cells = saturatingAdd(measurements.Cells, 1)
			case mode == xmlMeasureODSSheet && name == "table":
				measurements.Sheets = saturatingAdd(measurements.Sheets, 1)
			case mode == xmlMeasureODSSheet && name == "table-row":
				repeat, repeatErr := xmlPositiveRepeat(value.Attr, odfTableNamespace, "number-rows-repeated")
				if repeatErr != nil {
					return false, repeatErr
				}
				rows = append(rows, odsRow{depth: int64(depth), repeat: repeat})
			case mode == xmlMeasureODSSheet && (name == "table-cell" || name == "covered-table-cell"):
				repeat, repeatErr := xmlPositiveRepeat(value.Attr, odfTableNamespace, "number-columns-repeated")
				if repeatErr != nil {
					return false, repeatErr
				}
				if len(rows) == 0 {
					measurements.Cells = saturatingAdd(measurements.Cells, repeat)
				} else {
					last := &rows[len(rows)-1]
					last.cells = saturatingAdd(last.cells, repeat)
				}
			case mode == xmlMeasureEPUBPackage && name == "itemref":
				measurements.SpineItems = saturatingAdd(measurements.SpineItems, 1)
			case mode == xmlMeasureEPUBPackage && name == "item":
				measurements.Resources = saturatingAdd(measurements.Resources, 1)
			}
		case xml.EndElement:
			if styleDepth != 0 && styleDepth == depth && len(bases) != 0 {
				scope := bases[len(bases)-1]
				external, styleErr := cssTextIsExternal(styleText, scope.url, scope.home)
				if styleErr != nil {
					return false, styleErr
				}
				if external {
					return true, nil
				}
				styleDepth = 0
			}
			if mode == xmlMeasureODSSheet && strings.EqualFold(value.Name.Local, "table-row") && len(rows) != 0 {
				row := rows[len(rows)-1]
				rows = rows[:len(rows)-1]
				if row.depth == int64(depth) {
					measurements.Cells = saturatingAddProduct(measurements.Cells, row.cells, row.repeat)
				}
			}
			depth--
			if depth < 0 || len(bases) == 0 {
				return false, errors.New("XML document element depth is invalid")
			}
			bases = bases[:len(bases)-1]
		}
	}
}

// inspectDoctypeDirective reports whether a document type declaration names
// something beyond the document, and returns the declared root name when a
// fixed standard EPUB PUBLIC+SYSTEM DOCTYPE is matched. A bare
// "<!DOCTYPE html>", which nearly every XHTML document carries, names nothing;
// an external identifier names a DTD to fetch, and an internal subset can
// declare entities of its own. EPUB content may also carry fixed standard
// XHTML, NCX, or SVG PUBLIC DOCTYPE declarations without an internal subset.
func inspectDoctypeDirective(directive xml.Directive, allowStandardEPUB bool) (bool, string) {
	text := string(directive)
	upper := strings.ToUpper(text)
	if !strings.Contains(upper, "DOCTYPE") {
		return false, ""
	}
	if !strings.Contains(upper, "SYSTEM") && !strings.Contains(upper, "PUBLIC") &&
		!strings.Contains(text, "[") {
		return false, ""
	}
	if allowStandardEPUB {
		if root, ok := standardEPUBDoctypeRoot(directive); ok {
			return false, root
		}
	}
	return true, ""
}

type standardDoctype struct {
	root, publicID, systemID string
}

var standardEPUBDoctypes = []standardDoctype{
	{"html", "-//W3C//DTD XHTML 1.1//EN", "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd"},
	{"html", "-//W3C//DTD XHTML 1.0 Strict//EN", "http://www.w3.org/TR/xhtml1/DTD/xhtml1-strict.dtd"},
	{"html", "-//W3C//DTD XHTML 1.0 Transitional//EN", "http://www.w3.org/TR/xhtml1/DTD/xhtml1-transitional.dtd"},
	{"html", "-//W3C//DTD XHTML 1.0 Frameset//EN", "http://www.w3.org/TR/xhtml1/DTD/xhtml1-frameset.dtd"},
	{"html", "-//W3C//DTD XHTML Basic 1.1//EN", "http://www.w3.org/TR/xhtml-basic/xhtml-basic11.dtd"},
	{"html", "-//W3C//DTD XHTML+RDFa 1.0//EN", "http://www.w3.org/MarkUp/DTD/xhtml-rdfa-1.dtd"},
	{"ncx", "-//NISO//DTD ncx 2005-1//EN", "http://www.daisy.org/z3986/2005/ncx-2005-1.dtd"},
	{"svg", "-//W3C//DTD SVG 1.1//EN", "http://www.w3.org/Graphics/SVG/1.1/DTD/svg11.dtd"},
}

func standardEPUBDoctypeRoot(directive xml.Directive) (string, bool) {
	rest, ok := strings.CutPrefix(string(directive), "DOCTYPE")
	if !ok {
		return "", false
	}
	var root, keyword, publicID, systemID string
	rest, root, ok = consumeDoctypeToken(rest)
	if !ok {
		return "", false
	}
	rest, keyword, ok = consumeDoctypeToken(rest)
	if !ok || keyword != "PUBLIC" {
		return "", false
	}
	rest, publicID, ok = consumeDoctypeQuoted(rest)
	if !ok {
		return "", false
	}
	rest, systemID, ok = consumeDoctypeQuoted(rest)
	if !ok {
		return "", false
	}
	if strings.TrimLeft(rest, " \t\r\n") != "" {
		return "", false
	}
	if !slices.Contains(standardEPUBDoctypes, standardDoctype{
		root: root, publicID: publicID, systemID: systemID,
	}) {
		return "", false
	}
	return root, true
}

func consumeDoctypeToken(rest string) (string, string, bool) {
	trimmed := strings.TrimLeft(rest, " \t\r\n")
	if len(trimmed) == len(rest) || trimmed == "" {
		return "", "", false
	}
	end := strings.IndexAny(trimmed, " \t\r\n'\"[")
	if end <= 0 {
		return "", "", false
	}
	return trimmed[end:], trimmed[:end], true
}

func consumeDoctypeQuoted(rest string) (string, string, bool) {
	trimmed := strings.TrimLeft(rest, " \t\r\n")
	if len(trimmed) == len(rest) || trimmed == "" {
		return "", "", false
	}
	quote := trimmed[0]
	if quote != '"' && quote != '\'' {
		return "", "", false
	}
	closing := strings.IndexByte(trimmed[1:], quote)
	if closing < 0 {
		return "", "", false
	}
	return trimmed[2+closing:], trimmed[1 : 1+closing], true
}

// procInstAttributes returns every value a processing instruction gives for
// one pseudo-attribute. The syntax looks like markup but is not, so the
// decoder hands the whole instruction over as raw text.
//
// Reading it as ordered pairs matters twice over. Searching for the name alone
// matches text inside an earlier attribute's value, which let a decoy steer
// the scan away from the real reference; and returning only the first match
// would let a repeated attribute hide a second one. The caller checks them
// all, and treats an instruction it cannot parse as unresolvable.
func procInstAttributes(instruction []byte, name string) ([]string, bool) {
	var values []string
	rest := string(instruction)
	for {
		rest = strings.TrimLeft(rest, " \t\r\n")
		if rest == "" {
			return values, true
		}
		separator := strings.IndexAny(rest, "= \t\r\n")
		if separator <= 0 {
			return values, false
		}
		key := rest[:separator]
		rest = strings.TrimLeft(rest[separator:], " \t\r\n")
		if !strings.HasPrefix(rest, "=") {
			return values, false
		}
		rest = strings.TrimLeft(rest[1:], " \t\r\n")
		if rest == "" {
			return values, false
		}
		quote := rest[0]
		if quote != '"' && quote != '\'' {
			return values, false
		}
		closing := strings.IndexByte(rest[1:], quote)
		if closing < 0 {
			return values, false
		}
		if strings.EqualFold(key, name) {
			values = append(values, rest[1:1+closing])
		}
		rest = rest[2+closing:]
	}
}

func inspectXMLAttributes(element xml.StartElement, scope xmlScope, container *zipContainer, part string) (xmlScope, bool, error) {
	for _, attribute := range element.Attr {
		// XML names are case-sensitive, so "xml:Base" is not xml:base and states
		// nothing. Matching it loosely honoured a base no renderer applies: one
		// that descends gave every later reference room to climb that it does
		// not have, and the reference then read as contained.
		if attribute.Name.Space != "http://www.w3.org/XML/1998/namespace" ||
			attribute.Name.Local != "base" {
			continue
		}
		value := strings.TrimSpace(attribute.Value)
		// A base is a locator like any other, so it is classified by the same
		// rule. Testing it separately let every later rule miss it.
		if isExternalXMLURI(value, scope.url, scope.home) {
			return xmlScope{}, true, nil
		}
		parsed, err := url.Parse(value)
		if err != nil {
			return xmlScope{}, false, fmt.Errorf("inspect XML base URI: %w", err)
		}
		// A base moves where later references resolve from, so containment has
		// to follow it. Checking them against the entry's own directory let a
		// base spend the distance and a reference cross the root after it.
		scope.home = resolveArchiveDir(scope.home, value)
		if scope.url != nil {
			parsed = scope.url.ResolveReference(parsed)
		}
		scope.url = parsed
	}
	// Resolve embedded images against both inherited and element-local XML Base.
	if container != nil && isODFExtension(container.ext) && (part == "content.xml" || part == "styles.xml" || part == "meta.xml") {
		element.Attr = container.inspectODFLinks(part, scope, element)
	}
	office := container != nil && container.links != nil
	epubContent := container != nil && container.ext == extensionEPUB &&
		!container.epubPackages[part] && part != "META-INF/container.xml"
	svgAnchorPassive := epubContent && epubSVGAnchorAllowsPassiveLink(element)
	for _, attribute := range element.Attr {
		value := strings.TrimSpace(attribute.Value)
		switch name := strings.ToLower(attribute.Name.Local); {
		case name == "targetmode":
			if strings.EqualFold(value, "External") {
				return xmlScope{}, true, nil
			}
		case name == "style":
			external, err := cssTextIsExternal([]byte(value), scope.url, scope.home)
			if err != nil {
				return xmlScope{}, false, err
			}
			if external {
				return xmlScope{}, true, nil
			}
		case name == "srcset":
			for candidate := range strings.SplitSeq(value, ",") {
				fields := strings.Fields(candidate)
				if len(fields) == 0 || isExternalXMLURI(fields[0], scope.url, scope.home) {
					return xmlScope{}, true, nil
				}
			}
		case name == "ping":
			for candidate := range strings.FieldsSeq(value) {
				if isExternalXMLURI(candidate, scope.url, scope.home) {
					return xmlScope{}, true, nil
				}
			}
		case office && threadedCommentURL(element.Name, attribute.Name):
			// Excel stores this click target directly. Non-web targets need the
			// same explicit approval as external hyperlink relationships.
			if !formatdetect.OfficeHyperlinkTarget(value) {
				container.links[officeLinkID{part: part}] = officeLink{external: true, review: true}
			}
		case epubContent && epubPassiveLink(element, attribute, value, svgAnchorPassive):
		case nonLocatorXMLAttribute(attribute), office && officeMetadata(part, scope.sheetData, element.Name, attribute.Name):
		default:
			if isExternalXMLURI(value, scope.url, scope.home) {
				return xmlScope{}, true, nil
			}
		}
	}
	return scope, false, nil
}

// xmlScope is where references in one element resolve from: the archive
// directory that containment is measured against, and any xml:base in effect.
type xmlScope struct {
	url       *url.URL
	home      string
	sheetData bool
}

// resolveArchiveDir moves an archive directory by a base reference. A rooted
// base names a directory from the container root; only a base carrying a scheme
// names nothing inside the archive, and clears the directory.
func resolveArchiveDir(home, base string) string {
	return formatdetect.ResolveArchiveDir(home, base)
}

// epubSVGAnchorAllowsPassiveLink reports whether an SVG <a> element lacks any
// xlink:actuate attribute that triggers outside an explicit user click.
func epubSVGAnchorAllowsPassiveLink(element xml.StartElement) bool {
	if element.Name != (xml.Name{Space: "http://www.w3.org/2000/svg", Local: "a"}) {
		return false
	}
	const xlink = "http://www.w3.org/1999/xlink"
	for _, attr := range element.Attr {
		if attr.Name == (xml.Name{Space: xlink, Local: "actuate"}) && attr.Value != "onRequest" {
			return false
		}
	}
	return true
}

// epubPassiveLink reports whether an attribute on an EPUB markup element is a
// clickable web or email hyperlink that does not load an external resource.
func epubPassiveLink(element xml.StartElement, attribute xml.Attr, value string, svgAnchorPassive bool) bool {
	switch element.Name.Space {
	case "http://www.w3.org/1999/xhtml":
		if (element.Name.Local != "a" && element.Name.Local != "area") || attribute.Name != (xml.Name{Local: "href"}) {
			return false
		}
	case "http://www.w3.org/2000/svg":
		const xlink = "http://www.w3.org/1999/xlink"
		if !svgAnchorPassive || (attribute.Name != (xml.Name{Local: "href"}) && attribute.Name != (xml.Name{Space: xlink, Local: "href"})) {
			return false
		}
	default:
		return false
	}
	return formatdetect.OfficeHyperlinkTarget(value)
}

// nonLocatorXMLAttribute reports attributes whose values name a vocabulary
// rather than a resource. Namespace declarations, xml:base, and compact URIs
// such as an OOXML relationship Type or an EPUB dcterms property all carry
// absolute URIs that no consumer fetches. Everything outside this set is
// treated as a locator.
func nonLocatorXMLAttribute(attribute xml.Attr) bool {
	if attribute.Name.Space == "xmlns" || attribute.Name.Local == "xmlns" {
		return true
	}
	if attribute.Name.Space == "http://www.w3.org/XML/1998/namespace" &&
		strings.EqualFold(attribute.Name.Local, "base") {
		return true
	}
	switch strings.ToLower(attribute.Name.Local) {
	// alttext holds the alternative text for a MathML formula, which is
	// commonly TeX and therefore full of backslashes. It names no resource.
	case "about", "alttext", "datatype", "descr", "prefix", "property", "rel", "resource",
		"title", "type", "typeof", "vocab":
		return true
	}
	return false
}

// markupStyleNamespace reports whether a <style> element carries CSS. ODF
// names an unrelated <style:style> element in its own namespace.
// documentBaseOrigin returns the directory a markup document's references
// resolve from, after any HTML <base href> it carries.
//
// Unlike xml:base, which shifts the subtree it appears on, <base> sets the base
// URI of the whole document: a renderer resolves every reference against it,
// including those written before it. The first one with an href wins. Reading
// it up front is what makes that document-wide effect representable in a single
// forward pass, and without it a base of "../../" moved where a renderer
// resolved while containment was still measured from the entry's own directory,
// so a later reference could spend the difference and leave the container.
func documentBaseOrigin(data []byte, home string, allowHTMLEntities bool) string {
	if home == "" {
		return home
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	if allowHTMLEntities {
		decoder.Entity = xml.HTMLEntity
	}
	for {
		token, err := decoder.Token()
		if err != nil {
			return home
		}
		element, ok := token.(xml.StartElement)
		if !ok || !isHTMLBase(element) {
			continue
		}
		for _, attribute := range element.Attr {
			// Only the unqualified href states the document base. A renderer
			// ignores a namespaced one, so honouring it would move the origin
			// somewhere the renderer never resolves from, and a base that
			// descends there would leave a reference measured with more room
			// than it has.
			if attribute.Name.Space != "" || !strings.EqualFold(attribute.Name.Local, "href") {
				continue
			}
			// The href is classified as a locator by the main pass, which is
			// where an external or escaping base is rejected. Here it only
			// moves the origin.
			shifted := resolveArchiveDir(home, attribute.Value)
			// Element names are case-sensitive to an XML parser and not to an
			// HTML one, so a document spelling it <BASE> is read both ways by
			// the readers that exist. Honouring it can only remove room from a
			// later reference, never add it: the parser that ignores the
			// element resolves from where the document sits.
			if element.Name.Local != "base" && archiveDirDepth(shifted) > archiveDirDepth(home) {
				return home
			}
			return shifted
		}
	}
}

// archiveDirDepth counts the directories a path names. The container root names
// none, and a deeper origin is one a reference has further to climb out of.
func archiveDirDepth(directory string) int {
	cleaned := path.Clean(directory)
	if cleaned == "." || cleaned == "" {
		return 0
	}
	return strings.Count(cleaned, "/") + 1
}

// isHTMLBase reports whether an element is the HTML <base>, which states the
// base URI of the document holding it. Only HTML has the element; an element of
// that name in another vocabulary states nothing, and treating it as a base
// would move the origin somewhere no renderer resolves from.
func isHTMLBase(element xml.StartElement) bool {
	if !strings.EqualFold(element.Name.Local, "base") {
		return false
	}
	return element.Name.Space == "" || element.Name.Space == "http://www.w3.org/1999/xhtml"
}

func markupStyleNamespace(space string) bool {
	switch space {
	case "", "http://www.w3.org/1999/xhtml", "http://www.w3.org/2000/svg":
		return true
	}
	return false
}

func cssTextIsExternal(data []byte, base *url.URL, home string) (bool, error) {
	references, err := cssReferences(data)
	if err != nil {
		return false, fmt.Errorf("inspect embedded CSS: %w", err)
	}
	for _, reference := range references {
		if isExternalXMLURI(reference, base, home) {
			return true, nil
		}
	}
	return false, nil
}

// isExternalXMLURI reports whether a reference leaves the document. A value is
// external when it names a host or uses a scheme that dereferences without
// one. Colon-bearing values that name no host stay local: a spreadsheet range
// such as A1:C3, a settings key such as ooo:view-settings, a compact URI, and
// a urn are all vocabulary, not locators.
func isExternalXMLURI(value string, base *url.URL, home string) bool {
	// Containment and host classification already discard the whitespace a
	// consumer discards. Scheme classification is the same question asked of
	// the same value, so it reads the same text: a leading space stopped
	// url.Parse from seeing a scheme at all, and " file:/etc/passwd" then
	// resolved as an ordinary relative name.
	value = stripReferenceWhitespace(value)
	if namesHostLocation(value) || escapesArchive(value, home) {
		return true
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return looksExternalText(value)
	}
	if base != nil {
		parsed = base.ResolveReference(parsed)
	}
	return externalURL(parsed)
}

// looksExternalText screens values that are not parseable URLs, such as the
// ODF length "0%". A consumer with a lenient parser could still dereference
// one, so keep a textual check rather than reading a parse failure as local.
func looksExternalText(value string) bool {
	lowered := strings.ToLower(value)
	if strings.Contains(lowered, "://") {
		return true
	}
	scheme, _, found := strings.Cut(lowered, ":")
	return found && dereferenceableScheme(scheme)
}

// namesHostLocation reports whether a value names a place outside the document
// by network authority or by Windows filesystem path. A consumer decodes a
// reference before resolving it, so the percent-encoded spelling names the
// same place as the literal one and is checked alongside it.
func namesHostLocation(value string) bool {
	if namesHostLocationLiterally(value) {
		return true
	}
	// A consumer that reads a backslash as a separator sees "/\host" and
	// "\/host" as the protocol-relative "//host". The mirrored spelling "\/"
	// was already caught as a rooted Windows path while "/\" was not, which
	// left one half of the same idea eligible.
	if strings.HasPrefix(normalizeReferencePath(value), "//") {
		return true
	}
	decoded, err := url.PathUnescape(value)
	return err == nil && decoded != value && namesHostLocationLiterally(decoded)
}

func namesHostLocationLiterally(value string) bool {
	// A consumer discards the whitespace before deciding what the value names,
	// so it decides here on the same text.
	stripped := stripReferenceWhitespace(value)
	// "//host/path" is protocol-relative; the UNC spelling "\\host\path" is
	// caught as a rooted Windows path.
	return strings.HasPrefix(stripped, "//") || hasDriveLetter(stripped) ||
		hasRootedBackslash(stripped)
}

// hasRootedBackslash reports whether a value is a Windows path rooted on the
// current drive, such as "\Users\victim\secret.txt". A package resource is
// named by a URI, so it is never spelled with backslashes, and the UNC and
// drive-letter spellings of the same idea are already rejected.
//
// A further separator is required so that a lone leading backslash, which is
// not a path at all, stays local: a TeX macro in an alt-text attribute begins
// that way.
func hasRootedBackslash(value string) bool {
	return strings.HasPrefix(value, `\`) && strings.ContainsAny(value[1:], `\/`)
}

// hasDriveLetter reports whether a value is a Windows drive-absolute path such
// as "C:\secret.txt". url.Parse reads the drive letter as a scheme, and a
// single letter is never a dereferenceable one, so the value would otherwise
// pass as a local reference. A package resource is named relative to the
// container or by an absolute part name, never by drive.
func hasDriveLetter(value string) bool {
	if len(value) < 3 || value[1] != ':' {
		return false
	}
	letter := value[0] | 0x20
	return letter >= 'a' && letter <= 'z' && (value[2] == '\\' || value[2] == '/')
}

// normalizeReferencePath reduces a reference to the path a consumer resolves.
// A query or fragment selects a position inside a resource rather than naming
// another one; a percent escape is another spelling of the character it
// encodes; and a Windows consumer reads a backslash as a separator.
//
// Every place that measures where a reference lands shares this, because
// decoding in one of them and not the other is what let an encoded spelling
// land somewhere the check never looked.
func normalizeReferencePath(value string) string {
	return formatdetect.NormalizeReferencePath(value)
}

// stripReferenceWhitespace removes the whitespace a consumer discards before it
// resolves a reference: a tab or newline anywhere in the value, and controls or
// spaces at either end. Both are required of a URL parser, so a value spelled
// with them names the same place as one spelled without, and measuring the
// untrimmed text read a leading space as a directory that absorbed a level of
// climb.
func stripReferenceWhitespace(value string) string {
	return formatdetect.StripReferenceWhitespace(value)
}

// escapesArchive reports whether a reference names a place outside the document
// it appears in. Every resource a package names lives inside the container, so
// a reference that resolves past the root names a file on the host instead.
// home is the directory of the entry holding the reference, and is empty for a
// standalone document, which has no container.
func escapesArchive(value, home string) bool {
	candidate := normalizeReferencePath(value)
	if candidate == "" {
		return false
	}
	if path.IsAbs(candidate) {
		// Inside a container a rooted path names the container root, which is
		// how a legitimate part such as "/xl/styles.xml" is spelled. A
		// standalone document has no root to name, so the same spelling pins a
		// location on the host, exactly as "C:\secret.txt" does.
		return home == ""
	}
	if home == "" {
		// A relative reference from a standalone document lands wherever the
		// consumer put the document. It pins nothing, so it names no place.
		return false
	}
	return leavesArchiveRoot(path.Clean(path.Join(home, candidate)))
}

// leavesArchiveRoot reports whether a cleaned path lands outside the container.
// path.Clean spells the root's own parent as ".." with no trailing separator,
// so a prefix test alone reads that one landing place as contained.
func leavesArchiveRoot(resolved string) bool {
	return formatdetect.LeavesArchiveRoot(resolved)
}

func externalURL(parsed *url.URL) bool {
	return parsed.Host != "" || dereferenceableScheme(parsed.Scheme)
}

// dereferenceableScheme reports schemes a consumer resolves on its own. A
// hostless form such as "http:169.254.169.254/latest" still reaches the
// network, so the scheme decides even when no authority was parsed. Values
// such as "A1:C3" and "urn:uuid:..." name nothing to fetch.
func dereferenceableScheme(scheme string) bool {
	switch strings.ToLower(scheme) {
	case "http", "https", "ftp", "ftps", "sftp", "ws", "wss", "gopher",
		"file", "data", "jar", "javascript", "vbscript":
		return true
	}
	return false
}

const odfOfficeNamespace = "urn:oasis:names:tc:opendocument:xmlns:office:1.0"

// odfTableNamespace is where ODF states how many times a row or cell repeats.
const odfTableNamespace = "urn:oasis:names:tc:opendocument:xmlns:table:1.0"

const odfTextNamespace = "urn:oasis:names:tc:opendocument:xmlns:text:1.0"

// xmlPositiveRepeat reads how many times an ODF row, cell or space repeats.
//
// XML attribute names are case-sensitive and belong to a namespace, so an
// attribute that differs in either is a different attribute and states nothing
// about the repeat. Matching the local name alone let a foreign attribute
// spelled the same way stand in for the real one: placed first, a repeat of 1
// hid a repeat of twenty thousand, and the cells it stands for were never
// counted against the limit.
//
// A document that repeats the attribute is invalid and a consumer need not
// agree which one it takes, so the largest is counted.
func xmlPositiveRepeat(attributes []xml.Attr, namespace, name string) (int64, error) {
	repeat := int64(1)
	for _, attribute := range attributes {
		// An unqualified attribute is taken as the table's own: a producer that
		// omits the declaration still means the repeat, and reading it as
		// foreign would leave those cells uncounted.
		if attribute.Name.Local != name ||
			(attribute.Name.Space != namespace && attribute.Name.Space != "") {
			continue
		}
		value, err := strconv.ParseInt(strings.TrimSpace(attribute.Value), 10, 64)
		if err != nil || value <= 0 {
			return 0, fmt.Errorf("ODF %s must be a positive integer", name)
		}
		repeat = max(repeat, value)
	}
	return repeat, nil
}

func saturatingAdd(left, right int64) int64 {
	if right > math.MaxInt64-left {
		return math.MaxInt64
	}
	return left + right
}

func saturatingAddProduct(total, left, right int64) int64 {
	if left != 0 && right > math.MaxInt64/left {
		return math.MaxInt64
	}
	return saturatingAdd(total, left*right)
}

func inspectVisualCapability(data []byte, declaredType string, policy InspectionPolicy) CapabilityRecord {
	metadata, err := DetectBytes(data, declaredType)
	if err != nil {
		return CapabilityRecord{Reason: CapabilityReasonMalformed, MediaType: declaredType}
	}
	if declaredType == "video/quicktime" &&
		(metadata.Kind != KindVideo || metadata.Container != "quicktime") {
		return CapabilityRecord{Reason: CapabilityReasonMalformed, MediaType: declaredType}
	}
	record := CapabilityRecord{MediaFamily: string(metadata.Kind), MediaType: metadata.MediaType,
		Format: string(metadata.Format), Measurements: CapabilityMeasurements{
			Pixels: metadata.Pixels(), Frames: int64(metadata.FrameCount), DurationMS: metadata.DurationMS,
		}}
	if metadata.Kind == KindVideo {
		info, ok := mp4Metadata(data)
		if !ok || !info.sampleAuthority {
			return CapabilityRecord{Reason: CapabilityReasonMalformed, MediaType: declaredType}
		}
		record.Measurements.Frames = info.frameCount
	}
	if policy.MaxPixels <= 0 || record.Measurements.Pixels > policy.MaxPixels ||
		policy.MaxFrames <= 0 || record.Measurements.Frames <= 0 ||
		record.Measurements.Frames > policy.MaxFrames ||
		metadata.Kind == KindVideo && (policy.MaxDurationMS <= 0 || !metadata.DurationKnown ||
			metadata.DurationMS > policy.MaxDurationMS) {
		record.Reason = CapabilityReasonVisualBounds
		return record
	}
	record.Eligible, record.Reason = true, CapabilityReasonEligible
	return record
}

func inspectPDF(ctx context.Context, data []byte, policy *InspectionPolicy) CapabilityRecord {
	record := CapabilityRecord{MediaFamily: "pdf", MediaType: "application/pdf", Format: "pdf"}
	measurements, err := formatdetect.InspectPDF(ctx, data, formatdetect.PDFLimits{
		TextOnly:         policy.PDFTextOnly,
		ImageStreams:     policy.PDFImageStreams,
		MaxExpandedBytes: policy.MaxExpandedBytes,
		MaxEntryBytes:    policy.MaxEntryBytes,
		MaxEntries:       policy.MaxEntries,
	})
	if errors.Is(err, formatdetect.ErrPDFEncrypted) && policy.UnlockPDF && (policy.pdfPassword != nil || policy.PDFPasswords != nil) {
		var unlocked []byte
		var password string
		var unlockErr error
		if policy.pdfPassword != nil {
			password = *policy.pdfPassword
			unlocked, unlockErr = formatdetect.DecryptPDF(ctx, data, password, policy.MaxExpandedBytes)
		} else {
			unlocked, password, unlockErr = formatdetect.UnlockPDF(ctx, data, policy.PDFPasswords, policy.MaxExpandedBytes)
		}
		err = unlockErr
		if err == nil {
			policy.pdfPassword = new(password)
			measurements, err = formatdetect.InspectPDF(ctx, unlocked, formatdetect.PDFLimits{
				TextOnly: policy.PDFTextOnly, ImageStreams: policy.PDFImageStreams,
				MaxExpandedBytes: policy.MaxExpandedBytes, MaxEntryBytes: policy.MaxEntryBytes, MaxEntries: policy.MaxEntries,
			})
			clear(unlocked)
		}
	}
	policy.PDFPasswords = nil
	if err != nil {
		switch {
		case errors.Is(err, formatdetect.ErrPDFEncrypted):
			record.Reason = CapabilityReasonEncryptedContainer
			if policy.UnlockPDF {
				record.Reason = CapabilityReasonPDFPasswordRequired
			}
		case errors.Is(err, formatdetect.ErrPDFExpandedBytes):
			record.Reason = CapabilityReasonExpandedBytes
		case errors.Is(err, formatdetect.ErrPDFEntryBytes):
			record.Reason = CapabilityReasonEntryBytes
		case errors.Is(err, formatdetect.ErrPDFEntryCount):
			record.Reason = CapabilityReasonEntryCount
		case errors.Is(err, formatdetect.ErrPDFUnbounded):
			record.Reason = CapabilityReasonUnboundedFamily
		case errors.Is(err, formatdetect.ErrPDFExternalReference):
			record.Reason = CapabilityReasonExternalReference
		case errors.Is(err, formatdetect.ErrPDFImageRasterBytes):
			record.Reason = CapabilityReasonVisualBounds
		default:
			record.Reason = CapabilityReasonMalformed
		}
		return record
	}
	record.Measurements.Pages = measurements.Pages
	record.Measurements.CompressedBytes = measurements.CompressedBytes
	record.Measurements.ExpandedBytes = measurements.ExpandedBytes
	record.Measurements.Entries = measurements.Entries
	record.Measurements.MaxEntryBytes = measurements.MaxEntryBytes
	if record.Measurements.Pages <= 0 {
		record.Reason = CapabilityReasonMalformed
		return record
	}
	if record.Measurements.Pages > policy.MaxPages {
		record.Reason = CapabilityReasonSemanticUnits
		return record
	}
	record.Eligible, record.Reason = true, CapabilityReasonEligible
	return record
}

// CountPDFPages returns the authoritative page-tree count, including encrypted
// PDFs that open with an empty user password. PDFs requiring a password return
// ErrPDFEncrypted. InspectCapability still applies the password-file policy.
func CountPDFPages(ctx context.Context, data []byte) (int64, error) {
	return formatdetect.CountPDFPagesWithEmptyPassword(ctx, data)
}

// PDFMetadata contains optional metadata resolved after core PDF validation.
type PDFMetadata struct {
	Facts  PDFFacts
	Pages  int64
	Info   PDFInfoMetadata
	XMP    []byte
	Issues []PDFMetadataIssue
}

// PDFFacts contains optional declared PDF observations.
type PDFFacts = formatdetect.PDFFacts

// PDFMetadataIssue identifies optional metadata that could not be resolved.
type PDFMetadataIssue struct {
	SourceField string
}

// PDFInfoMetadata contains the standard document information fields that
// Docbank recognizes.
type PDFInfoMetadata struct {
	Title, Author, Subject, Keywords, CreationDate, ModDate string
}

// HasPDFHeader accepts a leading PDF marker or a structurally valid prefixed PDF.
func HasPDFHeader(data []byte) bool {
	return formatdetect.HasPDFHeader(data)
}

// ReadPDFMetadata resolves PDF metadata from the validated object graph.
func ReadPDFMetadata(ctx context.Context, data []byte) (PDFMetadata, error) {
	metadata, err := formatdetect.ReadPDFMetadata(ctx, data)
	if err != nil {
		return PDFMetadata{}, err
	}
	issues := make([]PDFMetadataIssue, len(metadata.Issues))
	for index, issue := range metadata.Issues {
		issues[index] = PDFMetadataIssue{SourceField: issue.SourceField}
	}
	return PDFMetadata{
		Pages: metadata.Pages, Facts: metadata.Facts,
		Info: PDFInfoMetadata{
			Title: metadata.Info.Title, Author: metadata.Info.Author,
			Subject: metadata.Info.Subject, Keywords: metadata.Info.Keywords,
			CreationDate: metadata.Info.CreationDate, ModDate: metadata.Info.ModDate,
		},
		XMP: metadata.XMP, Issues: issues,
	}, nil
}

func quickTimeAudioCandidate(policy InspectionPolicy, baseType, ext string) bool {
	return policy.QuickTimeAudioTrack && (baseType == "video/quicktime" || ext == ".mov")
}

// inspectAudio hashes the whole bounded source while retaining only parser
// headers. Skipped audio and metadata bytes still contribute to source identity.
func inspectAudio(reader io.Reader, policy InspectionPolicy, baseType, ext string) (CapabilityRecord, error) {
	limited := &io.LimitedReader{R: reader, N: policy.MaxSourceBytes + 1}
	hash := sha256.New()
	buffered := bufio.NewReader(io.TeeReader(limited, hash))
	var record CapabilityRecord
	var err error
	if quickTimeAudioCandidate(policy, baseType, ext) {
		if baseType == "video/quicktime" && ext == ".mov" {
			record, err = inspectM4A(buffered, policy, true, true)
		} else {
			record.Reason = CapabilityReasonMalformed
		}
	} else if baseType == "audio/wav" || baseType == "audio/x-wav" || ext == ".wav" {
		record, err = inspectWAV(buffered, policy)
	} else if baseType == "audio/mp4" || baseType == "audio/x-m4a" || ext == ".m4a" || policy.VideoAudioTrack && baseType == "video/mp4" && ext == ".mp4" {
		video := policy.VideoAudioTrack && baseType == "video/mp4" && ext == ".mp4"
		record, err = inspectM4A(buffered, policy, video, false)
	} else {
		record, err = inspectMP3(buffered, policy)
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return CapabilityRecord{}, fmt.Errorf("media: read inspection source: %w", err)
	}
	// Read through the buffer so WriteTo cannot bypass a pending source error.
	if _, err := io.Copy(io.Discard, struct{ io.Reader }{buffered}); err != nil {
		return CapabilityRecord{}, fmt.Errorf("media: read inspection source: %w", err)
	}
	size := policy.MaxSourceBytes + 1 - limited.N
	digest := hex.EncodeToString(hash.Sum(nil))
	if size > policy.MaxSourceBytes {
		return sealCapabilityRecord(policy, size, digest, CapabilityRecord{Reason: CapabilityReasonSourceBytes})
	}
	if size != policy.ExpectedBytes {
		return CapabilityRecord{}, fmt.Errorf("media: source byte length %d does not match declared %d", size, policy.ExpectedBytes)
	}
	if digest != policy.ExpectedSHA256 {
		return CapabilityRecord{}, errors.New("media: source SHA-256 does not match declaration")
	}
	validIdentity := record.Format == "wav" && ext == ".wav" &&
		(baseType == "audio/wav" || baseType == "audio/x-wav") ||
		record.Format == "mp3" && ext == ".mp3" && baseType == "audio/mpeg" ||
		record.Format == "m4a" && ext == ".m4a" && (baseType == "audio/mp4" || baseType == "audio/x-m4a") ||
		policy.VideoAudioTrack && record.Format == "mp4" && ext == ".mp4" && baseType == "video/mp4" ||
		policy.QuickTimeAudioTrack && record.Format == "mov" && ext == ".mov" && baseType == "video/quicktime"
	if record.Eligible && !validIdentity {
		record.Eligible, record.Reason = false, CapabilityReasonMalformed
		record.videoAudioTrackProven, record.quickTimeAudioTrackProven = false, false
	}
	return sealCapabilityRecord(policy, size, digest, record)
}

func inspectWAV(reader *bufio.Reader, policy InspectionPolicy) (CapabilityRecord, error) {
	record := CapabilityRecord{MediaFamily: "audio", MediaType: "audio/wav", Format: "wav", Reason: CapabilityReasonMalformed}
	var header [12]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return record, err
	}
	if policy.ExpectedBytes < 44 || string(header[:4]) != "RIFF" || string(header[8:]) != "WAVE" ||
		int64(binary.LittleEndian.Uint32(header[4:8]))+8 != policy.ExpectedBytes {
		return record, nil
	}
	var byteRate, sampleRate, audioBytes uint32
	var audioFormat, channels, blockAlign, bitsPerSample uint16
	var seenFormat, seenAudio bool
	offset := int64(12)
	var chunk [8]byte
	var format [16]byte
	for offset+8 <= policy.ExpectedBytes {
		if _, err := io.ReadFull(reader, chunk[:]); err != nil {
			return record, err
		}
		chunkSize := binary.LittleEndian.Uint32(chunk[4:])
		size := int64(chunkSize)
		body := offset + 8
		if body+size+size%2 > policy.ExpectedBytes {
			return record, nil
		}
		skip := size + size%2
		switch string(chunk[:4]) {
		case "fmt ":
			if seenFormat || size < 16 {
				return record, nil
			}
			if _, err := io.ReadFull(reader, format[:]); err != nil {
				return record, err
			}
			skip -= 16
			seenFormat = true
			audioFormat = binary.LittleEndian.Uint16(format[:2])
			channels = binary.LittleEndian.Uint16(format[2:4])
			sampleRate = binary.LittleEndian.Uint32(format[4:8])
			byteRate = binary.LittleEndian.Uint32(format[8:12])
			blockAlign = binary.LittleEndian.Uint16(format[12:14])
			bitsPerSample = binary.LittleEndian.Uint16(format[14:])
		case "data":
			if seenAudio {
				return record, nil
			}
			seenAudio = true
			audioBytes = chunkSize
		}
		if _, err := io.CopyN(io.Discard, reader, skip); err != nil {
			return record, fmt.Errorf("reading WAV chunk: %w", err)
		}
		offset = body + size + size%2
	}
	bytesPerSample := uint64(bitsPerSample) / 8
	wantBlockAlign := uint64(channels) * bytesPerSample
	wantByteRate := uint64(sampleRate) * wantBlockAlign
	if offset != policy.ExpectedBytes || !seenFormat || !seenAudio ||
		(audioFormat != 1 && audioFormat != 3) || channels == 0 || sampleRate == 0 ||
		bitsPerSample == 0 || bitsPerSample%8 != 0 || wantBlockAlign == 0 ||
		wantBlockAlign > math.MaxUint16 || uint64(blockAlign) != wantBlockAlign ||
		wantByteRate > math.MaxUint32 || uint64(byteRate) != wantByteRate ||
		audioBytes == 0 || uint64(audioBytes)%wantBlockAlign != 0 || policy.MaxDurationMS <= 0 {
		return record, nil
	}
	record.Measurements.DurationMS = (int64(audioBytes)*1000 + int64(byteRate) - 1) / int64(byteRate)
	if record.Measurements.DurationMS > policy.MaxDurationMS {
		record.Reason = CapabilityReasonVisualBounds
		return record, nil
	}
	record.Eligible, record.Reason = true, CapabilityReasonEligible
	return record, nil
}

type mp3FrameHeader struct {
	version         byte
	sampleRate      uint64
	samples, length uint64
}

func inspectMP3(reader *bufio.Reader, policy InspectionPolicy) (CapabilityRecord, error) {
	record := CapabilityRecord{MediaFamily: "audio", MediaType: "audio/mpeg", Format: "mp3", Reason: CapabilityReasonMalformed}
	if policy.MaxDurationMS <= 0 {
		return record, nil
	}
	tagBytes, ok, err := readMP3LeadingTag(reader, policy.ExpectedBytes)
	if err != nil || !ok {
		return record, err
	}
	var reference mp3FrameHeader
	var seenFrame bool
	var totalSamples uint64
	for remaining := policy.ExpectedBytes - tagBytes; remaining > 0; {
		header, err := reader.Peek(4)
		if err != nil {
			return record, fmt.Errorf("reading MP3 frame header: %w", err)
		}
		if remaining == 128 && string(header[:3]) == "TAG" {
			if _, err := reader.Discard(128); err != nil {
				return record, fmt.Errorf("reading ID3v1 tag: %w", err)
			}
			break
		}
		frame, ok := parseMP3FrameHeader(header)
		if !ok || seenFrame && (frame.version != reference.version || frame.sampleRate != reference.sampleRate) {
			return record, nil
		}
		if !seenFrame {
			reference = frame
			seenFrame = true
		}
		if frame.length > uint64(remaining) || math.MaxUint64-totalSamples < frame.samples { // #nosec G115 -- remaining is positive.
			return record, nil
		}
		if _, err := reader.Discard(int(frame.length)); err != nil { // #nosec G115 -- frame.length is bounded by remaining source bytes.
			return record, fmt.Errorf("reading MP3 frame: %w", err)
		}
		totalSamples += frame.samples
		remaining -= int64(frame.length) // #nosec G115 -- frame.length is bounded by remaining source bytes.
	}
	if totalSamples == 0 {
		return record, nil
	}
	durationMS, ok := mp3DurationMilliseconds(totalSamples, reference.sampleRate)
	if !ok {
		return record, nil
	}
	record.Measurements.DurationMS = durationMS
	if durationMS > policy.MaxDurationMS {
		record.Reason = CapabilityReasonVisualBounds
		return record, nil
	}
	record.Eligible, record.Reason = true, CapabilityReasonEligible
	return record, nil
}

func readMP3LeadingTag(reader *bufio.Reader, sourceBytes int64) (int64, bool, error) {
	header, err := reader.Peek(3)
	if err != nil {
		return 0, false, fmt.Errorf("reading MP3 tag header: %w", err)
	}
	if string(header) == "ID3" {
		var data [10]byte
		if _, err := io.ReadFull(reader, data[:]); err != nil {
			return 0, false, err
		}
		version, revision, flags := data[3], data[4], data[5]
		var allowedFlags byte
		switch version {
		case 2:
			allowedFlags = 0xc0
		case 3:
			allowedFlags = 0xe0
		case 4:
			allowedFlags = 0xf0
		default:
			return 0, false, nil
		}
		if revision == 0xff || flags & ^allowedFlags != 0 {
			return 0, false, nil
		}
		tagSize := 0
		for _, value := range data[6:10] {
			if value&0x80 != 0 {
				return 0, false, nil
			}
			tagSize = tagSize<<7 | int(value)
		}
		if tagSize > maxID3v2TagBytes {
			return 0, false, nil
		}
		footerBytes := 0
		if version == 4 && flags&0x10 != 0 {
			footerBytes = 10
		}
		total := int64(10 + tagSize + footerBytes)
		if total >= sourceBytes {
			return 0, false, nil
		}
		if _, err := reader.Discard(tagSize); err != nil {
			return 0, false, fmt.Errorf("reading ID3v2 tag body: %w", err)
		}
		if footerBytes != 0 {
			var footer [10]byte
			if _, err := io.ReadFull(reader, footer[:]); err != nil {
				return 0, false, err
			}
			if !bytes.Equal(footer[:3], []byte("3DI")) || footer[3] != version || footer[4] != revision ||
				footer[5] != flags || !bytes.Equal(footer[6:10], data[6:10]) {
				return 0, false, nil
			}
		}
		return total, true, nil
	}
	return 0, true, nil
}

func parseMP3FrameHeader(data []byte) (mp3FrameHeader, bool) {
	if len(data) < 4 || data[0] != 0xff || data[1]&0xe0 != 0xe0 {
		return mp3FrameHeader{}, false
	}
	versionID := (data[1] >> 3) & 0x03
	if versionID == 1 || (data[1]>>1)&0x03 != 1 {
		return mp3FrameHeader{}, false
	}
	if data[3]&0x03 == 2 { // emphasis=2 is reserved by MPEG audio.
		return mp3FrameHeader{}, false
	}
	bitrateIndex := (data[2] >> 4) & 0x0f
	sampleRateIndex := (data[2] >> 2) & 0x03
	if bitrateIndex == 0 || bitrateIndex == 15 || sampleRateIndex == 3 {
		return mp3FrameHeader{}, false
	}
	var sampleRate, bitrate, samples, coefficient uint64
	switch versionID {
	case 3: // MPEG-1 Layer III.
		sampleRate = []uint64{44_100, 48_000, 32_000}[sampleRateIndex]
		bitrate = []uint64{32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}[bitrateIndex-1]
		samples, coefficient = 1_152, 144_000
	case 2: // MPEG-2 Layer III.
		sampleRate = []uint64{22_050, 24_000, 16_000}[sampleRateIndex]
		bitrate = []uint64{8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}[bitrateIndex-1]
		samples, coefficient = 576, 72_000
	case 0: // MPEG-2.5 Layer III.
		sampleRate = []uint64{11_025, 12_000, 8_000}[sampleRateIndex]
		bitrate = []uint64{8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}[bitrateIndex-1]
		samples, coefficient = 576, 72_000
	default:
		return mp3FrameHeader{}, false
	}
	length := coefficient*bitrate/sampleRate + uint64((data[2]>>1)&1)
	return mp3FrameHeader{version: versionID, sampleRate: sampleRate, samples: samples, length: length}, length >= 4
}

func mp3DurationMilliseconds(samples, sampleRate uint64) (int64, bool) {
	if samples == 0 || sampleRate == 0 || samples > math.MaxUint64/1_000 {
		return 0, false
	}
	milliseconds := (samples*1_000 + sampleRate - 1) / sampleRate
	if milliseconds > math.MaxInt64 {
		return 0, false
	}
	return int64(milliseconds), true
}

func inspectEPUBCSS(data []byte, stylesheet string, archiveNames map[string]bool) (bool, error) {
	references, err := cssReferences(data)
	if err != nil {
		return false, err
	}
	for _, reference := range references {
		if !referenceInArchive(reference, stylesheet, path.Dir(stylesheet), archiveNames) {
			return true, nil
		}
	}
	return false, nil
}

func cssReferences(data []byte) ([]string, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("CSS is not valid UTF-8")
	}
	lexer := csslexer.NewLexer(webparse.NewInput(bytes.NewReader(data)))
	references := make([]string, 0, 4)
	wantImport := false
	for {
		tokenType, token := lexer.Next()
		switch tokenType {
		case csslexer.ErrorToken:
			if errors.Is(lexer.Err(), io.EOF) {
				return references, nil
			}
			return nil, fmt.Errorf("lex CSS: %w", lexer.Err())
		case csslexer.BadStringToken, csslexer.BadURLToken:
			return nil, errors.New("CSS contains an invalid string or URL")
		case csslexer.WhitespaceToken, csslexer.CommentToken:
			continue
		case csslexer.AtKeywordToken:
			keyword, err := decodeCSSEscapes(token[1:])
			if err != nil {
				return nil, err
			}
			wantImport = strings.EqualFold(keyword, "import")
		case csslexer.URLToken:
			reference, err := cssURLTokenReference(token)
			if err != nil {
				return nil, err
			}
			references = append(references, reference)
			wantImport = false
		case csslexer.FunctionToken:
			name, err := decodeCSSEscapes(token[:len(token)-1])
			if err != nil {
				return nil, err
			}
			isURL := strings.EqualFold(name, "url")
			if wantImport && !isURL {
				return nil, errors.New("CSS import does not name a stylesheet")
			}
			if isURL {
				reference, err := cssURLFunctionReference(lexer)
				if err != nil {
					return nil, err
				}
				references = append(references, reference)
			}
			wantImport = false
		case csslexer.StringToken:
			if wantImport {
				reference, err := cssStringTokenValue(token)
				if err != nil {
					return nil, err
				}
				references = append(references, reference)
			}
			wantImport = false
		default:
			if wantImport {
				return nil, errors.New("CSS import does not name a stylesheet")
			}
		}
	}
}

func cssURLTokenReference(token []byte) (string, error) {
	open := bytes.IndexByte(token, '(')
	if open < 0 || len(token) <= open+1 || token[len(token)-1] != ')' {
		return "", errors.New("CSS URL is incomplete")
	}
	value := bytes.TrimSpace(token[open+1 : len(token)-1])
	if len(value) != 0 && (value[0] == '\'' || value[0] == '"') {
		return cssStringTokenValue(value)
	}
	return decodeCSSEscapes(value)
}

func cssURLFunctionReference(lexer *csslexer.Lexer) (string, error) {
	var value []byte
	quoted := false
	for {
		tokenType, token := lexer.Next()
		switch tokenType {
		case csslexer.ErrorToken:
			return "", errors.New("CSS URL function is incomplete")
		case csslexer.BadStringToken, csslexer.BadURLToken:
			return "", errors.New("CSS URL function is invalid")
		case csslexer.CommentToken:
			continue
		case csslexer.WhitespaceToken:
			value = append(value, token...)
		case csslexer.RightParenthesisToken:
			value = bytes.TrimSpace(value)
			if quoted {
				return cssStringTokenValue(value)
			}
			if bytes.ContainsAny(value, " \t\r\n\f") {
				return "", errors.New("CSS URL contains unescaped whitespace")
			}
			return decodeCSSEscapes(value)
		case csslexer.StringToken:
			if len(bytes.TrimSpace(value)) != 0 {
				return "", errors.New("CSS URL has multiple values")
			}
			quoted = true
			value = append(value, token...)
		default:
			if quoted {
				return "", errors.New("CSS URL has content after its string")
			}
			value = append(value, token...)
		}
	}
}

func cssStringTokenValue(token []byte) (string, error) {
	if len(token) < 2 || token[len(token)-1] != token[0] || (token[0] != '\'' && token[0] != '"') {
		return "", errors.New("CSS string is incomplete")
	}
	return decodeCSSEscapes(token[1 : len(token)-1])
}

func decodeCSSEscapes(data []byte) (string, error) {
	var decoded strings.Builder
	decoded.Grow(len(data))
	for index := 0; index < len(data); {
		if data[index] != '\\' {
			decoded.WriteByte(data[index])
			index++
			continue
		}
		index++
		if index == len(data) {
			return "", errors.New("CSS escape is incomplete")
		}
		if isCSSNewline(data[index]) {
			if data[index] == '\r' && index+1 < len(data) && data[index+1] == '\n' {
				index++
			}
			index++
			continue
		}
		start := index
		for index < len(data) && index-start < 6 && isCSSHex(data[index]) {
			index++
		}
		if start != index {
			value, err := strconv.ParseUint(string(data[start:index]), 16, 32)
			if err != nil {
				return "", fmt.Errorf("decode CSS escape: %w", err)
			}
			character := utf8.RuneError
			if value > 0 && value <= unicode.MaxRune {
				candidate := rune(value) // #nosec G115 -- bounded above by unicode.MaxRune
				if utf8.ValidRune(candidate) {
					character = candidate
				}
			}
			decoded.WriteRune(character)
			if index < len(data) && isCSSWhitespace(data[index]) {
				if data[index] == '\r' && index+1 < len(data) && data[index+1] == '\n' {
					index++
				}
				index++
			}
			continue
		}
		decoded.WriteByte(data[index])
		index++
	}
	return decoded.String(), nil
}

// referenceInArchive reports whether a reference names an entry of
// the archive holding it, which is what makes it local.
//
// The reference is reduced the way a consumer reduces it before resolving, as
// every other reference is. Measuring the unreduced text let a leading space
// hide the "//" that makes a reference protocol-relative, and the space then
// became part of a directory name: with an entry crafted to carry that name,
// url(" //host/x") named an archive entry here and a host to a renderer.
func referenceInArchive(reference, part, home string, archiveNames map[string]bool) bool {
	reference = stripReferenceWhitespace(reference)
	parsed, err := url.Parse(reference)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || strings.HasPrefix(reference, "//") {
		return false
	}
	referencePath, err := url.PathUnescape(parsed.EscapedPath())
	if err != nil || path.IsAbs(referencePath) || strings.Contains(referencePath, "\\") {
		return false
	}
	if referencePath == "" {
		return archiveNames[part]
	}
	resolved := path.Clean(path.Join(home, referencePath))
	if resolved == "." || path.IsAbs(resolved) || leavesArchiveRoot(resolved) {
		return false
	}
	return archiveNames[resolved]
}

func isCSSHex(value byte) bool {
	return value >= '0' && value <= '9' || value >= 'a' && value <= 'f' || value >= 'A' && value <= 'F'
}

func isCSSWhitespace(value byte) bool {
	return value == ' ' || value == '\t' || isCSSNewline(value)
}

func isCSSNewline(value byte) bool {
	return value == '\r' || value == '\n' || value == '\f'
}

func readZIPEntry(file *zip.File, limit int64) ([]byte, error) {
	return formatdetect.ReadZIPEntry(file, limit)
}

func hasZIPSignature(data []byte) bool {
	return len(data) >= 4 && (bytes.Equal(data[:4], []byte("PK\x03\x04")) ||
		bytes.Equal(data[:4], []byte("PK\x05\x06")))
}

// epubPackageManifest returns the package document path and the media type the
// manifest declares for each resource it names. A reader interprets a resource
// by its declared type, so inspection must follow that declaration rather than
// the entry's filename.
func epubPackageManifest(files []*zip.File, limit int64) (map[string]bool, contentDeclarations, error) {
	records, err := formatdetect.ReadPackages(files, limit)
	if err != nil {
		return nil, nil, err
	}
	packages := make(map[string]bool)
	declared := make(contentDeclarations)
	for _, record := range records {
		packages[record.Path] = true
		for _, item := range record.Manifest.Items {
			href := item.HRef
			if index := strings.IndexAny(href, "?#"); index >= 0 {
				href = href[:index]
			}
			if href == "" {
				continue
			}
			for _, directory := range formatdetect.ManifestBases(path.Dir(record.Path), record.Base, record.Manifest.Base, item.Base) {
				resource, err := formatdetect.ArchivePath(href, directory)
				if err == nil {
					declared.add(resource, normalizeDeclaredType(item.MediaType))
				}
			}
		}
	}
	return packages, declared, nil
}

// contentDeclarations maps an archive entry to the content types its container
// declares for it. An OOXML part has exactly one type. An EPUB container that
// lists several renditions can declare one entry more than once, and each
// declaration decides how some reader interprets those bytes, so inspection
// has to satisfy all of them rather than pick a winner.
type contentDeclarations map[string][]string

func (declarations contentDeclarations) add(name, mediaType string) {
	if slices.Contains(declarations[name], mediaType) {
		return
	}
	declarations[name] = append(declarations[name], mediaType)
}

func (declarations contentDeclarations) contains(name, mediaType string) bool {
	return slices.Contains(declarations[name], mediaType)
}

// decides reports whether an entry is of the given type. A container states the
// type of every part it names, so a declaration settles the question in both
// directions: a part declared as something else is not this type whatever its
// name suggests. Only an entry the container never declared falls back.
func (declarations contentDeclarations) decides(name, mediaType string, fallback bool) bool {
	if _, declared := declarations[name]; declared {
		return declarations.contains(name, mediaType)
	}
	return fallback
}

func (declarations contentDeclarations) anyXML(name string) bool {
	return slices.ContainsFunc(declarations[name], isXMLMediaType)
}

// normalizeDeclaredType reduces a declared content type to its bare media type.
// A parameter such as "; charset=utf-8" does not change how a consumer reads a
// resource, so it must not change whether inspection reads it either.
func normalizeDeclaredType(value string) string {
	lowered := strings.ToLower(strings.TrimSpace(value))
	parsed, _, err := mime.ParseMediaType(lowered)
	if err != nil {
		return lowered
	}
	return parsed
}

// isXMLMediaType reports whether a declared media type makes a consumer parse
// the resource as markup. The "+xml" suffix is the structured-syntax suffix
// every OOXML part type carries.
func isXMLMediaType(mediaType string) bool {
	if strings.HasSuffix(mediaType, "+xml") {
		return true
	}
	switch mediaType {
	case "application/xml", "text/xml", "text/html":
		return true
	}
	return false
}

// ooxmlDeclaredTypes maps each OOXML part to the content type the package
// declares for it. A part is markup because [Content_Types].xml says so, not
// because of how it is named.
func ooxmlDeclaredTypes(files []*zip.File, limit int64) contentDeclarations {
	var contentTypes *zip.File
	for _, file := range files {
		if file.Name == "[Content_Types].xml" {
			contentTypes = file
			break
		}
	}
	if contentTypes == nil {
		return nil
	}
	body, err := readZIPEntry(contentTypes, limit)
	if err != nil {
		return nil
	}
	var document struct {
		Defaults []struct {
			Extension   string `xml:"Extension,attr"`
			ContentType string `xml:"ContentType,attr"`
		} `xml:"Default"`
		Overrides []struct {
			PartName    string `xml:"PartName,attr"`
			ContentType string `xml:"ContentType,attr"`
		} `xml:"Override"`
	}
	if err := xml.Unmarshal(body, &document); err != nil {
		// The part is inspected as XML in its own right; a parse failure is
		// classified there rather than silently trusted here.
		return nil
	}
	// Two Defaults may claim one extension, the way two Overrides may claim one
	// part. The package is invalid either way and consumers need not agree on
	// which wins, so every part carrying that extension is inspected under both:
	// keeping only the last let a second declaration of "opaque" hide parts that
	// a consumer taking the first reads as markup.
	byExtension := make(map[string][]string, len(document.Defaults))
	for _, def := range document.Defaults {
		extension := "." + strings.ToLower(strings.TrimSpace(def.Extension))
		declaredType := normalizeDeclaredType(def.ContentType)
		if !slices.Contains(byExtension[extension], declaredType) {
			byExtension[extension] = append(byExtension[extension], declaredType)
		}
	}
	declared := make(contentDeclarations, len(files))
	for _, file := range files {
		if declaredTypes, ok := byExtension[strings.ToLower(path.Ext(file.Name))]; ok {
			declared[file.Name] = slices.Clone(declaredTypes)
		}
	}
	overridden := make(map[string]bool, len(document.Overrides))
	for _, override := range document.Overrides {
		declaredType := normalizeDeclaredType(override.ContentType)
		for _, part := range declaredPartNames(override.PartName) {
			// An Override replaces the Default for that part rather than adding
			// to it, but a part named by two Overrides is declared twice. The
			// package is invalid either way and consumers need not agree on
			// which one wins, so the part is inspected under both: keeping only
			// the last let a second declaration of "opaque" hide a part that a
			// consumer taking the first reads as markup.
			if !overridden[part] {
				overridden[part] = true
				delete(declared, part)
			}
			declared.add(part, declaredType)
		}
	}
	return declared
}

// declaredPartNames returns the archive entries a declared part name refers to.
// A part name is a URI path rooted at the container: it may be percent-encoded
// and may carry dot segments, and a consumer resolves both before matching. A
// spelling that matched no entry left its part undeclared and inspected only by
// its filename, which is the bypass reading declarations was meant to close.
//
// Both container formats that declare part types share this, because handling a
// spelling in one and not the other is how the two drifted apart before.
func declaredPartNames(value string) []string {
	names := make([]string, 0, 2)
	trimmed := strings.TrimSpace(value)
	for _, spelling := range []string{trimmed, decodedPath(trimmed)} {
		// The separator that marks the package root may itself be encoded, so
		// it is stripped from each spelling after that spelling is decoded.
		// Stripping only the literal one left "%2Fxl%2Freport.bin" rooted, and
		// a rooted name matches no archive entry.
		spelling = strings.TrimPrefix(spelling, "/")
		if spelling == "" {
			continue
		}
		cleaned := path.Clean(spelling)
		if !slices.Contains(names, cleaned) {
			names = append(names, cleaned)
		}
	}
	return names
}

// decodedPath returns the percent-decoded spelling of a path, or "" when it has
// none distinct from the original.
func decodedPath(value string) string {
	decoded, err := url.PathUnescape(value)
	if err != nil || decoded == value {
		return ""
	}
	return decoded
}

// odfDeclaredTypes maps each ODF part to the content type META-INF/manifest.xml
// declares for it. ODF states the type of every part it carries, the way OOXML
// states it in [Content_Types].xml and EPUB states it in the package manifest.
// Reading only the other two left an ODF part classified by its file name, so a
// drawing declared as SVG under a name such as "Pictures/image.dat" was stored
// without ever being read as the markup a renderer parses it as.
func odfDeclaredTypes(files []*zip.File, limit int64) contentDeclarations {
	var manifest *zip.File
	for _, file := range files {
		if file.Name == "META-INF/manifest.xml" {
			manifest = file
			break
		}
	}
	if manifest == nil {
		return nil
	}
	body, err := readZIPEntry(manifest, limit)
	if err != nil {
		return nil
	}
	var document struct {
		Entries []struct {
			FullPath  string `xml:"full-path,attr"`
			MediaType string `xml:"media-type,attr"`
		} `xml:"file-entry"`
	}
	if err := xml.Unmarshal(body, &document); err != nil {
		// The part is inspected as XML in its own right; a parse failure is
		// classified there rather than silently trusted here.
		return nil
	}
	declared := make(contentDeclarations, len(document.Entries))
	for _, entry := range document.Entries {
		declaredType := normalizeDeclaredType(entry.MediaType)
		for _, part := range declaredPartNames(entry.FullPath) {
			declared.add(part, declaredType)
		}
	}
	return declared
}

func isTextFamily(ext, mediaType string) bool {
	candidate, ok := formatdetect.CandidateFormatByMediaType(mediaType)
	if ok && slices.Contains([]string{
		"txt", "markdown", "rst", "latex", "json", "jsonl", "xml", "yaml",
		"go", "python", "javascript", "eml", "csv",
	}, candidate.ID) {
		return true
	}
	return slices.Contains([]string{".txt", ".md", ".csv", ".json", ".jsonl", ".xml", ".yaml", ".yml", ".eml"}, ext)
}

func isZIPFamily(ext, mediaType string, data []byte) bool {
	return len(data) >= 4 && bytes.Equal(data[:4], []byte("PK\x03\x04")) ||
		strings.Contains(mediaType, "officedocument") || mediaType == "application/epub+zip" ||
		slices.Contains([]string{".docx", ".pptx", ".xlsx", ".odt", ".ods", ".odp", extensionEPUB}, ext)
}

// isODFExtension reports whether a container states its part types in
// META-INF/manifest.xml rather than in [Content_Types].xml.
func isODFExtension(ext string) bool {
	return slices.Contains([]string{".odt", ".ods", ".odp"}, ext)
}

func looksNestedContainer(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return slices.Contains([]string{".zip", extensionEPUB, ".pptx", ".xlsx", ".docx", ".odt", ".ods", ".odp"}, ext)
}

func requiresDocumentFormatDetection(family string) bool {
	return slices.Contains([]string{"text", "structured", "source", "mail", "pdf", "word", "presentation", "spreadsheet", "ebook"}, family)
}

// IsMHTMLFilename reports whether a saved page can be read under this name.
func IsMHTMLFilename(filename string) bool {
	switch strings.ToLower(filepath.Ext(filename)) {
	case extensionMHTML, ".mht", ".doc":
		return true
	}
	return false
}

func filenameAllowsFormat(extension, format string) bool {
	allowed := map[string][]string{
		"pdf": {".pdf"}, "docx": {".docx"}, "odt": {".odt"}, "pptx": {".pptx"}, "odp": {".odp"}, "xlsx": {".xlsx"}, "ods": {".ods"},
		"epub": {extensionEPUB}, "csv": {".csv"}, "txt": {".txt"},
		"markdown": {".md", ".markdown"}, "rst": {".rst"}, "latex": {".tex", ".latex"},
		"json": {".json"}, "jsonl": {".jsonl", ".ndjson"}, "xml": {".xml"},
		"yaml": {".yaml", ".yml"}, "go": {".go"}, "python": {".py"},
		"javascript": {".js", ".mjs", ".cjs"}, "eml": {".eml"},
	}
	return slices.Contains(allowed[format], extension)
}

func filenameAllowsVisualFormat(extension, format string) bool {
	allowed := map[string][]string{
		string(FormatJPEG): {".jpg", ".jpeg"}, string(FormatPNG): {".png"},
		string(FormatWebP): {".webp"}, string(FormatGIF): {".gif"}, string(FormatMP4): {".mp4"},
	}
	return slices.Contains(allowed[format], extension)
}

func validSHA256(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func sha256Hex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}
