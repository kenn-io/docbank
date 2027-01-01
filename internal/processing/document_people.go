package processing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/store"
)

var DocumentPeopleResolverFingerprint = document.PersonResolverFingerprint()

type DocumentPeopleCatalog interface {
	PrepareDocumentPeopleInputs(ctx context.Context, versionID string) (peoplestore.DocumentPeopleInputs, error)
	PublishDocumentPeople(ctx context.Context, publication peoplestore.DocumentPeoplePublication) (peoplestore.DocumentPeopleHead, error)
	MarkDocumentPeopleFailed(ctx context.Context, input peoplestore.DocumentPeopleInputs, reason string) error
}

type DocumentPeopleBackfillCatalog interface {
	DocumentPeopleCatalog
	MissingDocumentPeopleTargetsAfter(ctx context.Context, fingerprint, after string, limit int) ([]peoplestore.DocumentPeopleTarget, error)
	RefreshDocumentPeopleBuilds(ctx context.Context) error
}

type DocumentPeopleBackfillResult struct {
	Published int
	Failed    int
}

func ResolveDocumentPeople(in peoplestore.DocumentPeopleInputs) (document.DocumentPeopleV1, peoplestore.DocumentPeopleResolution) {
	return resolveDocumentPeopleWithEdgeLimit(in, document.MaxPersonEdgesPerVersion)
}

func resolveDocumentPeopleWithEdgeLimit(in peoplestore.DocumentPeopleInputs, maxEdges int) (document.DocumentPeopleV1, peoplestore.DocumentPeopleResolution) {
	out := document.DocumentPeopleV1{
		ContractVersion: document.PersonContractV1, ContentVersionID: in.ContentVersionID,
		EventGenerationID: in.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{},
	}
	report := peoplestore.DocumentPeopleResolution{CandidateOverflow: in.CandidateOverflow}
	for _, claim := range in.Actors {
		matches := in.Bindings[claim.ActorKey]
		if len(matches) != 1 {
			report.UnresolvedActors++
			continue
		}
		if matches[0].State == "retired" {
			report.SuppressedActors++
			continue
		}
		basis, confidence := "identifier_match", "exact_identifier"
		if strings.HasPrefix(claim.ActorKey, "external_uid:") {
			basis, confidence = "external_uid", "supplied_identity"
		}
		edge := document.DocumentPersonEdgeV1{
			PersonID: matches[0].PersonID, Role: claim.Role, ActorKey: claim.ActorKey,
			EvidenceKind: claim.EvidenceKind, EvidenceID: claim.EvidenceID,
			Confidence: confidence, Basis: basis, RawLabel: claim.DisplayLabel(), ClaimCount: 1,
			FirstAxisKey: claim.AxisKey, LastAxisKey: claim.AxisKey,
			Sensitive: claim.Sensitive || claim.Role == "blind_copy",
		}
		out.Edges = append(out.Edges, edge)
	}
	for _, assignment := range in.Custodians {
		if assignment.PersonID == nil || assignment.RetiredAt != nil {
			continue
		}
		person, ok := in.Persons[*assignment.PersonID]
		if !ok || person.State == "retired" {
			continue
		}
		confidence := "supplied_identity"
		if assignment.Basis == "operator_assigned" {
			confidence = "operator_asserted"
		}
		out.Edges = append(out.Edges, document.DocumentPersonEdgeV1{
			PersonID: person.PersonID, Role: "custodian", EvidenceKind: "custodian_assignment",
			EvidenceID: assignment.AssignmentID, Confidence: confidence, Basis: assignment.Basis,
			RawLabel: assignment.RawLabel, ClaimCount: 1,
		})
	}
	for _, assertion := range in.Assertions {
		out.Edges = slices.DeleteFunc(out.Edges, func(edge document.DocumentPersonEdgeV1) bool {
			return edge.PersonID == assertion.PersonID && edge.Role == assertion.Role
		})
		if assertion.Action == "assert" {
			person, ok := in.Persons[assertion.PersonID]
			if !ok || person.State == "retired" {
				continue
			}
			out.Edges = append(out.Edges, document.DocumentPersonEdgeV1{
				PersonID: assertion.PersonID, Role: assertion.Role,
				EvidenceKind: "operator_assertion", EvidenceID: assertion.AssertionID,
				Basis: "operator_assigned", Confidence: "operator_asserted", ClaimCount: 1,
				Sensitive: assertion.Role == "blind_copy",
			})
		}
	}
	key := func(edge document.DocumentPersonEdgeV1) string {
		return strings.Join([]string{edge.PersonID, edge.Role, edge.ActorKey, edge.EvidenceKind, edge.EvidenceID}, "\x00")
	}
	slices.SortFunc(out.Edges, func(a, b document.DocumentPersonEdgeV1) int { return strings.Compare(key(a), key(b)) })
	folded := make([]document.DocumentPersonEdgeV1, 0, len(out.Edges))
	for _, edge := range out.Edges {
		if len(folded) > 0 && key(folded[len(folded)-1]) == key(edge) {
			previous := &folded[len(folded)-1]
			previous.ClaimCount += edge.ClaimCount
			previous.Sensitive = previous.Sensitive || edge.Sensitive
			if edge.FirstAxisKey != "" && (previous.FirstAxisKey == "" || edge.FirstAxisKey < previous.FirstAxisKey) {
				previous.FirstAxisKey = edge.FirstAxisKey
			}
			if edge.LastAxisKey > previous.LastAxisKey {
				previous.LastAxisKey = edge.LastAxisKey
			}
			continue
		}
		folded = append(folded, edge)
	}
	out.Edges = folded
	if len(out.Edges) > maxEdges {
		out.Edges = []document.DocumentPersonEdgeV1{}
		report.OverLimit = true
	}
	return out, report
}

