package processing

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"os"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/pdftext"
	"go.kenn.io/docbank/internal/store"
)

const PDFTextProfileName = "docbank-pdf-text"
const PDFTextMaxDocumentBytes = 500 << 20

// readPDFCoveragePage bounds both evidence reads and returned page numbers.
func readPDFCoveragePage(ctx context.Context, ids []string, builds map[string]string, read func(context.Context, string) ([]int, error)) ([]PageTextGap, string, bool, error) {
	type result struct {
		pages []int
		err   error
	}
	cache := make(map[string]result)
	var gaps []PageTextGap
	remaining := 8192
	unavailable := false
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, "", false, err
		}
		build := builds[id]
		if build == "" {
			continue
		}
		r, ok := cache[build]
		if !ok {
			if len(cache) == 16 {
				return gaps, statusPartial, unavailable, nil
			}
			r.pages, r.err = read(ctx, build)
			cache[build] = r
		}
		if err := ctx.Err(); err != nil {
			return nil, "", false, err
		}
		if r.err != nil {
			unavailable = true
			continue
		}
		end := min(len(r.pages), remaining)
		if end > 0 {
			gaps = append(gaps, PageTextGap{ContentVersionID: id, Pages: r.pages[:end]})
			remaining -= end
		}
		if remaining == 0 {
			if end < len(r.pages) {
				return gaps, statusPartial, unavailable, nil
			}
			for _, later := range ids[i+1:] {
				if builds[later] != "" {
					return gaps, statusPartial, unavailable, nil
				}
			}
			return gaps, "", unavailable, nil
		}
	}
	return gaps, "", unavailable, nil
}

// NewPDFTextProfile constructs the daemon's local PDF text profile.
func NewPDFTextProfile() (string, ProfileConfig, error) {
	provider, err := pdftext.New(pdftext.Profile{MaxDocumentBytes: PDFTextMaxDocumentBytes, MaxPages: 5_000})
	if err != nil {
		return "", ProfileConfig{}, err
	}
	sourceBinding := store.LengthPrefixedSHA256("docbank/pdf-text-source/v1")
	descriptor := provider.Descriptor()
	profile := document.ProcessingProfileV1{
		ContractVersion: document.ProcessingProfileContractV1,
		Rendition: &document.RenditionBindingV1{ //nolint:gosec // Contains a stable non-secret local binding identity.
			Name: "docbank-pdf-text", AdapterContract: pdftext.AdapterContract,
			Descriptor:               document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint},
			AuthorizationFingerprint: store.LengthPrefixedSHA256("docbank/pdf-text-authorization/v1", sourceBinding),
			CredentialBinding:        "credential:local-pdf-text",
			DeploymentFingerprint:    sourceBinding, DisclosureFingerprint: store.LengthPrefixedSHA256(
				"docbank/pdf-text-disclosure/v1", sourceBinding),
			TrustBoundary: string(descriptor.TrustBoundary), MaxDocumentBytes: PDFTextMaxDocumentBytes,
			MaxResponseBytes: 16 << 20, MaxUnits: 5_000,
			RequestedArtifacts:       []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
			UploadOptionsFingerprint: store.LengthPrefixedSHA256("docbank/pdf-text-upload/v1", sourceBinding),
		},
		EvidenceLexical: document.EvidenceLexicalPolicyV1{
			CompletenessFingerprint:     store.LengthPrefixedSHA256("docbank/pdf-text-completeness/v1"),
			LexicalSegmenterFingerprint: store.LengthPrefixedSHA256("docbank/pdf-text-segmenter/v1"),
			MaxDocumentChars:            16 << 20, MaxSegmentRunes: 1 << 20, MaxUnitRunes: 1 << 20,
			NormalizedEvidenceContract: document.NormalizedEvidenceContractV1,
			NormalizerFingerprint:      store.LengthPrefixedSHA256("docbank/pdf-text-normalizer/v1"),
			RenditionContract:          document.RenditionContractV1,
			SanitizerFingerprint:       store.LengthPrefixedSHA256("docbank/pdf-text-sanitizer/v1"),
			SourceEvidenceContract:     document.SourceEvidenceContractV1,
		},
		Retrieval: document.RetrievalPolicyV1{LexicalLimit: 100, VectorLimit: 100},
		RetentionDisclosure: document.RetentionDisclosurePolicyV1{
			AttachmentPolicyFingerprint: store.LengthPrefixedSHA256("docbank/pdf-text-attachments/v1"),
			ConsentFingerprint:          store.LengthPrefixedSHA256("docbank/pdf-text-consent/v1", sourceBinding),
			RetainSanitizedMarkdown:     true, RetainTypedArtifacts: true,
			TrustBoundary: string(descriptor.TrustBoundary),
		},
	}
	return PDFTextProfileName, ProfileConfig{Profile: profile, RenditionProvider: provider}, nil
}

