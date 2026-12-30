package processing

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/kit/htmltext"
)

const emailBodyMaxBytes = 16 << 20
const emailObservationTimeLayout = "2006-01-02T15:04:05.000000000Z"

// emailBodyUnitBytes is the evidence unit size; a 16 MiB body takes at most 17.
const emailBodyUnitBytes = 1 << 20

// emailHeaderText omits fields with no stored text, including invalid UTF-8 and over-limit headers.
func emailHeaderText(fields document.EmailFieldsV1) string {
	var values []string
	for _, field := range slices.Concat(fields.From, fields.Subject) {
		if field.Text == nil {
			continue
		}
		value := strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, *field.Text))
		if value != "" {
			values = append(values, value)
		}
	}
	return strings.Join(values, "\n")
}

// headerFirst joins short messages while preserving longer body segment boundaries.
func headerFirst(ctx context.Context, header, body string, maxSegmentRunes int) ([]document.SourceEvidenceUnitV1, error) {
	if header != "" {
		joined := header
		if body != "" {
			joined += "\n\n" + body
		}
		if utf8.RuneCountInString(literalBlock(joined)) <= maxSegmentRunes {
			return bodyUnitsSized(ctx, joined, max(emailBodyUnitBytes, len(joined)))
		}
	}
	units, err := bodyUnits(ctx, body)
	if err != nil || header == "" {
		return units, err
	}
	headers, err := bodyUnitsSized(ctx, header, max(emailBodyUnitBytes, len(header)))
	if err != nil {
		return nil, err
	}
	units = append(headers, units...)
	for i := range units {
		units[i].Order = i
	}
	return units, nil
}

type emailBodyUnavailableError string

func (e emailBodyUnavailableError) Error() string { return string(e) }

func literalBlock(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "\n" + s + "\n" + fence
}
func bodyUnits(ctx context.Context, s string) ([]document.SourceEvidenceUnitV1, error) {
	return bodyUnitsSized(ctx, s, emailBodyUnitBytes)
}

func bodyUnitsSized(ctx context.Context, s string, unitBytes int) ([]document.SourceEvidenceUnitV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(s) > emailBodyMaxBytes {
		return nil, emailBodyUnavailableError("body_text_limit")
	}
	if !utf8.ValidString(s) {
		return nil, errors.New("email body text is not valid UTF-8")
	}
	if strings.ContainsRune(s, '\x00') {
		return nil, emailBodyUnavailableError("unsupported_body")
	}
	var units []document.SourceEvidenceUnitV1
	for len(s) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := min(len(s), unitBytes)
		for end < len(s) && !utf8.RuneStart(s[end]) {
			end--
		}
		if end == 0 {
			return nil, errors.New("email body unit boundary invariant failed")
		}
		block := literalBlock(s[:end])
		if len(block) > 4_000_000 {
			return nil, errors.New("email body source unit bound invariant failed")
		}
		units = append(units,
			document.SourceEvidenceUnitV1{Order: len(units),
				Text: block,
				Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorGeneric,
					IndexOrigin: document.EvidenceIndexOriginNone}})
		s = s[end:]
	}
	return units, nil
}

func emailBodyText(ctx context.Context, kind document.EmailBodyKind, body []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(body) > emailBodyMaxBytes {
		return "", emailBodyUnavailableError("body_text_limit")
	}
	if !utf8.Valid(body) {
		return "", errors.New("email body artifact is not valid UTF-8")
	}
	switch kind {
	case "plain":
		return string(body), nil
	case "html":
	default:
		return "", emailBodyUnavailableError("unsupported_body")
	}
	text, err := htmltext.Convert(string(body), htmltext.Options{})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err != nil {
		return "", emailBodyUnavailableError("unsupported_body")
	}
	if len(text) > emailBodyMaxBytes {
		return "", emailBodyUnavailableError("body_text_limit")
	}
	return text, nil
}

// emailRenditionCatalog keeps ArtifactPublisher's staging and verification flow,
// binding only its final transaction to the exact selected email attachment.
type emailRenditionCatalog struct {
	emailCatalog

	attachmentID, partPath, recipe string
}

func (c emailRenditionCatalog) StageRenditionBuild(ctx context.Context, record processingstore.RenditionBuildRecord) error {
	return c.StageEmailBodyBuild(ctx, record)
}

