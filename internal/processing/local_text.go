package processing

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/kit/packstore"
)

// ErrBuiltInModelUnsupported means there's no built-in model server for this platform.
var ErrBuiltInModelUnsupported = errors.New("Docbank's built-in models don't run on Intel Macs.") //nolint:revive,staticcheck // Shown verbatim in the CLI and web app.

// ErrEmbeddingAccessRefused means the setup probe received HTTP 401 or 403.
var ErrEmbeddingAccessRefused = errors.New("the embedding server refused access")

type LocalTextStartupError struct{ Cause error }

func (e *LocalTextStartupError) Error() string { return e.Cause.Error() }
func (e *LocalTextStartupError) Unwrap() error { return e.Cause }

// ModelErrorCause removes wrappers such as file paths and download URLs.
func ModelErrorCause(root error) error {
	for next := errors.Unwrap(root); next != nil; next = errors.Unwrap(root) {
		root = next
	}
	return root
}

func (e *LocalTextStartupError) Summary() string {
	if errors.Is(e.Cause, ErrBuiltInModelUnsupported) {
		return ErrBuiltInModelUnsupported.Error()
	}
	return modelDownloadSummary(e.Cause)
}

func modelDownloadSummary(cause error) string {
	failure, _ := errors.AsType[*url.Error](cause)
	failure = cmp.Or(failure, &url.Error{Err: cause})
	root := ModelErrorCause(failure.Err)
	if target, err := url.Parse(failure.URL); err == nil && target.Scheme == "https" && target.Hostname() != "" {
		return fmt.Sprintf("The model download from %s failed (%s)", target.Hostname(), root)
	}
	if errno, ok := errors.AsType[syscall.Errno](cause); ok || strings.Contains(strings.ToLower(cause.Error()), syscall.ENOSPC.Error()) {
		root = cmp.Or(errno, syscall.ENOSPC)
	} else if !strings.HasPrefix(root.Error(), "HTTP ") {
		return "Docbank couldn't download or start the model."
	}
	return fmt.Sprintf("Docbank couldn't download or start the model (%s).", root)
}

// ErrConversionKeyRejected stops setup when the conversion provider refuses
// its API key, since every other file would fail the same way.
var ErrConversionKeyRejected = errors.New("the conversion provider rejected the API key; correct the key, run docbank daemon restart, then run setup again (in the web app, first reopen it with docbank web, or sign in again if you use an API key)")

const localTextSkipLimit = 262_144

type localTextSkipKey struct{ version, name string }
type localTextSkip struct{ seen bool }

type LocalTextRetainedError struct{ Reasons []string }

func (e *LocalTextRetainedError) Error() string { return strings.Join(e.Reasons, "; ") }

type LocalTextTarget struct {
	Server              string `json:"server"`
	EmbeddingAPIKeyFile string `json:"embedding_api_key_file,omitempty"`
	EmbeddingServer     string `json:"embedding_server"`
	EmbeddingModel      string `json:"embedding_model"`
	EmbeddingDimensions int    `json:"embedding_dimensions"`
}

type LocalTextRetained struct {
	Binding string
	Reason  string
}

// LocalTextSkipped is a file that setup finished without converting.
type LocalTextSkipped struct {
	Path                  string `json:"path"`
	Code                  string `json:"code"`
	FailureCharacters     int    `json:"failure_characters,omitzero" minimum:"0"`
	FailureCharacterLimit int    `json:"failure_character_limit,omitzero" minimum:"0"`
}

// raiseCharacterLimit covers the profile fingerprints startup rejects after max_transcript_chars changes.
const raiseCharacterLimit = "raise max_document_chars (audio and video must also fit max_transcript_chars), then run docbank daemon restart; if it prints fingerprints, copy them into the rendition profile it names and repeat until it starts"

func CharacterLimitMessage(characters, limit int) string {
	return fmt.Sprintf("the text is %d characters and this profile's character limit is %d; %s", characters, limit, raiseCharacterLimit)
}

// Reason explains why setup skipped a file and how to retry it.
func (s LocalTextSkipped) Reason() string {
	switch s.Code {
	case string(processingstore.RenditionJobRetryWait):
		return "Docbank hasn't finished processing this file and will keep trying"
	case "operator_required":
		return "Docbank couldn't finish converting this file; to try again, run `docbank processing build` on it with `--profile`, `--plan-fingerprint` from `docbank processing plan`, and `--consent`; the provider may process it twice; if it still isn't converted, check the daemon log and add a re-exported copy"
	case "provider_task_failed":
		return "the worker couldn't process this file; check the worker's backend key and make sure Docling is running; if you change the key, restart the worker with the same job storage directory; then run setup again"
	case "document_chars_exceeded":
		return CharacterLimitMessage(s.FailureCharacters, s.FailureCharacterLimit) + "; then run `docbank processing build` on this file with that profile, `--plan-fingerprint` from `docbank processing plan`, and `--consent`"
	}
	return strings.ReplaceAll(s.Code, "_", " ")
}

type LocalTextLane struct {
	Profile    string                      `json:"profile"`
	Binding    string                      `json:"binding"`
	InputKind  document.EmbeddingInputKind `json:"input_kind"`
	Provider   string                      `json:"provider"`
	Model      string                      `json:"model"`
	Endpoint   string                      `json:"endpoint"`
	Dimensions int                         `json:"dimensions"`
	Existing   bool                        `json:"existing"`
	Moves      bool                        `json:"moves"`
	Reason     string                      `json:"reason"`
}

type LocalTextLaneReport struct {
	Lanes  []LocalTextLane `json:"lanes"`
	Reason string          `json:"reason,omitempty"`
}

type LocalTextProfilePlan struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
}

type LocalTextPlan struct {
	Fingerprint        string    `json:"fingerprint"`
	VaultUID           string    `json:"vault_uid"`
	Profile            string    `json:"profile"`
	Server             string    `json:"server"`
	ProfileFingerprint string    `json:"profile_fingerprint"`
	Models             []string  `json:"models"`
	VectorEffect       string    `json:"vector_effect"`
	Managed            bool      `json:"managed"`
	Flow               []FlowHop `json:"flow"`
	RetainedClasses    []string  `json:"retained_classes"`
	Scope              string    `json:"scope"`

	Target   *LocalTextTarget       `json:"target,omitempty"`
	Profiles []LocalTextProfilePlan `json:"profiles,omitempty"`
	Retained []string               `json:"retained,omitempty"`
	// Skipped is filled by Apply and ApplyTarget, and is not part of the
	// reviewed plan.
	Skipped []LocalTextSkipped `json:"-"`
}

