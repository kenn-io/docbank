package productionstore_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func seedBatesSearchArtifact(t *testing.T, s *store.Store) (productionstore.BatesArtifact, querystore.CollectionSnapshotMember) {
	t.Helper()
	snapshot, inputs := storetest.BatesFixture(t, s)
	artifact := publishBatesStamps(t, s, snapshot, inputs, "HIST")
	members, err := s.SnapshotMembers(t.Context(), snapshot.SnapshotID, 0, 10)
	require.NoError(t, err)
	return artifact, members[0]
}

// publishBatesStamps reserves and publishes prefix-numbered pages for a sealed snapshot.
func publishBatesStamps(t *testing.T, s *store.Store, snapshot productionstore.CollectionSnapshot, inputs []productionstore.BatesPageInput, prefix string) productionstore.BatesArtifact {
	t.Helper()
	namespace, err := s.EnsureBatesNamespace(t.Context(), prefix, "", 6)
	require.NoError(t, err)
	recipe, err := canonical.Marshal(map[string]any{"contract": "bates-stamp/v1"})
	require.NoError(t, err)
	request := storetest.BatesRequest(t, namespace, snapshot, inputs)
	request.RecipeSHA256 = processingstore.DigestCatalogJSON(recipe)
	allocation, err := s.ReserveBatesRange(t.Context(), request)
	require.NoError(t, err)
	pages := make([]productionstore.BatesArtifactPage, len(inputs))
	for index, input := range inputs {
		pages[index] = productionstore.BatesArtifactPage{Ordinal: index + 1, OccurrenceID: input.OccurrenceID,
			SourceBlobSHA256: input.UnstampedSHA256, SourcePage: input.SourcePage,
			OutputPage: index + 1, Label: allocation.Labels[index].Label}
	}
	artifact, err := s.PublishBatesArtifact(t.Context(), productionstore.BatesArtifactPublication{ArtifactID: allocation.AllocationID,
		AllocationID: allocation.AllocationID, BlobSHA256: strings.Repeat("f", 64), Size: 10,
		PageCount: len(pages), RecipeJSON: recipe, Pages: pages}, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 10, Created: true})
	require.NoError(t, err)
	return artifact
}

func checkFindBatesArtifactsReturnsCandidatesForExactlyOneSelector(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	artifact, member := seedBatesSearchArtifact(t, s)
	person := storetest.MustPerson(t, s, "Synthetic Keeper", "operator")
	assignment, err := s.SetCustodian(t.Context(), peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "document",
		NodeID: member.NodeID, ContentVersionID: member.ContentVersionID}, PersonID: person.PersonID,
		RawLabel: "Synthetic Keeper", Rank: "primary", Basis: "operator_assigned", SourceRef: "test", IfMatchRevision: 1})
	require.NoError(t, err)

	for name, selector := range map[string]productionstore.BatesArtifactSelector{
		"label":     {BatesLabel: artifact.Pages[0].Label},
		"custodian": {CustodianLabel: "SYNTHETIC KEEPER"},
		"person":    {PersonID: person.PersonID},
	} {
		t.Run(name, func(t *testing.T) {
			page, err := s.FindBatesArtifacts(t.Context(), selector, productionstore.BatesArtifactPosition{}, 10)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, artifact.ArtifactID, page.Items[0].ArtifactID)
			require.NotEmpty(t, page.Items[0].Evidence)
			if name != "label" {
				require.Equal(t, assignment.AssignmentID, page.Items[0].Evidence[0].AssignmentID)
				require.Equal(t, member.OccurrenceID, page.Items[0].Evidence[0].OccurrenceID)
			}
		})
	}

	_, err = s.FindBatesArtifacts(t.Context(), productionstore.BatesArtifactSelector{BatesLabel: artifact.Pages[0].Label,
		PersonID: person.PersonID}, productionstore.BatesArtifactPosition{}, 10)
	require.ErrorIs(t, err, productionstore.ErrInvalidBatesSelector)
}

func checkFindBatesArtifactEvidenceContinuesWithoutChangingCandidate(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	artifact, member := seedBatesSearchArtifact(t, s)
	for index := range productionstore.MaxBatesCandidateEvidence + 2 {
		_, err := s.SetCustodian(t.Context(), peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "document",
			NodeID: member.NodeID, ContentVersionID: member.ContentVersionID}, RawLabel: "Evidence Keeper",
			Rank: "additional", Basis: "operator_assigned", SourceRef: fmt.Sprintf("evidence-%02d", index),
			IfMatchRevision: 1})
		require.NoError(t, err)
	}
	selector := productionstore.BatesArtifactSelector{CustodianLabel: "evidence keeper"}
	first, err := s.FindBatesArtifacts(t.Context(), selector, productionstore.BatesArtifactPosition{}, 10)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.Len(t, first.Items[0].Evidence, productionstore.MaxBatesCandidateEvidence)
	require.True(t, first.Items[0].EvidenceTruncated)
	require.Equal(t, productionstore.MaxBatesCandidateEvidence, first.Items[0].EvidenceNext)

	continued, err := s.FindBatesArtifactEvidence(t.Context(), selector, artifact.ArtifactID,
		first.Items[0].EvidenceNext)
	require.NoError(t, err)
	require.Len(t, continued.Items, 1)
	require.Equal(t, artifact.ArtifactID, continued.Items[0].ArtifactID)
	require.Len(t, continued.Items[0].Evidence, 2)
	require.False(t, continued.Items[0].EvidenceTruncated)
	require.Zero(t, continued.Items[0].EvidenceNext)
}
