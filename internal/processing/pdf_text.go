package processing

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"sync"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/mhtml"
	"go.kenn.io/docbank/document/pdftext"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

const PDFTextProfileName = "docbank-pdf-text"
const WebPageTextProfileName = "docbank-web-page-text"
const webPageMaxDocumentBytes = 100 << 20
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
	return PDFTextProfileName, builtinTextProfile("pdf-text", pdftext.AdapterContract, provider, PDFTextMaxDocumentBytes, 16<<20, 5_000, 1<<20), nil
}

// NewWebPageTextProfile constructs the daemon's local saved web page profile.
// A page is one unit, so a unit may be as long as the document.
func NewWebPageTextProfile() (string, ProfileConfig, error) {
	provider, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: webPageMaxDocumentBytes})
	if err != nil {
		return "", ProfileConfig{}, err
	}
	// Allow for JSON escaping in both evidence copies plus retained Markdown.
	return WebPageTextProfileName, builtinTextProfile("web-page-text", mhtml.AdapterContract, provider, webPageMaxDocumentBytes, 256<<20, 1, 16<<20), nil
}

func builtinTextProfile(name, adapter string, provider document.RenditionProvider, maxBytes, maxResponseBytes int64, maxUnits, maxUnitRunes int) ProfileConfig {
	id := func(part string, bound ...string) string {
		return processingstore.LengthPrefixedSHA256(append([]string{"docbank/" + name + "-" + part + "/v1"}, bound...)...)
	}
	sourceBinding := id("source")
	descriptor := provider.Descriptor()
	profile := document.ProcessingProfileV1{
		ContractVersion: document.ProcessingProfileContractV1,
		Rendition: &document.RenditionBindingV1{ //nolint:gosec // Contains a stable non-secret local binding identity.
			Name: "docbank-" + name, AdapterContract: adapter,
			Descriptor:               document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint},
			AuthorizationFingerprint: id("authorization", sourceBinding),
			CredentialBinding:        "credential:local-" + name,
			DeploymentFingerprint:    sourceBinding, DisclosureFingerprint: id("disclosure", sourceBinding),
			TrustBoundary: string(descriptor.TrustBoundary), MaxDocumentBytes: maxBytes,
			MaxResponseBytes: maxResponseBytes, MaxUnits: maxUnits,
			RequestedArtifacts:       []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
			UploadOptionsFingerprint: id("upload", sourceBinding),
		},
		EvidenceLexical: document.EvidenceLexicalPolicyV1{
			CompletenessFingerprint:     id("completeness"),
			LexicalSegmenterFingerprint: id("segmenter"),
			MaxDocumentChars:            16 << 20, MaxSegmentRunes: 1 << 20, MaxUnitRunes: maxUnitRunes,
			NormalizedEvidenceContract: document.NormalizedEvidenceContractV1,
			NormalizerFingerprint:      id("normalizer"),
			RenditionContract:          document.RenditionContractV1,
			SanitizerFingerprint:       id("sanitizer"),
			SourceEvidenceContract:     document.SourceEvidenceContractV1,
		},
		Retrieval: document.RetrievalPolicyV1{LexicalLimit: 100, VectorLimit: 100},
		RetentionDisclosure: document.RetentionDisclosurePolicyV1{
			AttachmentPolicyFingerprint: id("attachments"),
			ConsentFingerprint:          id("consent", sourceBinding),
			RetainSanitizedMarkdown:     true, RetainTypedArtifacts: true,
			TrustBoundary: string(descriptor.TrustBoundary),
		},
	}
	return ProfileConfig{Profile: profile, RenditionProvider: provider}
}

// BuiltinTextProfile reports a profile the daemon adds itself, which callers
// choosing among configured profiles skip.
func BuiltinTextProfile(name string) bool {
	return name == PDFTextProfileName || name == WebPageTextProfileName
}

// PDFPagesWithoutText reads omissions from one retained build.
func (service *Service) PDFPagesWithoutText(ctx context.Context, buildID string) ([]int, error) {
	return service.pdfOmittedPages(ctx, buildID, "no_text_layer")
}

func (service *Service) pdfOmittedPages(ctx context.Context, buildID, reason string) ([]int, error) {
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
			if omission.Reason == reason && omission.Locator != nil {
				pages = append(pages, int(omission.Locator.Start))
			}
		}
	}
	return pages, nil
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

// PDFTextRunner admits automatic PDF and saved page text through the shared rendition lifecycle.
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

// Initialize grants local consent only when no prior decision exists. A new
// version of the built-in profile keeps an earlier revocation or end date.
func (r *PDFTextRunner) Initialize(ctx context.Context) error {
	if !BuiltinTextProfile(r.profileName()) {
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
			earlier, err := r.Service.catalog.LastDisclosureDecision(ctx, request.Principal, request.Scope, request.DisclosureFingerprint)
			if err != nil || earlier.Decided && !earlier.Allowed {
				return err
			}
			return r.Service.gate.MutateContext(ctx, func() error {
				grants := r.Service.profileConsentGrants(p, nil)
				if earlier.Decided {
					// Recheck the source grant and its expiry in the transaction
					// that copies it to the upgraded profile.
					request.ProfileFingerprint = earlier.ActiveProfileFingerprint
					request.PriorAuthorization = earlier.ActiveGrant
					_, err := r.Service.catalog.GrantInheritedConsentSet(ctx, []processingstore.ProviderOperationAuthorizationRequest{request}, grants)
					return err
				}
				_, err := r.Service.catalog.GrantConsentSetIfUndecided(ctx, grants)
				return err
			})
		}
	}
	return nil
}