func BackfillDocumentPeopleTargets(ctx context.Context, catalog DocumentPeopleCatalog, targets []peoplestore.DocumentPeopleTarget) (DocumentPeopleBackfillResult, error) {
	result := DocumentPeopleBackfillResult{}
	var failures []error
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return result, errors.Join(append(failures, err)...)
		}
		if err := backfillDocumentPeopleTarget(ctx, catalog, target.ContentVersionID); err != nil {
			result.Failed++
			failures = append(failures, fmt.Errorf("people version %s: %w", target.ContentVersionID, err))
		} else {
			result.Published++
		}
	}
	return result, errors.Join(failures...)
}

func backfillDocumentPeopleTarget(ctx context.Context, catalog DocumentPeopleCatalog, versionID string) error {
	input, err := catalog.PrepareDocumentPeopleInputs(ctx, versionID)
	if err == nil {
		var publication peoplestore.DocumentPeoplePublication
		publication, err = resolveDocumentPeoplePublication(input)
		if err == nil {
			_, err = catalog.PublishDocumentPeople(ctx, publication)
		}
	}
	if err == nil || input.ContentVersionID == "" || errors.Is(err, peoplestore.ErrPeopleInputsChanged) || errors.Is(err, context.Canceled) {
		return err
	}
	reason := "derivation_failed"
	if errors.Is(err, peoplestore.ErrPeopleInputsTooLarge) {
		reason = "input_over_limit"
	}
	return errors.Join(err, catalog.MarkDocumentPeopleFailed(ctx, input, reason))
}

func resolveDocumentPeoplePublication(input peoplestore.DocumentPeopleInputs) (peoplestore.DocumentPeoplePublication, error) {
	digest, err := input.Digest()
	if err != nil {
		return peoplestore.DocumentPeoplePublication{}, err
	}
	people, report := ResolveDocumentPeople(input)
	return peoplestore.DocumentPeoplePublication{
		People: people, Resolution: report, InputsSHA256: digest,
		ResolverFingerprint: DocumentPeopleResolverFingerprint, NodeID: input.NodeID,
		BindingEpoch: input.BindingEpoch, NodeRevision: input.NodeRevision,
		AssertionRevisions: input.AssertionRevisions,
	}, nil
}

// RebuildDocumentPeople rebuilds missing derived attribution after metadata import.
func RebuildDocumentPeople(ctx context.Context, catalog *store.Store) error {
	cursor := ""
	for {
		targets, err := catalog.MissingDocumentPeopleTargetsAfter(ctx, DocumentPeopleResolverFingerprint, cursor, 100)
		if err != nil {
			return err
		}
		if len(targets) == 0 {
			return nil
		}
		if err := catalog.PublishDocumentPeoplePage(ctx, targets, resolveDocumentPeoplePublication); err != nil {
			// Retry the rolled-back page individually to record per-version failures.
			_, err = BackfillDocumentPeopleTargets(ctx, catalog, targets)
			if err == nil {
				cursor = targets[len(targets)-1].ContentVersionID
				continue
			}
			// Oversized inputs leave current unavailable coverage. Only incomplete
			// targets in this batch prevent restore; keep any real failure visible.
			pending, checkErr := catalog.MissingDocumentPeopleTargetsAfter(ctx, DocumentPeopleResolverFingerprint, cursor, 1)
			if checkErr != nil {
				return errors.Join(err, checkErr)
			}
			if len(pending) > 0 && pending[0].ContentVersionID <= targets[len(targets)-1].ContentVersionID {
				return err
			}
		}
		cursor = targets[len(targets)-1].ContentVersionID
	}
}

func NewDocumentPeopleBackfill(
	catalog DocumentPeopleBackfillCatalog,
	mutate func(context.Context, func() error) error,
	logger *slog.Logger,
) *Backfill[peoplestore.DocumentPeopleTarget] {
	underGate := func(ctx context.Context, fn func() error) error {
		if mutate == nil {
			return fn()
		}
		return mutate(ctx, fn)
	}
	backfill := &Backfill[peoplestore.DocumentPeopleTarget]{
		Name: "document-people", Page: 25, IdleDelay: time.Second,
		Mutate: mutate, Logger: logger,
		Key: func(target peoplestore.DocumentPeopleTarget) string { return target.ContentVersionID },
		Process: func(ctx context.Context, target peoplestore.DocumentPeopleTarget) error {
			_, err := BackfillDocumentPeopleTargets(ctx, catalog, []peoplestore.DocumentPeopleTarget{target})
			return err
		},
	}
	var lastBuildRefresh time.Time
	backfill.List = func(ctx context.Context, after string, limit int) ([]peoplestore.DocumentPeopleTarget, error) {
		targets, err := catalog.MissingDocumentPeopleTargetsAfter(
			ctx, DocumentPeopleResolverFingerprint, after, limit,
		)
		now := backfill.now()
		if err == nil && (len(targets) == 0 || now.Sub(lastBuildRefresh) >= time.Second) {
			err = underGate(ctx, func() error { return catalog.RefreshDocumentPeopleBuilds(ctx) })
			if err == nil {
				lastBuildRefresh = now
			}
		}
		return targets, err
	}
	return backfill
}
