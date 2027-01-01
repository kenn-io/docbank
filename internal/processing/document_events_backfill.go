package processing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
)

// DocumentEventCatalog is the minimal durable catalog used by the timeline
// derivation worker.
type DocumentEventCatalog interface {
	EnsureDocumentEventRecipe(ctx context.Context, fingerprint string) error
	MissingDocumentEventTargetsAfter(
		ctx context.Context, fingerprint, after string, limit int,
	) ([]peoplestore.DocumentEventTarget, error)
	LoadDocumentEventEvidence(
		ctx context.Context, target peoplestore.DocumentEventTarget,
	) (peoplestore.DocumentEventEvidenceSnapshot, error)
	PublishDocumentEvents(
		ctx context.Context, target peoplestore.DocumentEventTarget,
		fingerprint, inputsSHA256 string, canonical []byte,
	) (peoplestore.DocumentEventGeneration, error)
	RecordDocumentEventAttempt(
		ctx context.Context, target peoplestore.DocumentEventTarget,
		inputsSHA256, state string, diagnostics []byte,
	) error
	RefreshDocumentEventBuilds(ctx context.Context) error
}

// BackfillDocumentEventTargets derives and publishes exact retained versions.
// Deterministic evidence failures are recorded through the same captured
// digest fence as successful publication; operational failures remain
// retryable by Backfill.
func BackfillDocumentEventTargets(
	ctx context.Context,
	catalog DocumentEventCatalog,
	targets []peoplestore.DocumentEventTarget,
) (int, error) {
	completed := 0
	var targetErrors error
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return completed, errors.Join(targetErrors, err)
		}
		item, err := prepareDocumentEventTarget(ctx, catalog, target)
		if item != nil {
			_, err = catalog.PublishDocumentEvents(ctx, target, DocumentEventsDeriverFingerprint, item.InputsSHA256, item.Canonical)
		}
		if err != nil {
			targetErrors = errors.Join(targetErrors, fmt.Errorf(
				"deriving document events for %s: %w", target.ContentVersionID, err,
			))
			continue
		}
		completed++
	}
	return completed, targetErrors
}

func prepareDocumentEventTarget(
	ctx context.Context,
	catalog DocumentEventCatalog,
	target peoplestore.DocumentEventTarget,
) (*peoplestore.DocumentEventPublication, error) {
	snapshot, err := catalog.LoadDocumentEventEvidence(ctx, target)
	if err != nil {
		state, terminal := documentEventTerminalState(err, snapshot.InputsSHA256)
		if !terminal {
			return nil, fmt.Errorf("loading evidence: %w", err)
		}
		return nil, catalog.RecordDocumentEventAttempt(
			ctx, target, snapshot.InputsSHA256, state, []byte("[]"),
		)
	}

	record, _, err := DeriveDocumentEvents(snapshot)
	if err != nil {
		state := "failed"
		if errors.Is(err, peoplestore.ErrDocumentEventEvidenceUnavailable) {
			state = "unavailable"
		}
		return nil, catalog.RecordDocumentEventAttempt(
			ctx, target, snapshot.InputsSHA256, state, []byte("[]"),
		)
	}
	canonical, _, err := document.MarshalDocumentEventsV1(record)
	if err != nil {
		return nil, catalog.RecordDocumentEventAttempt(
			ctx, target, snapshot.InputsSHA256, "failed", []byte("[]"),
		)
	}
	return &peoplestore.DocumentEventPublication{Target: target, InputsSHA256: snapshot.InputsSHA256, Canonical: canonical}, nil
}

func documentEventTerminalState(err error, inputsSHA256 string) (string, bool) {
	if inputsSHA256 == "" {
		return "", false
	}
	if errors.Is(err, photostore.ErrSourceMetadataCorrupt) {
		return "failed", true
	}
	if errors.Is(err, peoplestore.ErrDocumentEventEvidenceUnavailable) {
		return "unavailable", true
	}
	return "", false
}