// PDFPagesWithoutText reads omissions from one retained build.
func (service *Service) PDFPagesWithoutText(ctx context.Context, buildID string) ([]int, error) {
	build, err := service.catalog.RenditionBuild(ctx, buildID)
	if err != nil {
		return nil, err
	}
	evidence, _, err := service.renditionEvidence(ctx, build)
	if err != nil {
		return nil, err
	}
	var pages []int
	if evidence.Family == "pdf" {
		for _, omission := range evidence.Omissions {
			if omission.Reason == "no_text_layer" && omission.Locator != nil {
				pages = append(pages, int(omission.Locator.Start))
			}
		}
	}
	return pages, nil
}

// ErrCombinedPDFTextTooLarge means the typed and scanned pages together exceed the text limit.
var ErrCombinedPDFTextTooLarge = errors.New("combined PDF text exceeds the text limit")

// CombinedPDFText renders a scanned PDF reading with the text-layer pages the reader did not read,
// from the two saved renditions. It returns nil when the reading has every page the text layer has.
func (service *Service) CombinedPDFText(ctx context.Context, version store.ContentVersion, reading store.RenditionBuildRecord) ([]byte, error) {
	profile := service.profiles[PDFTextProfileName]
	layer, err := service.catalog.ActiveRendition(ctx, version.ID, profile.record.Fingerprint)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	read := make(map[int64]bool, len(reading.Units))
	for _, unit := range reading.Units {
		read[unit.Locator.Start] = true
	}
	if !slices.ContainsFunc(layer.Build.Units, func(unit store.RenditionUnitRecord) bool { return !read[unit.Locator.Start] }) {
		return nil, nil
	}
	readEvidence, _, err := service.renditionEvidence(ctx, reading)
	if err != nil {
		return nil, err
	}
	layerEvidence, _, err := service.renditionEvidence(ctx, layer.Build)
	if err != nil {
		return nil, err
	}
	units := readEvidence.Units
	for _, unit := range layerEvidence.Units {
		if !read[unit.Locator.Start] {
			units = append(units, unit)
		}
	}
	chars := 0
	for _, unit := range units {
		chars += utf8.RuneCountInString(unit.Text)
	}
	if chars > profile.portable.EvidenceLexical.MaxDocumentChars {
		return nil, ErrCombinedPDFTextTooLarge
	}
	slices.SortStableFunc(units, func(a, b document.NormalizedEvidenceUnitV1) int { return cmp.Compare(a.Locator.Start, b.Locator.Start) })
	source := document.SourceEvidenceV1{ContractVersion: document.SourceEvidenceContractV1, Family: "pdf",
		UnitKind: document.EvidenceUnitPage, Completeness: document.EvidenceComplete}
	shown := make(map[int64]bool, len(units))
	for order, unit := range units {
		shown[unit.Locator.Start] = true
		source.Units = append(source.Units, document.SourceEvidenceUnitV1{Order: order, Text: unit.Text,
			HeadingPath: unit.HeadingPath, Locator: document.SourceEvidenceLocatorV1(unit.Locator)})
	}
	// Pages neither rendition has stay listed as omitted.
	for _, omission := range readEvidence.Omissions {
		if omission.Locator == nil || shown[omission.Locator.Start] {
			continue
		}
		locator := document.SourceEvidenceLocatorV1(*omission.Locator)
		source.Omissions = append(source.Omissions, document.SourceEvidenceOmissionV1{Kind: omission.Kind, Reason: omission.Reason, Locator: &locator})
		source.Completeness = document.EvidencePartial
	}
	// The text layer's limits hold a whole document; the reader's hold only the pages it reads.
	evidencePolicy, renditionPolicy, err := document.RenditionExecutionPoliciesForProfileV1(profile.portable)
	if err != nil {
		return nil, err
	}
	evidence, err := document.NormalizeEvidenceV1(source, evidencePolicy)
	if err != nil {
		return nil, fmt.Errorf("combining PDF text: %w", err)
	}
	rendition, err := document.BuildRenditionV1(evidence, renditionPolicy)
	if err != nil {
		return nil, fmt.Errorf("combining PDF text: %w", err)
	}
	// The source may declare parameters; the frontmatter names the bare type.
	mediaType, _, err := mime.ParseMediaType(version.MimeType)
	if err != nil {
		return nil, fmt.Errorf("combining PDF text: %w", err)
	}
	rendition, _, err = document.EnvelopeRenditionV1(rendition, document.RenditionEnvelopeV1{
		BuildID: reading.ID, SourceSHA256: reading.SourceSHA256, SourceFormat: "pdf", SourceMediaType: mediaType,
		RenditionRequestFingerprint: reading.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:  reading.EvidenceLexicalFingerprint,
		NormalizedEvidenceContract:  document.NormalizedEvidenceContractV1, UnitKind: document.EvidenceUnitPage,
	})
	if err != nil {
		return nil, fmt.Errorf("combining PDF text: %w", err)
	}
	return rendition.Markdown, nil
}

