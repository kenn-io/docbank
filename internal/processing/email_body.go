package processing

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/store"
	"golang.org/x/net/html"
)

const emailBodyMaxBytes = 16 << 20
const emailObservationTimeLayout = "2006-01-02T15:04:05.000000000Z"

// emailBodyUnitBytes is the evidence unit size; a 16 MiB body takes at most 17.
const emailBodyUnitBytes = 1 << 20

// emailHeaderText omits fields with no stored text, including invalid UTF-8 and over-limit headers.
func emailHeaderText(fields document.EmailFieldsV1) string {
	var groups []string
	for _, group := range [][]document.EmailDecodedFieldV1{fields.From, fields.Subject} {
		var b strings.Builder
		for _, field := range group {
			if field.Text == nil {
				continue
			}
			value := strings.TrimSpace(strings.Map(func(r rune) rune {
				if unicode.IsControl(r) || r == '`' {
					return ' '
				}
				return r
			}, *field.Text))
			if value == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(value)
		}
		if value := strings.TrimSpace(b.String()); value != "" {
			groups = append(groups, value)
		}
	}
	return strings.Join(groups, "\n")
}

// headerFirst joins the header to a body that fits one search segment with it,
// so sender, subject, and body words match together; a longer body keeps its
// own segment boundaries behind a separate header unit.
func headerFirst(ctx context.Context, header, body string, unitBytes, maxSegmentRunes int) ([]document.SourceEvidenceUnitV1, error) {
	if header == "" {
		return bodyUnits(ctx, body, unitBytes)
	}
	joined := header
	if body != "" {
		joined += "\n\n" + body
	}
	if utf8.RuneCountInString(literalBlock(joined)) <= maxSegmentRunes {
		return bodyUnits(ctx, joined, len(joined))
	}
	// Decoded headers are bounded to 1 MiB; separators can add a few bytes.
	// Keep them in one unit so a maximum-size body still fits the profile.
	units, err := bodyUnits(ctx, header, max(unitBytes, len(header)))
	if err != nil {
		return nil, err
	}
	bodyBlocks, err := bodyUnits(ctx, body, unitBytes)
	if err != nil {
		return nil, err
	}
	units = append(units, bodyBlocks...)
	for i := range units {
		units[i].Order = i
	}
	return units, nil
}

func emailViewHeader(view store.EmailMetadataView) string {
	if view.Evidence.Inventory != nil {
		for _, message := range view.Evidence.Inventory.Messages {
			if message.Path == "1" {
				return emailHeaderText(message.Fields)
			}
		}
	}
	return ""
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
func emailUnit(text string) document.SourceEvidenceUnitV1 {
	return document.SourceEvidenceUnitV1{Text: text,
		Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorGeneric,
			IndexOrigin: document.EvidenceIndexOriginNone}}
}

func bodyUnits(ctx context.Context, s string, unitBytes int) ([]document.SourceEvidenceUnitV1, error) {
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
		unit := emailUnit(block)
		unit.Order = len(units)
		units = append(units, unit)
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
	tokenizer := html.NewTokenizer(strings.NewReader(string(body)))
	tokenizer.SetMaxBuf(emailBodyMaxBytes + 1)
	var out strings.Builder
	appendText := func(text []byte) error {
		if len(text) > emailBodyMaxBytes-out.Len() {
			return emailBodyUnavailableError("body_text_limit")
		}
		_, _ = out.Write(text)
		return nil
	}
	templateDepth := 0
	rawIgnored := ""
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		token := tokenizer.Next()
		switch token {
		case html.ErrorToken:
			if !errors.Is(tokenizer.Err(), io.EOF) {
				return "", tokenizer.Err()
			}
			return strings.TrimSpace(out.String()), nil
		case html.TextToken:
			if templateDepth == 0 && rawIgnored == "" {
				if err := appendText(tokenizer.Text()); err != nil {
					return "", err
				}
			}
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			name, _ := tokenizer.TagName()
			tag := string(name)
			if rawIgnored != "" {
				if token == html.EndTagToken && tag == rawIgnored {
					rawIgnored = ""
				}
				continue
			}
			if tag == "template" {
				if token == html.EndTagToken {
					templateDepth = max(0, templateDepth-1)
				} else {
					templateDepth++
				}
				continue
			}
			if tag == "script" || tag == "style" || tag == "noscript" {
				if token != html.EndTagToken {
					rawIgnored = tag
				}
				continue
			}
			if templateDepth > 0 {
				continue
			}
			if emailBodyBlock(tag) {
				if err := appendText([]byte{'\n'}); err != nil {
					return "", err
				}
			}
		case html.CommentToken, html.DoctypeToken:
		}
	}
}
func emailBodyBlock(tag string) bool {
	switch tag {
	case "address", "article", "aside", "blockquote", "br", "caption", "dd", "details", "dialog", "div", "dl", "dt", "fieldset", "figcaption", "figure", "footer", "form", "h1", "h2", "h3", "h4", "h5", "h6", "header", "hgroup", "hr", "li", "main", "nav", "ol", "p", "pre", "section", "summary", "table", "tbody", "td", "tfoot", "th", "thead", "tr", "ul":
		return true
	default:
		return false
	}
}