func (c emailRenditionCatalog) PublishRendition(ctx context.Context, attachment processingstore.RenditionAttachmentRecord, head corestore.RenditionHeadRecord) (processingstore.LexicalGeneration, error) {
	return c.PublishEmailBody(ctx,
		peoplestore.EmailBodyPublication{EmailAttachmentID: c.attachmentID,
			PartPath:              c.partPath,
			BodyRecipeFingerprint: c.recipe,
			RenditionAttachment:   attachment,
			RenditionHead:         head})
}
func publishEmailBody(ctx context.Context, catalog emailCatalog, blobs emailBlobs, view photostore.EmailMetadataView) error {
	recipe, err := EmailBodyRecipeFingerprint(view.Evidence.Recipe)
	if err != nil {
		return err
	}
	var selected *document.EmailAlternativeV1
	var root document.EmailMessageV1
	var header string
	if view.Evidence.Inventory != nil {
		for _, message := range view.Evidence.Inventory.Messages {
			if message.Path != "1" {
				continue
			}
			// Mail whose body can't be indexed is still found by its sender and subject.
			header = emailHeaderText(message.Fields)
			root = message
			if message.SelectedBodyPath == nil {
				continue
			}
			for _, alternative := range message.Alternatives {
				if alternative.PartPath == *message.SelectedBodyPath {
					selected = new(alternative)
					break
				}
			}
		}
	}
	var text, reason string
	var partPath *string
	switch {
	case selected == nil:
		reason = "no_supported_body"
		if view.Evidence.Inventory == nil {
			reason = "inventory_unavailable"
		}
	case selected.Display == nil:
		if header == "" {
			return errors.New("selected email body has no display authority")
		}
	default:
		partPath = new(selected.PartPath)
		text, err = emailSearchText(ctx, blobs, view.Evidence.Inventory.Parts, root, *selected, emailBodyMaxBytes)
		if unavailable, ok := errors.AsType[emailBodyUnavailableError](err); ok {
			text, reason = "", string(unavailable)
		} else if err != nil {
			return err
		} else if strings.TrimSpace(text) == "" {
			reason = "empty_body"
		}
	}
	if reason != "" && header == "" {
		return catalog.RecordEmailBodyUnavailable(ctx, view.Attachment.ID, recipe, partPath, reason)
	}
	staged, err := stageEmailBody(ctx, catalog, view, header, text)
	if unavailable, ok := errors.AsType[emailBodyUnavailableError](err); ok {
		if header == "" {
			return catalog.RecordEmailBodyUnavailable(ctx, view.Attachment.ID, recipe, partPath, string(unavailable))
		}
		staged, err = stageEmailBody(ctx, catalog, view, header, "")
	}
	if err != nil {
		return err
	}
	if _, err = catalog.MigrateLegacyPlainText(ctx); err != nil {
		return err
	}
	path, _, _ := photostore.EmailBodyAuthority(view.Evidence)
	adapter := emailRenditionCatalog{emailCatalog: catalog, attachmentID: view.Attachment.ID, partPath: path, recipe: recipe}
	publisher, err := NewArtifactPublisher(adapter, blobs)
	if err != nil {
		return err
	}
	_, err = publisher.PublishRendition(ctx, staged)
	return err
}

// emailSearchText returns the text a mail program shows for one message: each
// inline text part in order, and one version of each multipart/alternative. The
// version holding the selected body wins unless it has no text. Parts that would
// take the text past maxBytes are left out.
func emailSearchText(ctx context.Context, blobs emailBlobs, parts []document.EmailPartV1, message document.EmailMessageV1, selected document.EmailAlternativeV1, maxBytes int) (string, error) {
	children := map[string][]string{}
	mediaTypes := map[string]string{}
	var doubtful []string
	for _, part := range parts {
		if part.MessagePath != message.Path {
			continue
		}
		if part.ParentPath != nil && part.Path != message.Path {
			children[*part.ParentPath] = append(children[*part.ParentPath], part.Path)
		}
		if part.Media.Declared != nil {
			mediaTypes[part.Path] = *part.Media.Declared
		}
		if part.TextDoubtful() {
			doubtful = append(doubtful, part.Path)
		}
	}
	bodies := map[string]document.EmailAlternativeV1{}
	for _, alternative := range message.Alternatives {
		if alternative.DisplayState == document.EmailDisplayAvailable {
			bodies[alternative.PartPath] = alternative
		}
	}
	var out strings.Builder
	// Leave room for the text of the selected body until the walk reaches it.
	selectedText, err := readEmailBodyText(ctx, blobs, selected)
	if err != nil {
		return "", err
	}
	reserved := 0
	if strings.TrimSpace(selectedText) != "" {
		reserved = len("\n\n") + len(selectedText)
	}
	var walk func(path string) error
	walk = func(path string) error {
		if body, ok := bodies[path]; ok {
			text, err := selectedText, error(nil)
			if path == selected.PartPath {
				reserved = 0
			} else {
				// Any other part that can't be indexed is left out.
				text, err = readEmailBodyText(ctx, blobs, body)
				if _, unavailable := errors.AsType[emailBodyUnavailableError](err); unavailable || strings.ContainsRune(text, '\x00') {
					return nil
				}
			}
			if err != nil || strings.TrimSpace(text) == "" {
				return err
			}
			separator := ""
			if out.Len() > 0 {
				separator = "\n\n"
			}
			if out.Len()+len(separator)+len(text)+reserved <= maxBytes {
				out.WriteString(separator + text)
			}
			return nil
		}
		versions := children[path]
		if mediaTypes[path] != "multipart/alternative" {
			for _, child := range versions {
				if err := walk(child); err != nil {
					return err
				}
			}
			return nil
		}
		// Later versions are richer, so try them first after the selected one. A
		// damaged version comes last.
		slices.Reverse(versions)
		rank := func(child string) int {
			within := func(path string) bool { return path == child || strings.HasPrefix(path, child+".") }
			switch {
			case within(selected.PartPath):
				return 0
			case slices.ContainsFunc(doubtful, within):
				return 2
			}
			return 1
		}
		slices.SortStableFunc(versions, func(a, b string) int { return rank(a) - rank(b) })
		before := out.Len()
		for _, child := range versions {
			if err := walk(child); err != nil || out.Len() > before {
				return err
			}
		}
		return nil
	}
	err = walk(message.Path)
	return out.String(), err
}

