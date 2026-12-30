package querystore

import (
	"context"
	"slices"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
)

// groupFrozenPhotoPage reports every stack among the frozen members that the
// page intersects, with its full membership, and places its rows together.
func (s *Query) groupFrozenPhotoPage(ctx context.Context, q corestore.MetadataQuerier, page *photostore.PhotoBrowsePage, frozen []SnapshotRow, members []string, request photostore.PhotoBrowseRequest) error {
	settings, err := photostore.PhotoSettingsTx(ctx, q)
	if err != nil {
		return err
	}
	page.BurstGapSeconds = settings.BurstGapSeconds
	byID, err := s.PhotoStacksByMember(ctx, q, page, members, request.Hidden, settings.BurstGapSeconds, request.SourceMetadataFingerprint)
	if err != nil {
		return err
	}
	page.Stacks = []photostore.PhotoStack{}
	emitted := make(map[string]bool)
	for _, row := range page.Items {
		if stack, ok := byID[row.AssetID]; ok && !emitted[stack.RepresentativeID] {
			emitted[stack.RepresentativeID] = true
			page.Stacks = append(page.Stacks, stack)
		}
	}
	return s.placeStackRows(ctx, q, page, frozen, request.Recipes)
}

// placeStackRows shows each intersecting stack's complete display rows
// together at its first ranked member's position on the page, representative
// first, and keeps every other row in frozen order.
func (s *Query) placeStackRows(ctx context.Context, q corestore.MetadataQuerier, page *photostore.PhotoBrowsePage, frozen []SnapshotRow, recipes map[string]string) error {
	if len(page.Stacks) == 0 {
		return nil
	}
	repOf := make(map[string]string)
	for _, stack := range page.Stacks {
		for _, id := range stack.AssetIDs {
			repOf[id] = stack.RepresentativeID
		}
	}
	stackRows, err := s.stackDisplayRows(ctx, q, page.Items, repOf, frozen, recipes)
	if err != nil {
		return err
	}
	items := make([]photostore.PhotoBrowseRow, 0, len(page.Items))
	for _, row := range page.Items {
		rep, ok := repOf[row.AssetID]
		if !ok {
			items = append(items, row)
			continue
		}
		items = append(items, stackRows[rep]...)
		delete(stackRows, rep)
	}
	page.Items = items
	return nil
}

// stackDisplayRows returns each stack's live display rows keyed by
// representative, representative first and then in frozen order. Members frozen
// on other pages are read with their frozen suggestion match.
func (s *Query) stackDisplayRows(ctx context.Context, q corestore.MetadataQuerier, items []photostore.PhotoBrowseRow, repOf map[string]string, frozen []SnapshotRow, recipes map[string]string) (map[string][]photostore.PhotoBrowseRow, error) {
	rows := make(map[string]photostore.PhotoBrowseRow, len(items))
	for _, row := range items {
		rows[row.AssetID] = row
	}
	missing := slices.DeleteFunc(slices.Clone(frozen), func(row SnapshotRow) bool {
		_, shown := rows[row.AssetID]
		return shown || repOf[row.AssetID] == ""
	})
	read, err := s.currentPhotoRowsTx(ctx, q, SnapshotMembers(missing), recipes)
	if err != nil {
		return nil, err
	}
	match := make(map[string]bool, len(missing))
	for _, row := range missing {
		match[row.AssetID] = row.SuggestionMatch
	}
	for _, row := range read {
		row.MatchedAISuggestion = match[row.AssetID]
		rows[row.AssetID] = row
	}
	byRep := make(map[string][]photostore.PhotoBrowseRow)
	for _, member := range frozen {
		rep := repOf[member.AssetID]
		row, live := rows[member.AssetID]
		switch {
		case rep == "" || !live:
		case member.AssetID == rep:
			byRep[rep] = slices.Insert(byRep[rep], 0, row)
		default:
			byRep[rep] = append(byRep[rep], row)
		}
	}
	return byRep, nil
}