// PDFSourcePagesWithoutText reads gaps from the built-in profile for a source version.
func (service *Service) PDFSourcePagesWithoutText(ctx context.Context, versionID string) ([]int, error) {
	profile, ok := service.profiles[PDFTextProfileName]
	if !ok {
		return nil, nil
	}
	builds, err := service.catalog.PDFTextCandidates(ctx, []string{versionID}, profile.record.Fingerprint)
	buildID := builds[versionID]
	if err != nil || buildID == "" {
		return nil, err
	}
	return service.PDFPagesWithoutText(ctx, buildID)
}

// PDFPageGaps reads bounded page omissions for the exact source fence.
func (service *Service) PDFPageGaps(ctx context.Context, fence SourceFence) ([]PageTextGap, string, bool, error) {
	profile, ids, err := service.profileFence(PDFTextProfileName, fence)
	if err != nil {
		return nil, "", false, err
	}
	builds, err := service.catalog.PDFTextCandidates(ctx, ids, profile.record.Fingerprint)
	if err != nil {
		return nil, "", false, err
	}
	return readPDFCoveragePage(ctx, ids, builds, service.PDFPagesWithoutText)
}

// PDFTextRunner admits automatic PDFs through the shared rendition lifecycle.
type PDFTextRunner struct {
	Service          *Service
	Profile          string
	mu               sync.Mutex
	skips            map[string]bool
	skipLimit        int
	skipWarned       bool
	passwordFile     os.FileInfo
	passwordFileErr  string
	passwordRevision uint64
}

func (r *PDFTextRunner) profileName() string {
	if r.Profile != "" {
		return r.Profile
	}
	return PDFTextProfileName
}

func (r *PDFTextRunner) maxSkips() int {
	if r.skipLimit > 0 {
		return r.skipLimit
	}
	return localTextSkipLimit
}

// Initialize grants local consent only when no prior decision exists.
func (r *PDFTextRunner) Initialize(ctx context.Context) error {
	if r.profileName() != PDFTextProfileName {
		return nil
	}
	p := r.Service.profiles[r.profileName()]
	for _, request := range r.Service.profileConsentRequests(p) {
		_, err := r.Service.catalog.AuthorizeProviderOperation(ctx, request)
		state, err := processingConsentState(err)
		if err != nil {
			return err
		}
		if state == "required" {
			return r.Service.grantProfileConsent(ctx, p, nil)
		}
	}
	return nil
}

func (r *PDFTextRunner) targets(ctx context.Context, after string, limit int) ([]store.DocumentSummary, error) {
	return r.listTargets(ctx, after, limit, false)
}

func (r *PDFTextRunner) listTargets(ctx context.Context, after string, limit int, includeWaiting bool) ([]store.DocumentSummary, error) {
	active, err := r.Service.ProfileConsentActive(ctx, r.profileName())
	if err != nil || !active {
		return nil, err
	}
	r.checkPasswordFile()
	p := r.Service.profiles[r.profileName()]
	var out []store.DocumentSummary
	for len(out) < limit {
		const pageSize = 1000
		items, err := r.Service.catalog.PDFTextTargetsAfter(ctx, p.record.Fingerprint, after, p.portable.Rendition.MaxDocumentBytes, pageSize, includeWaiting)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		for _, item := range items {
			if !r.skips[item.ContentVersionID] {
				out = append(out, item)
				if len(out) == limit {
					break
				}
			}
		}
		r.mu.Unlock()
		if len(out) == limit {
			return out, nil
		}
		if len(items) < pageSize {
			return out, nil
		}
		after = items[len(items)-1].ContentVersionID
	}
	return out, nil
}