// LocalTextSetup builds a private service for the reviewed profile. Activation
// happens on daemon restart, so all consumers keep one effective identity.
type LocalTextSetup struct {
	Switch           func(bool) error
	Service          *Service
	Previous         *Service
	Candidate        func(mode, name string) (*Service, error)
	Selected         string
	Startup          func(context.Context, bool, string) error
	Save             func(string, string) error
	CheckLocal       func() error
	PhotoTextConsent func(context.Context) (bool, *time.Time, error)
	ActivityBegin    func()
	ActivityEnd      func()
	OnCovered        func(string) error
	mu               sync.Mutex
	// mu also guards the skip cache during the daemon's final idle check.
	skips            map[localTextSkipKey]*localTextSkip
	pageSize         int
	logger           *slog.Logger
	strict           bool
	retryUnavailable bool
	// failures holds, by content version, the files an explicit setup could
	// not convert. mu guards it.
	failures map[string]LocalTextSkipped

	CandidateTarget    func(LocalTextTarget, string) (*Service, []LocalTextRetained, error)
	SaveTarget         func([]string, LocalTextTarget) error
	RestartPending     func() bool
	rendered           bool
	lane               string
	coveredByLocalText bool
	// watches holds, by name, the configured watches that can route to Selected.
	watches map[string]config.WatchConfig
	// skippedStartup holds InitializeInherited's managed argument while the
	// helper still waits for consent.
	skippedStartup     *bool
	savedStartupFailed atomic.Bool
}

func (setup *LocalTextSetup) review(ctx context.Context, mode string) (LocalTextPlan, *Service, error) {
	if setup.CheckLocal != nil {
		if err := setup.CheckLocal(); err != nil {
			return LocalTextPlan{}, nil, err
		}
	}
	name, effect := "", "local-text (separate; adds missing content)"
	var service *Service
	names := slices.Sorted(maps.Keys(setup.Service.profiles))
	if setup.Selected != "" && setup.Selected != config.LocalTextProfile {
		names = append([]string{setup.Selected}, slices.DeleteFunc(names, func(name string) bool { return name == setup.Selected })...)
	}
	for _, candidate := range names {
		if candidate == config.LocalTextProfile {
			continue
		}
		indexed, err := setup.indexedText(ctx, candidate)
		if err != nil {
			return LocalTextPlan{}, nil, err
		}
		if !indexed && candidate != setup.Selected {
			continue
		}
		trial, err := setup.Candidate(mode, candidate)
		if errors.Is(err, ErrProfileNotConfigured) {
			if indexed && setup.Selected != config.LocalTextProfile {
				effect = "Adds separate index"
			}
			continue
		}
		if err != nil {
			return LocalTextPlan{}, nil, err
		}
		name, effect, service = candidate, "Keep existing index", trial
		if setup.Selected == config.LocalTextProfile {
			effect += "; replaces local-text for new imports"
		}
		break
	}
	if service == nil {
		name = config.LocalTextProfile
		var err error
		service, err = setup.Candidate(mode, name)
		if err != nil {
			return LocalTextPlan{}, nil, err
		}
	}
	keep := false
	defer func() {
		if !keep {
			service.Stop()
		}
	}()
	profile, ok := service.profiles[name]
	if !ok {
		return LocalTextPlan{}, nil, ErrProfileNotConfigured
	}
	operation, err := service.planForSource(ctx, Selector{Profile: name}, corestore.Node{}, corestore.ContentVersion{}, profile)
	if err != nil {
		return LocalTextPlan{}, nil, err
	}
	plan := LocalTextPlan{VaultUID: service.catalog.VaultID(), Profile: name, Server: mode, ProfileFingerprint: profile.record.Fingerprint,
		Managed: true, Flow: operation.Flow, RetainedClasses: operation.RetainedClasses, Scope: "this vault and new imports",
		VectorEffect: effect}
	for _, binding := range profile.portable.Embeddings {
		plan.Models = append(plan.Models, binding.Model)
	}
	encoded, err := json.Marshal(plan, json.Deterministic(true))
	if err != nil {
		return LocalTextPlan{}, nil, err
	}
	plan.Fingerprint = fmt.Sprintf("%x", sha256.Sum256(encoded))
	keep = true
	return plan, service, nil
}

func (setup *LocalTextSetup) startTextModels(ctx context.Context, managed bool, profile configuredProfile) error {
	seen := make(map[string]bool)
	for _, binding := range profile.portable.Embeddings {
		if (binding.InputKind == document.EmbeddingInputRenditionChunk || setup.Selected == config.LocalPhotosProfile && binding.InputKind == document.EmbeddingInputImage) && !seen[binding.Model] {
			seen[binding.Model] = true
			if err := setup.Startup(ctx, managed, binding.Model); err != nil {
				return err
			}
		}
	}
	return nil
}