// NewDocumentEventBackfill creates the daemon's single restartable timeline
// derivation worker.
func NewDocumentEventBackfill(
	catalog DocumentEventCatalog,
	mutate func(context.Context, func() error) error,
	logger *slog.Logger,
) *Backfill[peoplestore.DocumentEventTarget] {
	underGate := func(ctx context.Context, fn func() error) error {
		if mutate == nil {
			return fn()
		}
		return mutate(ctx, fn)
	}
	backfill := &Backfill[peoplestore.DocumentEventTarget]{
		Name: "document-events", Page: 25, IdleDelay: time.Second,
		Mutate: mutate, Logger: logger,
		Key: func(target peoplestore.DocumentEventTarget) string {
			return target.ContentVersionID
		},
		Process: func(ctx context.Context, target peoplestore.DocumentEventTarget) error {
			_, err := BackfillDocumentEventTargets(
				ctx, catalog, []peoplestore.DocumentEventTarget{target},
			)
			return err
		},
	}
	// Progress counts retained versions; limit that scan during large rebuilds.
	var lastBuildRefresh time.Time
	backfill.List = func(ctx context.Context, after string, limit int) ([]peoplestore.DocumentEventTarget, error) {
		if err := underGate(ctx, func() error {
			return catalog.EnsureDocumentEventRecipe(ctx, DocumentEventsDeriverFingerprint)
		}); err != nil {
			return nil, err
		}
		targets, err := catalog.MissingDocumentEventTargetsAfter(
			ctx, DocumentEventsDeriverFingerprint, after, limit,
		)
		now := backfill.now()
		if err == nil && (len(targets) == 0 || now.Sub(lastBuildRefresh) >= time.Second) {
			err = underGate(ctx, func() error { return catalog.RefreshDocumentEventBuilds(ctx) })
			if err == nil {
				lastBuildRefresh = now
			}
		}
		return targets, err
	}
	return backfill
}

type restoreEventCatalog interface {
	DocumentEventCatalog
	BumpDocumentEventInputEpoch(ctx context.Context, fingerprint string) (int64, error)
	PublishDocumentEventPage(ctx context.Context, fingerprint string, page []peoplestore.DocumentEventPublication) error
	DocumentEventRebuildCoverage(ctx context.Context) (peoplestore.DocumentEventCoverage, error)
}

func publishRestorePage(ctx context.Context, catalog restoreEventCatalog, targets []peoplestore.DocumentEventTarget) error {
	page := make([]peoplestore.DocumentEventPublication, 0, len(targets))
	for _, target := range targets {
		item, err := prepareDocumentEventTarget(ctx, catalog, target)
		if err != nil {
			return err
		}
		if item != nil {
			page = append(page, *item)
		}
	}
	return catalog.PublishDocumentEventPage(ctx, DocumentEventsDeriverFingerprint, page)
}

// RebuildDocumentEvents synchronously invalidates and drains every retained
// version. Restore callers only succeed when no target remains incomplete.
func RebuildDocumentEvents(ctx context.Context, catalog restoreEventCatalog) error {
	if _, err := catalog.BumpDocumentEventInputEpoch(
		ctx, DocumentEventsDeriverFingerprint,
	); err != nil {
		return err
	}
	if err := drainRestoreEvents(ctx, catalog); err != nil {
		return err
	}
	coverage, err := catalog.DocumentEventRebuildCoverage(ctx)
	if err != nil {
		return err
	}
	if documentEventRestoreIncomplete(coverage) {
		return errors.New("timeline rebuild is incomplete")
	}
	return nil
}

func documentEventRestoreIncomplete(coverage peoplestore.DocumentEventCoverage) bool {
	return coverage.Pending+coverage.Failed != 0
}

func drainRestoreEvents(ctx context.Context, catalog restoreEventCatalog) error {
	backfill := NewDocumentEventBackfill(catalog, nil, nil)
	backfill.DrainOnce = true
	var firstFailure error
	for after := ""; ; {
		targets, err := backfill.List(ctx, after, backfill.Page)
		if err != nil {
			firstFailure = errors.Join(firstFailure, err)
			break
		}
		if len(targets) == 0 {
			break
		}
		// Leave rolled-back pages pending for the normal per-version retry drain.
		if err := publishRestorePage(ctx, catalog, targets); err != nil && firstFailure == nil {
			firstFailure = err
		}
		after = backfill.Key(targets[len(targets)-1])
	}
	if firstFailure == nil || ctx.Err() != nil {
		return firstFailure
	}
	slog.WarnContext(ctx, "retrying pending timeline entries individually", "error", firstFailure)
	if err := backfill.Run(ctx); err != nil {
		return errors.Join(firstFailure, err)
	}
	return nil
}