func (r *PDFTextRunner) checkPasswordFile() uint64 {
	p := r.Service.profiles[r.profileName()]
	if provider, ok := p.provider.(interface{ PDFPasswordsRevision() (os.FileInfo, error) }); ok {
		info, statErr := provider.PDFPasswordsRevision()
		errText := ""
		if statErr != nil {
			errText = statErr.Error()
		}
		r.mu.Lock()
		changed := errText != r.passwordFileErr || (info == nil) != (r.passwordFile == nil)
		if info != nil && r.passwordFile != nil {
			changed = changed || !os.SameFile(info, r.passwordFile) || info.Size() != r.passwordFile.Size() || info.Mode() != r.passwordFile.Mode() || !info.ModTime().Equal(r.passwordFile.ModTime())
		}
		if changed {
			clear(r.skips)
			r.skipWarned = false
			r.passwordRevision++
		}
		r.passwordFile, r.passwordFileErr = info, errText
		revision := r.passwordRevision
		r.mu.Unlock()
		return revision
	}
	return 0
}

func (r *PDFTextRunner) process(ctx context.Context, item store.DocumentSummary) error {
	s := r.Service
	p := s.profiles[r.profileName()]
	r.mu.Lock()
	revision := r.passwordRevision
	r.mu.Unlock()
	node, err := s.catalog.NodeByID(ctx, item.NodeID)
	if err == nil {
		if node.TrashedAt != nil {
			return nil
		}
		var version store.ContentVersion
		version, err = s.catalog.ContentVersionByID(ctx, item.ContentVersionID)
		if err == nil {
			if node.CurrentVersionID != version.ID {
				return nil
			}
			var prepared preparedRendition
			prepared, err = s.prepareRendition(ctx, node, version, p)
			if err == nil && prepared.capabilityReason == media.CapabilityReasonPDFPasswordRequired {
				err = ErrPDFPasswordRequired
			}
			if err == nil {
				_, _, err = s.enqueuePreparedRendition(ctx, node, version, p, s.renditionConsentRequest(p), "", false, &prepared)
			}
		}
	}
	if errors.Is(err, store.ErrRenditionJobStaleAuthority) {
		current, readErr := s.catalog.NodeByID(ctx, item.NodeID)
		if errors.Is(readErr, store.ErrNotFound) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		if current.TrashedAt != nil || current.CurrentVersionID != item.ContentVersionID || current.Revision != node.Revision {
			return nil
		}
	}
	if errors.Is(err, store.ErrRenditionJobStaleAuthority) || errors.Is(err, ErrSourceIneligible) || errors.Is(err, ErrPDFPasswordRequired) || errors.Is(err, ErrPlanChanged) || errors.Is(err, ErrRenditionFailed) || errors.Is(err, ErrRenditionOperatorRequired) || errors.Is(err, ErrConsentRequired) || errors.Is(err, store.ErrProcessingConsentRevoked) || errors.Is(err, store.ErrProcessingConsentExpired) || errors.Is(err, store.ErrNotFound) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if revision != r.passwordRevision {
			// The password file changed while this inspection ran, so the failure may be stale.
			return nil
		}
		if r.skips == nil {
			r.skips = make(map[string]bool)
		}
		if len(r.skips) < r.maxSkips() {
			r.skips[item.ContentVersionID] = true
		} else if !r.skipWarned {
			slog.Warn("PDF text skip limit reached; additional ineligible files will be inspected again", "limit", r.maxSkips())
			r.skipWarned = true
		}
		return nil
	}
	return err
}

// UnqueuedPending reports which eligible sources the runner has yet to queue.
func (r *PDFTextRunner) UnqueuedPending(ctx context.Context) (func(string, int64) bool, error) {
	active, err := r.Service.ProfileConsentActive(ctx, r.profileName())
	if err != nil || !active {
		return nil, err
	}
	maxBytes := r.Service.profiles[r.profileName()].portable.Rendition.MaxDocumentBytes
	return func(version string, size int64) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return size > 0 && size <= maxBytes && !r.skips[version]
	}, nil
}

// Pending includes current sources and jobs that have not published yet.
func (r *PDFTextRunner) Pending(ctx context.Context) (bool, error) {
	items, err := r.listTargets(ctx, "", 1, true)
	return len(items) > 0, err
}

func (r *PDFTextRunner) Backfill(ctx context.Context, logger *slog.Logger) error {
	lane := Backfill[store.DocumentSummary]{Name: r.profileName(), Page: 50, IdleDelay: time.Second, MaxIdleDelay: time.Second, Logger: logger, WriteRevision: func() uint64 { return r.Service.catalog.WriteRevision() + r.checkPasswordFile() }, List: r.targets, Key: func(v store.DocumentSummary) string { return v.ContentVersionID }, Process: r.process}
	lane.Wake = r.wake()
	return lane.Run(ctx)
}

func (r *PDFTextRunner) wake() <-chan struct{} {
	if r.profileName() == PDFTextProfileName {
		return r.Service.catalog.PDFAdded()
	}
	return r.Service.catalog.ScannedPDFAdded()
}