func (setup *LocalTextSetup) indexedText(ctx context.Context, name string) (bool, error) {
	active := setup.Service.profiles[name]
	for _, binding := range active.portable.Embeddings {
		if binding.InputKind != document.EmbeddingInputRenditionChunk {
			continue
		}
		exists, err := setup.Service.catalog.HasEmbeddingHeads(ctx, active.record.Fingerprint, binding.Name)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	return false, nil
}

const consentNotActive = "profile consent is not active"

type targetCandidate struct {
	name     string
	service  *Service
	retained []LocalTextRetained
	reason   string
	inactive bool
}

// targetCandidates makes the same candidates for setup and its lane report.
// The caller stops every returned service, including on error.
func (setup *LocalTextSetup) targetCandidates(ctx context.Context, target LocalTextTarget) ([]targetCandidate, error) {
	var candidates []targetCandidate
	if setup.RestartPending != nil && setup.RestartPending() {
		return candidates, ErrRestartPending
	}
	if target.EmbeddingServer == "" || target.EmbeddingModel == "" || target.EmbeddingDimensions <= 0 || setup.CandidateTarget == nil {
		return candidates, ErrProfileNotConfigured
	}
	for _, name := range slices.Sorted(maps.Keys(setup.Service.profiles)) {
		active, err := setup.Service.ProfileConsentActive(ctx, name)
		if err != nil {
			return candidates, err
		}
		if !active {
			candidate := targetCandidate{name: name, inactive: true}
			if len(setup.Service.profiles[name].portable.Embeddings) > 0 {
				candidate.retained = []LocalTextRetained{{Reason: consentNotActive}}
			}
			candidates = append(candidates, candidate)
			continue
		}
		service, retained, err := setup.CandidateTarget(target, name)
		candidate := targetCandidate{name: name, service: service, retained: retained}
		if errors.Is(err, ErrProfileNotConfigured) {
			candidate.reason = err.Error()
		} else if err != nil {
			return append(candidates, candidate), err
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// candidateRefusal explains why no profile can move. The built-in face profile is
// in every vault and never moves, so it doesn't count as something to keep.
func (setup *LocalTextSetup) candidateRefusal(candidates []targetCandidate) error {
	var reasons []string
	for _, candidate := range candidates {
		if candidate.service != nil {
			return nil
		}
		if setup.Service.profiles[candidate.name].hasFaces() {
			continue
		}
		for _, note := range candidate.retained {
			reasons = append(reasons, candidate.name+": "+note.Reason)
		}
	}
	if len(reasons) > 0 {
		return &LocalTextRetainedError{Reasons: reasons}
	}
	return ErrNothingToMove
}

// reviewTarget prepares each affected recipe before approving or saving the choice.
// Callers stop the returned services on every path.
func (setup *LocalTextSetup) reviewTarget(ctx context.Context, target LocalTextTarget) (LocalTextPlan, map[string]*Service, error) {
	services := make(map[string]*Service)
	plan := LocalTextPlan{VaultUID: setup.Service.catalog.VaultID(), Server: target.Server, Target: &target,
		Scope: "this vault and new imports", VectorEffect: "rebuild affected indexes"}
	candidates, err := setup.targetCandidates(ctx, target)
	for _, candidate := range candidates {
		for _, note := range candidate.retained {
			plan.Retained = append(plan.Retained, candidate.name+": "+note.Reason)
		}
		if candidate.service != nil {
			services[candidate.name] = candidate.service
		}
	}
	if err != nil {
		return plan, services, err
	}
	if err := setup.candidateRefusal(candidates); err != nil {
		return plan, services, err
	}
	for _, candidate := range candidates {
		name, service := candidate.name, candidate.service
		if service == nil {
			continue
		}
		profile, ok := service.profiles[name]
		if !ok {
			return plan, services, ErrProfileNotConfigured
		}
		operation, err := service.planForSource(ctx, Selector{Profile: name}, corestore.Node{}, corestore.ContentVersion{}, profile)
		if err != nil {
			return plan, services, err
		}
		reviewed := LocalTextProfilePlan{Name: name, Fingerprint: profile.record.Fingerprint}
		count, err := (&LocalTextSetup{Service: service, Selected: name}).pendingTargetCount(ctx)
		if err != nil {
			return plan, services, err
		}
		if len(plan.Profiles) == 0 {
			documents := "documents"
			if count == 1 {
				documents = "document"
			}
			plan.VectorEffect = fmt.Sprintf("rebuild %s (%d %s)", name, count, documents)
		} else {
			plan.VectorEffect += fmt.Sprintf(", %s (%d)", name, count)
		}
		plan.Flow = append(plan.Flow, operation.Flow...)
		plan.RetainedClasses = append(plan.RetainedClasses, operation.RetainedClasses...)
		plan.Profiles = append(plan.Profiles, reviewed)
	}
	plan.VectorEffect += " before setup finishes"
	plan.RetainedClasses = slices.Compact(slices.Sorted(slices.Values(plan.RetainedClasses)))
	encoded, err := json.Marshal(plan, json.Deterministic(true))
	if err != nil {
		return plan, services, err
	}
	plan.Fingerprint = fmt.Sprintf("%x", sha256.Sum256(encoded))
	return plan, services, nil
}

// ReportLanes reports the current bindings and the decisions a setup would make.
func (setup *LocalTextSetup) ReportLanes(ctx context.Context, target LocalTextTarget) (LocalTextLaneReport, error) {
	candidates, refusal := make(map[string]targetCandidate), ""
	if target != (LocalTextTarget{Server: target.Server}) {
		list, err := setup.targetCandidates(ctx, target)
		for _, candidate := range list {
			candidates[candidate.name] = candidate
			if candidate.service != nil {
				candidate.service.Stop()
			}
		}
		if errors.Is(err, ErrRestartPending) {
			refusal = err.Error()
		} else if err != nil {
			return LocalTextLaneReport{}, err
		} else if err := setup.candidateRefusal(list); err != nil {
			refusal = err.Error()
		}
	} else {
		plan, service, err := setup.review(ctx, target.Server)
		if errors.Is(err, ErrRemoteEmbeddingSelected) {
			refusal = err.Error()
		} else if err != nil {
			return LocalTextLaneReport{}, err
		} else {
			service.Stop()
			candidates[plan.Profile] = targetCandidate{name: plan.Profile, service: service}
		}
	}
	return LocalTextLaneReport{Lanes: setup.reportLaneRows(ctx, candidates, refusal), Reason: refusal}, nil
}

// reportLaneRows lists current lanes and bindings setup would add.
func (setup *LocalTextSetup) reportLaneRows(ctx context.Context, candidates map[string]targetCandidate, refusal string) []LocalTextLane {
	rows := make([]LocalTextLane, 0)
	names := slices.AppendSeq(slices.Collect(maps.Keys(setup.Service.profiles)), maps.Keys(candidates))
	for _, name := range slices.Compact(slices.Sorted(slices.Values(names))) {
		candidate := candidates[name]
		var nextBindings []document.EmbeddingBindingV1
		if candidate.service != nil {
			nextBindings = candidate.service.profiles[name].portable.Embeddings
		}
		profile, exists := setup.Service.profiles[name]
		if !exists {
			profile = candidate.service.profiles[name]
		}
		bindings := slices.Clone(profile.portable.Embeddings)
		for _, next := range nextBindings {
			if !slices.ContainsFunc(bindings, func(current document.EmbeddingBindingV1) bool { return current.Name == next.Name }) {
				bindings = append(bindings, next)
			}
		}
		slices.SortFunc(bindings, func(a, b document.EmbeddingBindingV1) int { return strings.Compare(a.Name, b.Name) })
		for _, binding := range bindings {
			added := !exists || !slices.ContainsFunc(profile.portable.Embeddings, func(current document.EmbeddingBindingV1) bool { return current.Name == binding.Name })
			endpointProfile := profile
			if added && exists {
				endpointProfile = candidate.service.profiles[name]
			}
			row := LocalTextLane{Profile: name, Binding: binding.Name, InputKind: binding.InputKind, Provider: binding.Descriptor.ID, Model: binding.Model, Endpoint: laneEndpoint(ctx, endpointProfile, binding.Name), Dimensions: binding.Dimensions, Existing: !added, Moves: added}
			fallback, noteBindings := laneMove(&row, binding, nextBindings, profile.portable.Embeddings)
			row.Reason = laneReason(row.Moves, fallback, noteBindings, candidate, refusal)
			rows = append(rows, row)
		}
	}
	return rows
}

func laneMove(row *LocalTextLane, binding document.EmbeddingBindingV1, nextBindings, currentBindings []document.EmbeddingBindingV1) (bool, []string) {
	fallback, noteBindings := false, []string{binding.Name}
	for _, next := range nextBindings {
		if next.Name == binding.Name {
			row.Moves = row.Moves || next.Descriptor.Fingerprint != binding.Descriptor.Fingerprint || next.AuthorizationFingerprint != binding.AuthorizationFingerprint
			if next.MediaFallbackBinding != "" {
				fallback, noteBindings = true, append(noteBindings, next.MediaFallbackBinding)
			}
		}
		if next.MediaFallbackBinding == binding.Name && !slices.ContainsFunc(currentBindings, func(current document.EmbeddingBindingV1) bool { return current.Name == next.Name }) {
			fallback, row.Moves = true, true
		}
	}
	return fallback, noteBindings
}

func laneReason(moves, fallback bool, noteBindings []string, candidate targetCandidate, refusal string) string {
	var notes []string
	for _, note := range candidate.retained {
		if slices.Contains(noteBindings, note.Binding) {
			notes = append(notes, note.Reason)
		}
	}
	switch {
	case candidate.inactive:
		return consentNotActive
	case len(notes) > 0 && (!moves || fallback):
		return strings.Join(notes, "; ")
	case !moves:
		return cmp.Or(candidate.reason, refusal, "This lane keeps its current provider binding.")
	}
	return ""
}

func laneEndpoint(ctx context.Context, profile configuredProfile, binding string) string {
	if provider, ok := profile.embedders[binding].(interface {
		EmbeddingEndpoint(ctx context.Context) string
	}); ok {
		if endpoint := provider.EmbeddingEndpoint(ctx); endpoint != "" {
			return endpoint
		}
	}
	return profile.embedDisclosures[binding].Endpoint
}

// PlanTarget previews an embedding server switch, or local text without one.
func (setup *LocalTextSetup) PlanTarget(ctx context.Context, target LocalTextTarget) (LocalTextPlan, error) {
	if target == (LocalTextTarget{Server: target.Server}) {
		return setup.Plan(ctx, target.Server)
	}
	plan, services, err := setup.reviewTarget(ctx, target)
	for _, service := range services {
		service.Stop()
	}
	return plan, err
}

func (setup *LocalTextSetup) ApplyTarget(ctx context.Context, target LocalTextTarget, fingerprint string) (LocalTextPlan, error) {
	if target == (LocalTextTarget{Server: target.Server}) {
		return setup.Apply(ctx, target.Server, fingerprint)
	}
	setup.mu.Lock()
	defer setup.mu.Unlock()
	plan, services, err := setup.reviewTarget(ctx, target)
	defer func() {
		for _, service := range services {
			service.Stop()
		}
	}()
	if err != nil {
		return LocalTextPlan{}, err
	}
	if fingerprint == "" || plan.Fingerprint != fingerprint {
		return LocalTextPlan{}, ErrPlanChanged
	}
	err = ErrEmbeddingRuntimeUnavailable
	checked := services[plan.Profiles[0].Name].profiles[plan.Profiles[0].Name]
	for _, binding := range checked.portable.Embeddings {
		desc := checked.embedders[binding.Name].Descriptor()
		if desc.ID != openaicompat.ProviderID || desc.Model != target.EmbeddingModel || binding.AuthorizationFingerprint != processingstore.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions)) {
			continue
		}
		auth := document.EmbeddingAuthorization{ProviderID: desc.ID, DescriptorFingerprint: desc.Fingerprint, PolicyFingerprint: desc.PolicyFingerprint, MaxBatchItems: 1, MaxInputBytes: binding.MaxInputBytes, MaxResponseBytes: binding.MaxResponseBytes}
		_, err = checked.embedders[binding.Name].Embed(ctx, []document.EmbeddingInput{{Key: "setup", Role: document.EmbeddingRoleQuery, Kind: document.EmbeddingInputQueryText, Text: "setup"}}, auth)
		break
	}
	if err != nil {
		if response, ok := errors.AsType[*openaicompat.ProviderError](err); ok && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
			return LocalTextPlan{}, ErrEmbeddingAccessRefused
		}
		return LocalTextPlan{}, fmt.Errorf("%w: %w", ErrEmbeddingRuntimeUnavailable, err)
	}
	for _, profile := range plan.Profiles {
		service := services[profile.Name]
		if err := service.grantProfileConsent(ctx, service.profiles[profile.Name], nil); err != nil {
			return LocalTextPlan{}, err
		}
	}
	names := make([]string, 0, len(plan.Profiles))
	failures := make(map[string]LocalTextSkipped)
	for _, profile := range plan.Profiles {
		failed, err := setup.rebuildTarget(ctx, services[profile.Name], profile.Name)
		if err != nil {
			return LocalTextPlan{}, fmt.Errorf("%w: activate embedding server selection: %w", ErrConsentSaved, err)
		}
		maps.Copy(failures, failed)
		names = append(names, profile.Name)
	}
	if err := setup.Service.gate.MutateContext(ctx, func() error { return setup.SaveTarget(names, target) }); err != nil {
		return LocalTextPlan{}, fmt.Errorf("%w: save embedding server selection: %w", ErrConsentSaved, err)
	}
	plan.Skipped = sortedSkipped(failures)
	return plan, nil
}

func sortedSkipped(failures map[string]LocalTextSkipped) []LocalTextSkipped {
	return slices.SortedFunc(maps.Values(failures), func(a, b LocalTextSkipped) int { return cmp.Compare(a.Path, b.Path) })
}

func (setup *LocalTextSetup) rebuildTarget(ctx context.Context, service *Service, name string) (map[string]LocalTextSkipped, error) {
	fill := &LocalTextSetup{Service: service, Selected: name, logger: setup.logger, strict: true, retryUnavailable: true}
	err := errors.Join(fill.drain(ctx), service.rebuildVectorSpaces(ctx, slices.Collect(maps.Values(service.profiles[name].vectorSpaces))))
	return fill.failures, err
}

func (setup *LocalTextSetup) Plan(ctx context.Context, mode string) (LocalTextPlan, error) {
	plan, service, err := setup.review(ctx, mode)
	if err != nil {
		return plan, err
	}
	defer service.Stop()
	if plan.Profile != config.LocalTextProfile {
		count, err := (&LocalTextSetup{Service: service, Selected: plan.Profile}).pendingTargetCount(ctx)
		if err != nil {
			return plan, err
		}
		plan.VectorEffect += fmt.Sprintf("; processes %d documents before setup returns; embeds only new content", count)
	}
	return plan, nil
}

func (setup *LocalTextSetup) pendingTargetCount(ctx context.Context) (int, error) {
	count, after := 0, ""
	for {
		items, err := setup.pendingTargets(ctx, after, 1000, false)
		if err != nil {
			return 0, err
		}
		count += len(items)
		if len(items) < 1000 {
			return count, nil
		}
		after = items[len(items)-1].ContentVersionID
	}
}

func (setup *LocalTextSetup) SetEnabled(enabled bool) error {
	setup.mu.Lock()
	defer setup.mu.Unlock()
	return setup.Switch(enabled)
}

func (setup *LocalTextSetup) Apply(ctx context.Context, mode, fingerprint string) (LocalTextPlan, error) {
	setup.mu.Lock()
	defer setup.mu.Unlock()
	plan, service, err := setup.review(ctx, mode)
	if err != nil {
		return LocalTextPlan{}, err
	}
	defer service.Stop()
	if fingerprint == "" || plan.Fingerprint != fingerprint {
		return LocalTextPlan{}, ErrPlanChanged
	}
	if err := setup.startTextModels(ctx, plan.Managed, service.profiles[plan.Profile]); err != nil {
		slog.WarnContext(ctx, "local text model did not start", "error", err)
		return LocalTextPlan{}, &LocalTextStartupError{Cause: err}
	}
	if err := service.grantProfileConsent(ctx, service.profiles[plan.Profile], nil); err != nil {
		return LocalTextPlan{}, err
	}
	failures, err := setup.activate(ctx, service, plan)
	if err != nil {
		return LocalTextPlan{}, err
	}
	plan.Skipped = sortedSkipped(failures)
	return plan, nil
}

func (setup *LocalTextSetup) activate(
	ctx context.Context, service *Service, plan LocalTextPlan,
) (failures map[string]LocalTextSkipped, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: activate local text selection: %w", ErrConsentSaved, err)
		}
	}()
	if plan.Profile != config.LocalTextProfile {
		fill := &LocalTextSetup{Service: service, Selected: plan.Profile, logger: setup.logger, retryUnavailable: true}
		err = errors.Join(fill.drain(ctx), service.rebuildVectorSpaces(ctx, slices.Collect(maps.Values(service.profiles[plan.Profile].vectorSpaces))))
		if err != nil {
			return nil, err
		}
		failures = fill.failures
	}
	return failures, setup.Service.gate.MutateContext(ctx, func() error { return setup.Save(plan.Profile, plan.Server) })
}