// emailRenditionCatalog keeps ArtifactPublisher's staging and verification flow,
// binding only its final transaction to the exact selected email attachment.
type emailRenditionCatalog struct {
	emailCatalog

	attachmentID, partPath, recipe, reason string
}

func (c emailRenditionCatalog) StageRenditionBuild(ctx context.Context, record store.RenditionBuildRecord) error {
	return c.StageEmailBodyBuild(ctx, record)
}

func (c emailRenditionCatalog) PublishRendition(ctx context.Context, attachment store.RenditionAttachmentRecord, head store.RenditionHeadRecord) (store.LexicalGeneration, error) {
	return c.PublishEmailBody(ctx,
		store.EmailBodyPublication{EmailAttachmentID: c.attachmentID,
			PartPath:              c.partPath,
			BodyRecipeFingerprint: c.recipe,
			Reason:                c.reason,
			RenditionAttachment:   attachment,
			RenditionHead:         head})
}
func publishEmailBody(ctx context.Context, catalog emailCatalog, blobs emailBlobs, view store.EmailMetadataView) error {
	recipe, err := EmailBodyRecipeFingerprint(view.Evidence.Recipe)
	if err != nil {
		return err
	}
	var selected *document.EmailAlternativeV1
	if view.Evidence.Inventory != nil {
		for _, message := range view.Evidence.Inventory.Messages {
			if message.Path != "1" || message.SelectedBodyPath == nil {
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
	// Mail whose body can't be indexed is still found by its sender and subject.
	header := emailViewHeader(view)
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
		text, err = readEmailBodyText(ctx, blobs, *selected)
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
		reason = string(unavailable)
		staged, err = stageEmailBody(ctx, catalog, view, header, "")
	}
	if err != nil {
		return err
	}
	if _, err = catalog.MigrateLegacyPlainText(ctx); err != nil {
		return err
	}
	path, _, _ := store.EmailBodyAuthority(view.Evidence)
	adapter := emailRenditionCatalog{emailCatalog: catalog, attachmentID: view.Attachment.ID, partPath: path, recipe: recipe, reason: reason}
	publisher, err := NewArtifactPublisher(adapter, blobs)
	if err != nil {
		return err
	}
	_, err = publisher.PublishRendition(ctx, staged)
	return err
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

func stageEmailBody(ctx context.Context, catalog emailCatalog, view store.EmailMetadataView, header, text string) (StagedRendition, error) {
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
	units, err := headerFirst(ctx, header, text, emailBodyUnitBytes, profile.EvidenceLexical.MaxSegmentRunes)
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
	partPath, bodySHA256, bodySize := store.EmailBodyAuthority(view.Evidence)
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
	build := store.RenditionBuildRecord{ID: buildID,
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
		CompletedAt:                       store.Now().UTC().Format(emailObservationTimeLayout),
		DeclaredArtifactCount:             2}
	var payloads []StagedArtifact
	for _, a := range []struct {
		role string
		data []byte
	}{{"normalized_evidence", evidenceBytes}, {"sanitized_markdown", rendition.Markdown}} {
		checksum := renditionBytesSHA256(a.data)
		id := renditionArtifactID(buildID, a.role, 0, checksum)
		build.Artifacts = append(build.Artifacts,
			store.RenditionArtifactRecord{ID: id,
				Role:     a.role,
				BlobHash: checksum,
				Checksum: checksum,
				Size:     int64(len(a.data)),
				State:    store.RenditionArtifactVerified})
		payloads = append(payloads, StagedArtifact{ID: id, Payload: bytes.NewReader(a.data)})
	}
	for _, u := range rendition.Units {
		build.Units = append(build.Units, store.RenditionUnitRecord{ID: u.ID, EvidenceUnitID: u.EvidenceUnitID, Order: u.Order, Checksum: u.Checksum, HeadingPath: u.HeadingPath, Locator: u.Locator})
	}
	for _, s := range rendition.LexicalSegments {
		build.LexicalSegments = append(build.LexicalSegments,
			store.RenditionLexicalSegmentRecord{ID: s.ID,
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
	} else if !errors.Is(err, store.ErrNotFound) {
		return StagedRendition{}, err
	}
	record := store.ProcessingProfileRecord{Fingerprint: fp.Profile,
		CanonicalProfile:               canonical,
		RenditionRequestFingerprint:    fp.RenditionRequest,
		EvidenceLexicalFingerprint:     fp.EvidenceLexical,
		RetentionDisclosureFingerprint: fp.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary}
	attachment := store.RenditionAttachmentRecord{ID: store.RenditionAttachmentID(buildID, view.Version.ID, fp.Profile),
		VaultID:          catalog.VaultID(),
		ContentVersionID: view.Version.ID,
		BuildID:          buildID,
		Profile:          record,
		AttachedAt:       store.Now().UTC().Format(emailObservationTimeLayout)}
	return StagedRendition{Rendition: rendition,
			RenditionPolicy: rp,
			Build:           build,
			Attachment:      attachment,
			Head: store.RenditionHeadRecord{ContentVersionID: attachment.ContentVersionID,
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