func (r *PDFTextRunner) targets(ctx context.Context, after string, limit int) ([]processingstore.DocumentSummary, error) {
	return r.listTargets(ctx, after, limit, false)
}

func (r *PDFTextRunner) listTargets(ctx context.Context, after string, limit int, includeWaiting bool) ([]processingstore.DocumentSummary, error) {
	active, err := r.Service.readerConsentActive(ctx, r.profileName())
	if err != nil || !active {
		return nil, err
	}
	r.checkPasswordFile()
	p := r.Service.profiles[r.profileName()]
	var out []processingstore.DocumentSummary
	list, pageSize := r.Service.catalog.PDFTextTargetsAfter, 1000
	if r.profileName() == WebPageTextProfileName {
		// Skipped Word files stay listed, so read them in one scan.
		list, pageSize = r.Service.catalog.WebPageTargetsAfter, math.MaxInt32
	}
	for len(out) < limit {
		items, err := list(ctx, p.record.Fingerprint, after, p.portable.Rendition.MaxDocumentBytes, pageSize, includeWaiting)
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

func (r *PDFTextRunner) process(ctx context.Context, item processingstore.DocumentSummary) error {
	s := r.Service
	p := s.profiles[r.profileName()]
	r.mu.Lock()
	revision := r.passwordRevision
	r.mu.Unlock()
	node, err := s.catalog.NodeByID(ctx, item.NodeID)
	if err == nil {
		if node.TrashedAt != nil || r.profileName() == WebPageTextProfileName && node.Name != item.Name {
			return nil
		}
		var version corestore.ContentVersion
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
				err = s.enqueueAutomaticText(ctx, node, version, p, &prepared)
			}
		}
	}
	if errors.Is(err, processingstore.ErrRenditionJobStaleAuthority) {
		current, readErr := s.catalog.NodeByID(ctx, item.NodeID)
		if errors.Is(readErr, corestore.ErrNotFound) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		if current.TrashedAt != nil || current.CurrentVersionID != item.ContentVersionID || current.Revision != node.Revision {
			return nil
		}
	}
	if errors.Is(err, processingstore.ErrRenditionJobStaleAuthority) || errors.Is(err, ErrSourceIneligible) || errors.Is(err, ErrPDFPasswordRequired) || errors.Is(err, ErrPlanChanged) || errors.Is(err, ErrRenditionFailed) || errors.Is(err, ErrRenditionOperatorRequired) || errors.Is(err, ErrConsentRequired) || errors.Is(err, processingstore.ErrProcessingConsentExpired) || errors.Is(err, corestore.ErrNotFound) {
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
			slog.Warn("Text skip limit reached; additional ineligible files will be inspected again", "profile", r.profileName(), "limit", r.maxSkips())
			r.skipWarned = true
		}
		return nil
	}
	return err
}

func (service *Service) enqueueAutomaticText(ctx context.Context, node corestore.Node, version corestore.ContentVersion, p configuredProfile, prepared *preparedRendition) error {
	// Bind the enqueue to the grant from before discovery was checked. A later
	// manual build can renew rendition consent without enabling discovery.
	request := service.renditionConsentRequest(p)
	grant, err := service.catalog.AuthorizeProviderOperation(ctx, request)
	if active, checkErr := service.consentRequestsActive(ctx, service.readerConsentRequests(p)); checkErr != nil || !active {
		return checkErr
	}
	if err != nil {
		return err
	}
	request.PriorAuthorization = &grant
	_, _, err = service.enqueuePreparedRendition(ctx, node, version, p, request, "", false, false, prepared)
	if errors.Is(err, processingstore.ErrProcessingConsentRevoked) {
		return nil
	}
	return err
}

// UnqueuedPending reports which eligible sources the runner has yet to queue.
func (r *PDFTextRunner) UnqueuedPending(ctx context.Context) (func(string, int64) bool, error) {
	active, err := r.Service.readerConsentActive(ctx, r.profileName())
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
	lane := Backfill[processingstore.DocumentSummary]{Name: r.profileName(), Page: 50, IdleDelay: time.Second, Logger: logger, WriteRevision: func() uint64 { return r.Service.catalog.WriteRevision() + r.checkPasswordFile() }, List: r.targets, Key: func(v processingstore.DocumentSummary) string { return v.ContentVersionID }, Process: r.process}
	if r.profileName() != WebPageTextProfileName {
		lane.MaxIdleDelay = time.Second
		lane.Wake = r.wake()
	}
	return lane.Run(ctx)
}

func (r *PDFTextRunner) wake() <-chan struct{} {
	if r.profileName() == PDFTextProfileName {
		return r.Service.catalog.PDFAdded()
	}
	return r.Service.catalog.ScannedPDFAdded()
}