// drain converts each target for an explicit setup, and sends nothing more
// once the provider rejects the API key.
func (setup *LocalTextSetup) drain(ctx context.Context) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var rejected error
	process := func(ctx context.Context, item processingstore.DocumentSummary) error {
		err := setup.process(ctx, item)
		if errors.Is(err, ErrConversionKeyRejected) {
			rejected = err
			stop()
		}
		return err
	}
	pass := Backfill[processingstore.DocumentSummary]{Name: "local-text-move", Page: 50, IdleDelay: time.Second, DrainOnce: true,
		List: setup.targets, Key: func(item processingstore.DocumentSummary) string { return item.ContentVersionID }, Process: process}
	err := pass.Run(ctx)
	if rejected != nil {
		return rejected
	}
	return err
}

func (setup *LocalTextSetup) targets(ctx context.Context, after string, limit int) ([]processingstore.DocumentSummary, error) {
	setup.mu.Lock()
	defer setup.mu.Unlock()
	return setup.listTargets(ctx, after, limit, true)
}

func (setup *LocalTextSetup) listTargets(ctx context.Context, after string, limit int, sweep bool) ([]processingstore.DocumentSummary, error) {
	if setup.rendered {
		if setup.coveredByLocalText {
			active, err := setup.Service.ProfileConsentActive(ctx, setup.Selected)
			if err != nil || active {
				return nil, err
			}
		}
		if _, err := setup.Service.authorizeWatchEmbeddings(ctx, setup.Service.profiles[setup.Selected]); err != nil {
			_, err = processingConsentState(err)
			return nil, err
		}
	} else {
		eligible, err := setup.Service.ProfileConsentActive(ctx, setup.Selected)
		if err != nil || !eligible {
			return nil, err
		}
	}
	return setup.pendingTargets(ctx, after, limit, sweep)
}

