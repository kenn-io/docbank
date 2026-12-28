package processing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"golang.org/x/sync/errgroup"
)

// mediaSkippedBindings names the binding of each media fallback pair that
// does not serve the version: the fallback when its kit binding is eligible,
// otherwise the kit binding.
func (service *Service) mediaSkippedBindings(ctx context.Context, version corestore.ContentVersion, profile configuredProfile) (map[string]bool, error) {
	skipped := make(map[string]bool, len(profile.mediaFallbackBindings))
	for kitName, fallbackName := range profile.mediaFallbackBindings {
		index := slices.IndexFunc(profile.portable.Embeddings, func(binding document.EmbeddingBindingV1) bool { return binding.Name == kitName })
		if index < 0 || profile.embedders[kitName] == nil {
			return nil, fmt.Errorf("media binding %q is not configured", kitName)
		}
		eligible, err := service.kitMediaEligible(ctx, version, profile, profile.portable.Embeddings[index])
		if err != nil {
			return nil, err
		}
		if eligible {
			skipped[fallbackName] = true
		} else {
			skipped[kitName] = true
		}
	}
	return skipped, nil
}

// coverageSnapshot counts each binding only over the sources it serves, so a
// media fallback pair never reports its unselected binding as missing.
// Bindings that serve no source in ids are omitted.
func (service *Service) coverageSnapshot(ctx context.Context, profile configuredProfile, ids []string) (processingstore.ProcessingCoverageSnapshot, error) {
	groups, order := map[string][]string{}, []string{}
	skips := map[string]map[string]bool{}
	var routes []map[string]bool
	if len(profile.mediaFallbackBindings) != 0 {
		routes = make([]map[string]bool, len(ids))
		group, groupCtx := errgroup.WithContext(ctx)
		group.SetLimit(8)
		for i, id := range ids {
			group.Go(func() error {
				var err error
				routes[i], err = service.coverageSkippedBindings(groupCtx, id, profile)
				return err
			})
		}
		if err := group.Wait(); err != nil {
			return processingstore.ProcessingCoverageSnapshot{}, fmt.Errorf("checking media fallback coverage: %w", err)
		}
	}
	for i, id := range ids {
		var skipped map[string]bool
		if routes != nil {
			skipped = routes[i]
		}
		names := make([]string, 0, len(skipped))
		for name := range skipped {
			names = append(names, name)
		}
		slices.Sort(names)
		key := strings.Join(names, "\x00")
		if _, seen := skips[key]; !seen {
			order, skips[key] = append(order, key), skipped
		}
		groups[key] = append(groups[key], id)
	}
	var merged processingstore.ProcessingCoverageSnapshot
	embeddings := map[string]processingstore.ProcessingClassCoverage{}
	scopes := make([]processingstore.ProcessingCoverageScope, 0, len(order))
	for _, key := range order {
		var bindings []processingstore.ProcessingCoverageBinding
		for _, binding := range profile.portable.Embeddings {
			if !skips[key][binding.Name] {
				bindings = append(bindings, processingstore.ProcessingCoverageBinding{BindingID: binding.Name,
					VectorSpaceID: profile.vectorSpaces[binding.Name], Required: binding.Activation == document.EmbeddingRequired})
			}
		}
		scopes = append(scopes, processingstore.ProcessingCoverageScope{ContentVersionIDs: groups[key], ProcessingProfileFingerprint: profile.record.Fingerprint, Bindings: bindings})
	}
	snapshots, err := service.catalog.ProcessingCoverageGroups(ctx, scopes)
	if err != nil {
		return processingstore.ProcessingCoverageSnapshot{}, err
	}
	for n, snapshot := range snapshots {
		if n == 0 {
			merged.Renditions = snapshot.Renditions
		} else {
			merged.Renditions = merged.Renditions.Add(snapshot.Renditions)
		}
		for _, item := range snapshot.Embeddings {
			if previous, ok := embeddings[item.Name]; ok {
				item = previous.Add(item)
			}
			embeddings[item.Name] = item
		}
	}
	for _, binding := range profile.portable.Embeddings {
		if item, ok := embeddings[binding.Name]; ok {
			merged.Embeddings = append(merged.Embeddings, item)
		}
	}
	return merged, nil
}

func (service *Service) coverageSkippedBindings(ctx context.Context, id string, profile configuredProfile) (map[string]bool, error) {
	version, err := service.catalog.ContentVersionByID(ctx, id)
	if errors.Is(err, corestore.ErrNotFound) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	skipped, err := service.mediaSkippedBindings(ctx, version, profile)
	if err != nil && ctx.Err() == nil {
		return map[string]bool{}, nil
	}
	return skipped, err
}