func readEmailBodyText(ctx context.Context, blobs emailBlobs, selected document.EmailAlternativeV1) (string, error) {
	ref := selected.Display
	stream, size, err := blobs.OpenStreamContext(ctx, ref.SHA256)
	if err != nil {
		return "", err
	}
	if size != ref.Size || size > emailBodyMaxBytes {
		return "", errors.Join(errors.New("selected email body stream size differs from canonical reference"), stream.Close())
	}
	body, readErr := io.ReadAll(io.LimitReader(stream, ref.Size+1))
	if err := errors.Join(readErr, stream.Close()); err != nil {
		return "", err
	}
	if int64(len(body)) != ref.Size || renditionBytesSHA256(body) != ref.SHA256 {
		return "", errors.New("selected email body bytes differ from canonical reference")
	}
	return emailBodyText(ctx, selected.Kind, body)
}

func stageEmailBody(ctx context.Context, catalog emailCatalog, view photostore.EmailMetadataView, header, text string) (StagedRendition, error) {
	profile, err := document.EmailBodyProfileV1(view.Evidence.Recipe)
	if err != nil {
		return StagedRendition{}, err
	}
	canonical, fp, err := document.CanonicalProfile(profile)
	if err != nil {
		return StagedRendition{}, err
	}
	ep, rp, err := document.RenditionExecutionPoliciesForProfileV1(profile)
	if err != nil {
		return StagedRendition{}, err
	}
	units, err := headerFirst(ctx, header, text, profile.EvidenceLexical.MaxSegmentRunes)
	if err != nil {
		return StagedRendition{}, err
	}
	evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{ContractVersion: document.SourceEvidenceContractV1,
		Completeness: document.EvidenceDegradedProvenance,
		Family:       "text",
		UnitKind:     document.EvidenceUnitGeneric,
		Omissions: []document.SourceEvidenceOmissionV1{{Kind: document.EvidenceOmissionField,
			Field:  "natural_provenance",
			Reason: "Selected body converted to derived generic text blocks; exact MIME authority retained separately."}},
		Units: units},
		ep)
	if err != nil {
		return StagedRendition{}, err
	}
	evidenceBytes, evidenceHash, err := document.MarshalNormalizedEvidenceV1(evidence)
	if err != nil {
		return StagedRendition{}, err
	}
	rendition, err := document.BuildRenditionV1(evidence, rp)
	if err != nil {
		return StagedRendition{}, err
	}
	if err = checkEmailBodyRendition(rendition); err != nil {
		return StagedRendition{}, err
	}
	if err = ctx.Err(); err != nil {
		return StagedRendition{}, err
	}
	recipe, err := EmailBodyRecipeFingerprint(view.Evidence.Recipe)
	if err != nil {
		return StagedRendition{}, err
	}
	partPath, bodySHA256, bodySize := photostore.EmailBodyAuthority(view.Evidence)
	receipt := document.EmailBodyReceiptV1{ContractVersion: document.EmailBodyReceiptContractV1,
		SourceSHA256:          view.Version.BlobHash,
		SourceSize:            view.Version.Size,
		EmailGenerationID:     view.Generation.ID,
		EmailChecksum:         view.Generation.Checksum,
		PartPath:              partPath,
		BodySHA256:            bodySHA256,
		BodySize:              bodySize,
		BodyRecipeFingerprint: recipe,
		EvidenceChecksum:      evidenceHash,
		RenditionChecksum:     rendition.Checksum,
		MarkdownChecksum:      rendition.MarkdownChecksum}
	receiptBytes, _, err := document.MarshalEmailBodyReceiptV1(receipt)
	if err != nil {
		return StagedRendition{}, err
	}
	buildID, err := document.EmailBodyBuildID(receipt)
	if err != nil {
		return StagedRendition{}, err
	}
	operation, err := document.EmailBodyOperationID(recipe)
	if err != nil {
		return StagedRendition{}, err
	}
	authorization, err := document.EmailBodyAuthorizationChecksum(receipt.SourceSHA256, receipt.SourceSize, recipe)
	if err != nil {
		return StagedRendition{}, err
	}
	policy := jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
	build := processingstore.RenditionBuildRecord{ID: buildID,
		VaultID:                           catalog.VaultID(),
		SourceSHA256:                      view.Version.BlobHash,
		RenditionRequestFingerprint:       fp.RenditionRequest,
		EvidenceLexicalFingerprint:        fp.EvidenceLexical,
		CapturedArtifactPolicyFingerprint: renditionBytesSHA256(policy),
		CapturedArtifactPolicy:            policy,
		AuthorizationChecksum:             authorization,
		ProviderOperationID:               operation,
		ProviderReceipt:                   receiptBytes,
		EvidenceChecksum:                  evidenceHash,
		RenditionChecksum:                 rendition.Checksum,
		MarkdownChecksum:                  rendition.MarkdownChecksum,
		Completeness:                      rendition.Completeness,
		CompletedAt:                       corestore.Now().UTC().Format(emailObservationTimeLayout),
		DeclaredArtifactCount:             2}
	var payloads []StagedArtifact
	for _, a := range []struct {
		role string
		data []byte
	}{{"normalized_evidence", evidenceBytes}, {"sanitized_markdown", rendition.Markdown}} {
		checksum := renditionBytesSHA256(a.data)
		id := renditionArtifactID(buildID, a.role, 0, checksum)
		build.Artifacts = append(build.Artifacts,
			processingstore.RenditionArtifactRecord{ID: id,
				Role:     a.role,
				BlobHash: checksum,
				Checksum: checksum,
				Size:     int64(len(a.data)),
				State:    processingstore.RenditionArtifactVerified})
		payloads = append(payloads, StagedArtifact{ID: id, Payload: bytes.NewReader(a.data)})
	}
	for _, u := range rendition.Units {
		build.Units = append(build.Units, processingstore.RenditionUnitRecord{ID: u.ID, EvidenceUnitID: u.EvidenceUnitID, Order: u.Order, Checksum: u.Checksum, HeadingPath: u.HeadingPath, Locator: u.Locator})
	}
	for _, s := range rendition.LexicalSegments {
		build.LexicalSegments = append(build.LexicalSegments,
			processingstore.RenditionLexicalSegmentRecord{ID: s.ID,
				UnitID:    s.UnitID,
				Order:     s.Order,
				CharStart: s.CharStart,
				CharEnd:   s.CharEnd,
				Checksum:  s.Checksum,
				Text:      s.Text})
	}
	for _, w := range rendition.Warnings {
		build.Warnings = append(build.Warnings, w.Code)
	}
	stored, err := catalog.RenditionBuild(ctx, buildID)
	if err == nil {
		build.CompletedAt = stored.CompletedAt
	} else if !errors.Is(err, corestore.ErrNotFound) {
		return StagedRendition{}, err
	}
	record := processingstore.ProcessingProfileRecord{Fingerprint: fp.Profile,
		CanonicalProfile:               canonical,
		RenditionRequestFingerprint:    fp.RenditionRequest,
		EvidenceLexicalFingerprint:     fp.EvidenceLexical,
		RetentionDisclosureFingerprint: fp.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary}
	attachment := processingstore.RenditionAttachmentRecord{ID: processingstore.RenditionAttachmentID(buildID, view.Version.ID, fp.Profile),
		VaultID:          catalog.VaultID(),
		ContentVersionID: view.Version.ID,
		BuildID:          buildID,
		Profile:          record,
		AttachedAt:       corestore.Now().UTC().Format(emailObservationTimeLayout)}
	return StagedRendition{Rendition: rendition,
			RenditionPolicy: rp,
			Build:           build,
			Attachment:      attachment,
			Head: corestore.RenditionHeadRecord{ContentVersionID: attachment.ContentVersionID,
				ProcessingProfileFingerprint: fp.Profile,
				AttachmentID:                 attachment.ID,
				PublishedAt:                  attachment.AttachedAt},
			Artifacts: payloads},
		nil
}
func checkEmailBodyRendition(rendition document.RenditionV1) error {
	for _, warning := range rendition.Warnings {
		if warning.Code == "truncated" {
			return emailBodyUnavailableError("body_render_limit")
		}
	}
	return nil
}