// inheritedConsent checks whether every operation is active or every operation
// is undecided and the vault has no revocation fence.
func (setup *LocalTextSetup) inheritedConsent(ctx context.Context) (bool, bool, error) {
	service := setup.Service
	if setup.PhotoTextConsent != nil {
		consented, _, err := setup.PhotoTextConsent(ctx)
		if err != nil || !consented {
			return false, false, err
		}
		active, err := service.ProfileConsentActive(ctx, setup.Selected)
		return true, !active, err
	}
	profile, ok := service.profiles[setup.Selected]
	if !ok {
		return false, false, ErrProfileNotConfigured
	}
	required, active := 0, 0
	for _, request := range service.profileConsentRequests(profile) {
		_, err := service.catalog.AuthorizeProviderOperation(ctx, request)
		state, err := processingConsentState(err)
		if err != nil {
			return false, false, err
		}
		switch state {
		case "required":
			required++
		case "active":
			active++
		default:
			return false, false, nil
		}
	}
	if active != 0 {
		return required == 0, false, nil
	}
	if setup.Previous != nil {
		previous := setup.Previous
		profile, ok := previous.profiles[setup.Selected]
		if !ok {
			return false, false, ErrProfileNotConfigured
		}
		oldActive, oldRequired := 0, 0
		for _, request := range previous.profileConsentRequests(profile) {
			_, err := previous.catalog.AuthorizeProviderOperation(ctx, request)
			state, err := processingConsentState(err)
			if err != nil {
				return false, false, err
			}
			switch state {
			case "active":
				oldActive++
			case "required":
				oldRequired++
			default:
				return false, false, nil
			}
		}
		if oldActive != 0 {
			return oldRequired == 0, oldRequired == 0, nil
		}
	}
	revoked, err := service.catalog.HasConsentRevocation(ctx, service.principal, service.scope)
	return !revoked && err == nil, required != 0, err
}

// InheritedConsentEligible reports whether the setup holds consent or can still carry it over.
func (setup *LocalTextSetup) InheritedConsentEligible(ctx context.Context) (bool, error) {
	eligible, _, err := setup.inheritedConsent(ctx)
	return eligible, err
}

// startupEligible records a helper start skipped for lack of consent.
func (setup *LocalTextSetup) startupEligible(ctx context.Context, managed bool) (bool, error) {
	eligible, _, err := setup.inheritedConsent(ctx)
	if err == nil && !eligible {
		setup.skippedStartup = &managed
	}
	return eligible, err
}

// SavedStartupFailed stays true until the saved recipe's helper starts successfully
// or its consent is withdrawn.
func (setup *LocalTextSetup) SavedStartupFailed() bool {
	return setup.savedStartupFailed.Load()
}

// StartWhenConsented starts the saved recipe's helper independently of text extraction.
func (setup *LocalTextSetup) StartWhenConsented(ctx context.Context) error {
	for {
		active, err := setup.Service.ProfileConsentActive(ctx, setup.Selected)
		if err == nil && active {
			jobs.ReportBusy(ctx, true)
			err = setup.inheritedStartup(ctx, true)
			setup.savedStartupFailed.Store(err != nil)
			if err == nil {
				jobs.ReportError(ctx, nil)
				return nil
			}
			jobs.ReportErrorSummary(ctx, err, (&LocalTextStartupError{Cause: err}).Summary())
		} else {
			setup.reportStartupSkipped(ctx, err)
		}
		jobs.ReportBusy(ctx, false)
		jobs.ReportRetryPending(ctx, err != nil)
		if err := jobs.Idle(ctx, time.Minute, false); err != nil {
			return err
		}
	}
}

// A failed consent check keeps the last startup result.
func (setup *LocalTextSetup) reportStartupSkipped(ctx context.Context, err error) {
	if err == nil {
		setup.savedStartupFailed.Store(false)
	}
	jobs.ReportError(ctx, err)
}

// Recheck consent before each retry of a skipped model start.
func (setup *LocalTextSetup) startedTargets(ctx context.Context, after string, limit int) ([]processingstore.DocumentSummary, error) {
	for setup.skippedStartup != nil {
		active, err := setup.Service.ProfileConsentActive(ctx, setup.Selected)
		if err != nil {
			return nil, err
		}
		if !active {
			jobs.ReportError(ctx, nil)
			break
		}
		err = setup.inheritedStartup(ctx, *setup.skippedStartup)
		if err == nil {
			jobs.ReportError(ctx, nil)
			setup.skippedStartup = nil
			break
		}
		jobs.ReportErrorSummary(ctx, err, (&LocalTextStartupError{Cause: err}).Summary())
		jobs.ReportRetryPending(ctx, true)
		if err := jobs.Idle(ctx, time.Minute, false); err != nil {
			return nil, err
		}
	}
	return setup.targets(ctx, after, limit)
}

// InitializeInherited installs the shared runtime, when managed, before granting undecided consent.
func (setup *LocalTextSetup) InitializeInherited(ctx context.Context, managed bool) (bool, error) {
	eligible, err := setup.startupEligible(ctx, managed)
	if err != nil || !eligible {
		return false, err
	}
	if err := setup.inheritedStartup(ctx, managed); err != nil {
		return false, err
	}
	active := false
	err = setup.Service.gate.MutateContext(ctx, func() error {
		eligible, undecided, err := setup.inheritedConsent(ctx)
		if err != nil || !eligible {
			return err
		}
		if undecided {
			grants := setup.Service.profileConsentGrants(setup.Service.profiles[setup.Selected], nil)
			if setup.PhotoTextConsent != nil {
				// Keep withdrawal from landing between the final text grant
				// lookup and the photo grant. Model startup has already finished.
				catalog := setup.Service.catalog
				if err := catalog.ProviderEgressMu.RLock(ctx); err != nil {
					return err
				}
				defer catalog.ProviderEgressMu.RUnlock()
				var consented bool
				var expiresAt *time.Time
				consented, expiresAt, err = setup.PhotoTextConsent(ctx)
				if err != nil || !consented {
					return err
				}
				_, err = catalog.GrantConsentSet(ctx, setup.Service.profileConsentGrants(setup.Service.profiles[setup.Selected], expiresAt))
				active = err == nil
			} else if setup.Previous != nil {
				old := setup.Previous
				active, err = setup.Service.catalog.GrantInheritedConsentSet(ctx, old.profileConsentRequests(old.profiles[setup.Selected]), grants)
			} else {
				active, err = setup.Service.catalog.GrantConsentSetIfUndecided(ctx, grants)
			}
			return err
		}
		active = true
		return nil
	})
	return active, err
}

func (setup *LocalTextSetup) inheritedStartup(ctx context.Context, managed bool) error {
	if setup.ActivityBegin != nil {
		setup.ActivityBegin()
	}
	if setup.ActivityEnd != nil {
		defer setup.ActivityEnd()
	}
	return setup.startTextModels(ctx, managed, setup.Service.profiles[setup.Selected])
}

// ConsentRevoked reports whether a revocation fence exists for this service.
func (s *Service) ConsentRevoked(ctx context.Context) (bool, error) {
	return s.catalog.HasConsentRevocation(ctx, s.principal, s.scope)
}

// ProfileConsentActive reports whether every operation in a profile has current consent.
func (s *Service) ProfileConsentActive(ctx context.Context, name string) (bool, error) {
	profile, ok := s.profiles[name]
	if !ok {
		return false, nil
	}
	return s.consentRequestsActive(ctx, s.profileConsentRequests(profile))
}

func (s *Service) consentRequestsActive(ctx context.Context, requests []processingstore.ProviderOperationAuthorizationRequest) (bool, error) {
	for _, request := range requests {
		_, err := s.catalog.AuthorizeProviderOperation(ctx, request)
		state, err := processingConsentState(err)
		if err != nil {
			return false, err
		}
		if state != "active" {
			return false, nil
		}
	}
	return true, nil
}

// ProfileQueryConsentActive reports consent for the selected text-query binding.
func (s *Service) ProfileQueryConsentActive(ctx context.Context, name, bindingName string) (bool, error) {
	profile, ok := s.profiles[name]
	if !ok {
		return false, nil
	}
	binding, err := selectDocumentSearchBinding(profile.portable, bindingName, retrieval.ModeSemantic)
	if err != nil {
		return false, err
	}
	provider := profile.embedders[binding.Name]
	if provider == nil || !provider.Descriptor().SupportsTextQuery {
		return false, nil
	}
	request := embeddingConsentRequest(profile, binding, s.principal, s.scope, false)
	request.InputClasses = []string{"query_text"}
	request.RetainedArtifactClasses = nil
	if _, err = s.catalog.AuthorizeProviderOperation(ctx, request); err == nil {
		return true, nil
	}
	_, err = processingConsentState(err)
	return false, err
}

func (setup *LocalTextSetup) targetPageSize() int {
	if setup.pageSize > 0 {
		return setup.pageSize
	}
	return 1000
}

func (setup *LocalTextSetup) pendingTargets(ctx context.Context, after string, limit int, sweep bool) ([]processingstore.DocumentSummary, error) {
	profile := setup.Service.profiles[setup.Selected]
	bindings := 0
	for _, binding := range profile.portable.Embeddings {
		if binding.InputKind != document.EmbeddingInputImage && (!setup.rendered || binding.InputKind == document.EmbeddingInputRenditionChunk) {
			bindings++
		}
	}
	if !setup.rendered {
		// Each pair routes a source to exactly one binding.
		bindings -= len(profile.mediaFallbackBindings)
	}
	if bindings == 0 || setup.Service.meaningOff && profile.portable.Rendition == nil {
		return nil, nil
	}
	var result []processingstore.DocumentSummary
	for len(result) < limit {
		items, next, done, err := setup.missingPage(ctx, profile.record.Fingerprint, after, bindings)
		if err != nil {
			return nil, err
		}
		keys := make([]processingstore.EmbeddingHeadKey, 0, len(items)*len(profile.portable.Embeddings))
		for _, item := range items {
			for _, binding := range profile.portable.Embeddings {
				if setup.rendered && binding.InputKind != document.EmbeddingInputRenditionChunk {
					continue
				}
				keys = append(keys, processingstore.EmbeddingHeadKey{ContentVersionID: item.ContentVersionID, BindingID: binding.Name, InputKind: binding.InputKind})
			}
		}
		suppressed, err := setup.Service.catalog.EmbeddingPurgeSuppressedVersions(ctx, profile.record.Fingerprint, keys)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if suppressed[item.ContentVersionID] {
				continue
			}
			key := localTextSkipKey{item.ContentVersionID, item.Name}
			if skip, ok := setup.skips[key]; ok {
				if sweep {
					skip.seen = true
				}
				continue
			}
			result = append(result, item)
			if len(result) == limit {
				return result, nil
			}
		}
		if done {
			if len(result) == 0 && sweep {
				for key, skip := range setup.skips {
					if !skip.seen {
						delete(setup.skips, key)
					} else {
						skip.seen = false
					}
				}
			}
			return result, nil
		}
		after = next
	}
	return result, nil
}

// missingPage reads one catalog page and returns the cursor after it. The
// watch lane keeps only versions whose recorded watch source routes to the
// selected profile, resolved as import admission resolves it.
func (setup *LocalTextSetup) missingPage(ctx context.Context, fingerprint, after string, bindings int) (items []processingstore.DocumentSummary, next string, done bool, err error) {
	pageSize := setup.targetPageSize()
	if !setup.rendered {
		items, err = setup.Service.catalog.MissingProcessingTargetsAfter(ctx, fingerprint, after, bindings, pageSize)
		if err != nil || len(items) == 0 {
			return nil, "", true, err
		}
		return items, items[len(items)-1].ContentVersionID, len(items) < pageSize, nil
	}
	for {
		watched, err := setup.Service.catalog.MissingWatchedRenditionTargetsAfter(ctx, fingerprint, after, bindings, pageSize, slices.Sorted(maps.Keys(setup.watches)))
		if err != nil || len(watched) == 0 {
			return nil, "", true, err
		}
		for _, item := range watched {
			// A watch names the file by its source name, which a later vault rename keeps.
			if setup.watches[item.WatchName].ProcessingProfileFor(item.MediaType, path.Base(item.SourceRef)) == setup.Selected {
				items = append(items, item.DocumentSummary)
			}
		}
		next = watched[len(watched)-1].ContentVersionID
		if len(items) != 0 || len(watched) < pageSize {
			return items, next, len(watched) < pageSize, nil
		}
		after = next
	}
}

var errUnreadableOriginal = errors.New("cannot read original")

func (setup *LocalTextSetup) process(ctx context.Context, item processingstore.DocumentSummary) error {
	selector := Selector{Profile: setup.Selected, NodeID: item.NodeID, ContentVersionID: item.ContentVersionID}
	profile := setup.Service.profiles[setup.Selected]
	yieldOnRetry := profile.provider != nil &&
		profile.provider.Descriptor().TrustBoundary == document.RenditionTrustLocalProcess
	options := processingRunOptions{retryUnavailable: setup.retryUnavailable, deferIndex: true, noTaskWait: true, yieldOnRetry: yieldOnRetry}
	var jobIDs []string
	var err error
	directOnly := false
	if setup.rendered {
		jobIDs, err = setup.Service.embedPublishedRendition(ctx, selector, options)
		if isEmbeddingConsentFailure(err) {
			return nil
		}
		if err == nil && len(jobIDs) == 0 {
			setup.skip(item, "")
			return nil
		}
	} else {
		plan, planErr := setup.Service.Plan(ctx, selector)
		if planErr != nil {
			if !setup.retryUnavailable && (errors.Is(planErr, packstore.ErrPhysicalMissing) || errors.Is(planErr, packstore.ErrPhysicalAuthorityMissing) ||
				errors.Is(planErr, packstore.ErrPhysicalCorrupt) || errors.Is(planErr, packstore.ErrStoreUnavailable)) {
				return fmt.Errorf("%w: %w", errUnreadableOriginal, planErr)
			}
			return planErr
		}
		if plan.RenditionIneligibleReason != "" {
			if profileRenditionInput(profile) != document.RenditionInputOriginalFile {
				setup.skip(item, "")
				return nil
			}
			version, err := setup.Service.catalog.ContentVersionByID(ctx, item.ContentVersionID)
			if err != nil {
				return err
			}
			directOnly = !setup.Service.meaningOff && kitMediaType(version.MimeType) && slices.ContainsFunc(profile.portable.Embeddings, func(binding document.EmbeddingBindingV1) bool {
				return binding.InputKind == document.EmbeddingInputOriginalFile
			})
			if !directOnly {
				setup.skip(item, "")
				if setup.retryUnavailable && plan.FailureCharacterLimit > 0 {
					return setup.recordFailure(ctx, item, LocalTextSkipped{Code: plan.RenditionIneligibleReason, FailureCharacters: plan.FailureCharacters, FailureCharacterLimit: plan.FailureCharacterLimit})
				}
				return nil
			}
		}
		options.directOnly = directOnly
		var job Job
		job, err = setup.Service.Start(ctx, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint,
			runOptions: options})
		jobIDs = job.EmbeddingJobIDs
	}
	if errors.Is(err, document.ErrTokenizerLimit) {
		setup.skip(item, "tokenizer_limit")
		return nil
	}
	// An explicit setup finishes and lists what it could not convert.
	if setup.finishesPast(err) {
		code := "rendition_failed"
		if setup.retryUnavailable {
			failure := conversionFailure(err)
			if pathErr := setup.recordFailure(ctx, item, failure); pathErr != nil {
				return pathErr
			}
			if failure.Code == string(processingstore.RenditionFailureProviderAuthentication) {
				return fmt.Errorf("%w: %w", ErrConversionKeyRejected, err)
			}
			code = failure.Code
		}
		setup.skip(item, code)
		return nil
	}
	if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, ErrPlanChanged) {
		return nil
	}
	if err != nil {
		return err
	}
	skipCode := ""
	for _, id := range jobIDs {
		status, statusErr := setup.Service.catalog.EmbeddingJobByID(ctx, id)
		if statusErr != nil {
			return statusErr
		}
		if embeddingJobSatisfied(status) {
			continue
		}
		if status.State == "retry_wait" && status.FailureCode == processingstore.EmbeddingFailureProviderUnavailable {
			err = errors.Join(err, fmt.Errorf("local text embedding job %s failed: %s", id, status.FailureCode))
		} else if status.State == "failed" {
			switch status.FailureCode {
			case processingstore.EmbeddingFailureAuthorization:
				if setup.strict && slices.Contains(slices.Collect(maps.Values(profile.mediaFallbackBindings)), status.BindingID) {
					skipCode = string(status.FailureCode)
				} else {
					err = errors.Join(err, fmt.Errorf("local text embedding job %s failed: %s", id, status.FailureCode))
				}
			case processingstore.EmbeddingFailureInvalidResponse:
				if setup.strict {
					err = errors.Join(err, fmt.Errorf("embedding job %s failed: %s", id, status.FailureCode))
				} else {
					skipCode = string(status.FailureCode)
				}
			case processingstore.EmbeddingFailureInputRejected:
				fatal, checkErr := setup.rejectedServerInput(ctx, profile, item, status.BindingID)
				if checkErr != nil {
					return checkErr
				}
				if fatal {
					err = errors.Join(err, fmt.Errorf("embedding job %s failed: %s", id, status.FailureCode))
				} else {
					skipCode = string(status.FailureCode)
				}
			case processingstore.EmbeddingFailureStaleAuthority:
				skipCode = string(status.FailureCode)
			default:
				err = errors.Join(err, fmt.Errorf("local text embedding job %s failed: %s", id, status.FailureCode))
			}
		}
	}
	if err == nil && (skipCode != "" || directOnly || setup.Service.meaningOff) {
		setup.skip(item, skipCode)
	}
	return err
}

func (setup *LocalTextSetup) rejectedServerInput(ctx context.Context, profile configuredProfile, item processingstore.DocumentSummary, name string) (bool, error) {
	if !setup.strict {
		return false, nil
	}
	provider := profile.embedders[name]
	if provider == nil || provider.Descriptor().ID != openaicompat.ProviderID {
		return false, nil
	}
	for _, binding := range profile.portable.Embeddings {
		if binding.Name != name {
			continue
		}
		if binding.InputKind == document.EmbeddingInputRenditionChunk {
			return true, nil
		}
		if binding.InputKind == document.EmbeddingInputOriginalFile {
			version, err := setup.Service.catalog.ContentVersionByID(ctx, item.ContentVersionID)
			if err != nil {
				return false, err
			}
			return setup.Service.kitMediaEligible(ctx, version, profile, binding)
		}
	}
	return false, nil
}

// finishesPast reports whether this failure leaves the pass running without the
// file. Background indexing must revisit pending retries and operator holds.
func (setup *LocalTextSetup) finishesPast(err error) bool {
	return errors.Is(err, ErrRenditionFailed) ||
		setup.retryUnavailable && (errors.Is(err, ErrRenditionOperatorRequired) || errors.Is(err, errRenditionRetryPending))
}

func conversionFailure(err error) LocalTextSkipped {
	if errors.Is(err, errRenditionRetryPending) {
		return LocalTextSkipped{Code: string(processingstore.RenditionJobRetryWait)}
	}
	if failed, ok := errors.AsType[*processingstore.RenditionJobFailedError](err); ok && failed.Code != "" && failed.Code != processingstore.RenditionFailureTerminal {
		return LocalTextSkipped{Code: string(failed.Code), FailureCharacters: failed.Characters, FailureCharacterLimit: failed.CharacterLimit}
	}
	if errors.Is(err, ErrRenditionOperatorRequired) {
		return LocalTextSkipped{Code: "operator_required"}
	}
	return LocalTextSkipped{Code: "rendition_failed"}
}

// recordFailure keeps a failed file, named by where it is now, for the list setup returns.
func (setup *LocalTextSetup) recordFailure(ctx context.Context, item processingstore.DocumentSummary, failure LocalTextSkipped) error {
	path, pathErr := setup.Service.catalog.Path(ctx, item.NodeID)
	if errors.Is(pathErr, corestore.ErrNotFound) {
		path = item.Name
	} else if pathErr != nil {
		return fmt.Errorf("naming a file that was not converted: %w", pathErr)
	}
	failure.Path = path
	setup.mu.Lock()
	defer setup.mu.Unlock()
	if setup.failures == nil {
		setup.failures = make(map[string]LocalTextSkipped)
	}
	setup.failures[item.ContentVersionID] = failure
	return nil
}

func (setup *LocalTextSetup) skip(item processingstore.DocumentSummary, code string) {
	setup.mu.Lock()
	defer setup.mu.Unlock()
	logger := cmp.Or(setup.logger, slog.Default())
	if setup.skips == nil {
		setup.skips = make(map[localTextSkipKey]*localTextSkip)
	}
	key := localTextSkipKey{item.ContentVersionID, item.Name}
	if _, exists := setup.skips[key]; exists {
		return
	}
	setup.skips[key] = &localTextSkip{seen: true}
	if code != "" {
		logger.Warn(cmp.Or(setup.lane, "local-text")+" document skipped", "version", item.ContentVersionID, "code", code)
	}
}

// Pending checks current work before idle shutdown, including imports admitted
// between lane polls. It leaves the lane's sweep/pruning bookkeeping intact.
func (setup *LocalTextSetup) Pending(ctx context.Context) (bool, error) {
	setup.mu.Lock()
	defer setup.mu.Unlock()
	items, err := setup.listTargets(ctx, "", 1, false)
	if err != nil {
		return false, err
	}
	if len(items) > 0 {
		return true, nil
	}
	return setup.publicationPending(ctx)
}

// publicationPending compares the publisher's active manifest with current
// membership. The recurring daemon index worker owns the rebuild itself.
func (setup *LocalTextSetup) publicationPending(ctx context.Context) (bool, error) {
	profile, ok := setup.Service.profiles[setup.Selected]
	if !ok {
		return false, nil
	}
	for _, binding := range profile.portable.Embeddings {
		if setup.rendered && !isChunkEmbedding(binding) {
			continue
		}
		pending, err := setup.Service.catalog.VectorIndexPublicationPending(ctx, profile.vectorSpaces[binding.Name])
		if err != nil || pending {
			return pending, err
		}
	}
	return false, nil
}

// If only unread files remain, require a published index for the current
// search space. An empty or unavailable index has no pending work either.
func (setup *LocalTextSetup) finishCoverage(ctx context.Context, hasUnread bool) (bool, error) {
	profile := setup.Service.profiles[setup.Selected]
	if hasUnread {
		binding, err := selectDocumentSearchBinding(profile.portable, "", retrieval.ModeHybrid)
		if err != nil {
			return false, err
		}
		pending, published, err := setup.Service.catalog.VectorIndexPublication(ctx, profile.vectorSpaces[binding.Name])
		if err != nil || !published {
			return pending, err
		}
	} else if pending, err := setup.publicationPending(ctx); err != nil || pending || setup.rendered || setup.Selected != config.LocalTextProfile {
		return pending, err
	}
	active, err := setup.Service.ProfileConsentActive(ctx, setup.Selected)
	if err != nil || !active {
		return false, err
	}
	if setup.OnCovered != nil && setup.Service.Building() {
		if err := setup.OnCovered(profile.record.Fingerprint); err != nil {
			return false, err
		}
	}
	setup.Service.SetBuilding(false)
	return false, nil
}

func (setup *LocalTextSetup) Backfill(ctx context.Context, logger *slog.Logger) error {
	setup.logger = logger
	holding := false
	release := func() {
		if holding {
			holding = false
			if setup.ActivityEnd != nil {
				setup.ActivityEnd()
			}
		}
	}
	defer release()
	// A retry can be deferred for several scans. Count it as unread only
	// while its last attempt failed at the reader, never at the embedder.
	var unread map[string]bool
	if !setup.rendered && setup.Selected == config.LocalTextProfile && setup.Service.Building() {
		unread = make(map[string]bool)
	}
	onlyUnread := false
	// Publication can finish without a counted write, so poll while holding activity.
	lane := Backfill[processingstore.DocumentSummary]{Name: cmp.Or(setup.lane, "local-text"), Page: 50, IdleDelay: time.Second, Logger: logger,
		WriteRevision: setup.Service.catalog.WriteRevision, Busy: func() bool { return holding },
		List: func(ctx context.Context, after string, limit int) ([]processingstore.DocumentSummary, error) {
			items, err := setup.startedTargets(ctx, after, limit)
			pending := len(items) > 0
			onlyUnread = after == "" || onlyUnread
			for _, item := range items {
				onlyUnread = onlyUnread && unread[item.ContentVersionID]
			}
			if err == nil && !pending && onlyUnread {
				// On error Backfill repeats the final page. Let it drain so earlier files retry.
				onlyUnread = false
				pending, err = setup.finishCoverage(ctx, after != "")
				if !setup.Service.Building() {
					unread = nil
				}
			}
			if pending && !holding {
				holding = true
				if setup.ActivityBegin != nil {
					setup.ActivityBegin()
				}
			} else if err == nil && after == "" && !pending {
				release()
			}
			return items, err
		},
		Key: func(item processingstore.DocumentSummary) string { return item.ContentVersionID },
		Process: func(ctx context.Context, item processingstore.DocumentSummary) error {
			err := setup.process(ctx, item)
			if unread != nil && (errors.Is(err, errUnreadableOriginal) || errors.Is(err, errRenditionRetryPending) || errors.Is(err, ErrRenditionOperatorRequired)) {
				unread[item.ContentVersionID] = true
			} else {
				delete(unread, item.ContentVersionID)
				onlyUnread = false
			}
			return err
		},
	}
	return lane.Run(ctx)
}
