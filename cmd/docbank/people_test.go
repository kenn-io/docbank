package main

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

func TestPeopleCLIWorkflow(t *testing.T) {
	for _, name := range []string{"list", "show", "create", "rename", "retire", "merge", "split"} {
		command, _, err := peopleCmd.Find([]string{name})
		require.NoError(t, err)
		require.Equal(t, name, command.Name())
	}

	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	catalog, err := store.Open(t.Context(), (home.Layout{Root: dir}).DBPath())
	require.NoError(t, err)
	seed, err := catalog.CreatePerson(t.Context(), "Synthetic seed", "operator")
	require.NoError(t, err)
	identity, err := catalog.AddPersonIdentity(t.Context(), seed.PersonID, seed.Revision, peoplestore.PersonIdentity{
		Kind: "name_alias", ValueDisplay: "Synthetic seed", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "synthetic-cli", Confidence: "operator_asserted",
	})
	require.NoError(t, err)
	require.NoError(t, catalog.Close())
	startTestDaemon(t, dir)

	created := cliJSON[api.Person](t, "people", "create", "Synthetic Ada")
	assert.Equal(t, "Synthetic Ada", created.DisplayName)

	shown := cliJSON[api.PersonDetail](t, "people", "show", created.PersonID)
	assert.Equal(t, created.PersonID, shown.PersonID)

	renamed := cliJSON[api.Person](t, "people", "rename", created.PersonID, "Renamed Ada", "--revision", strconv.FormatInt(created.Revision, 10))
	assert.Equal(t, "Renamed Ada", renamed.DisplayName)

	page := cliJSON[api.PersonPage](t, "people", "list", "Renamed")
	require.Len(t, page.Items, 1)
	assert.Equal(t, created.PersonID, page.Items[0].PersonID)

	merge := cliJSON[api.PersonMergeReceipt](t, "people", "merge", created.PersonID, seed.PersonID,
		"--revision", strconv.FormatInt(renamed.Revision, 10), "--absorbed-revision", strconv.FormatInt(seed.Revision+1, 10),
		"--operation-id", "00000000-0000-4000-8000-000000000003")
	assert.Equal(t, created.PersonID, merge.SurvivorPersonID)

	staleOutput, staleErr := runCLI(t, "people", "rename", created.PersonID, "Stale Ada", "--revision", strconv.FormatInt(renamed.Revision, 10))
	require.ErrorIs(t, staleErr, corestore.ErrStaleRevision, staleOutput)
	assert.Equal(t, exitStale, commandExitCode(staleErr, true))

	invalidIDOutput, invalidIDErr := runCLI(t, "people", "show", "not-a-person-id")
	require.ErrorIs(t, invalidIDErr, photostore.ErrInvalidPerson, invalidIDOutput)
	assert.Equal(t, exitUsage, commandExitCode(invalidIDErr, true))

	selfMergeOutput, selfMergeErr := runCLI(t, "people", "merge", created.PersonID, created.PersonID,
		"--revision", strconv.FormatInt(merge.SurvivorRevisionAfter, 10),
		"--absorbed-revision", strconv.FormatInt(merge.SurvivorRevisionAfter, 10),
		"--operation-id", "00000000-0000-4000-8000-000000000005")
	require.ErrorIs(t, selfMergeErr, photostore.ErrInvalidPerson, selfMergeOutput)
	assert.Equal(t, exitUsage, commandExitCode(selfMergeErr, true))

	invalidSplitOutput, invalidSplitErr := runCLI(t, "people", "split", created.PersonID, "--revision", strconv.FormatInt(merge.SurvivorRevisionAfter, 10),
		"--display-name", "Invalid split", "--identity", identity.IdentityID, "--identity", identity.IdentityID)
	require.ErrorIs(t, invalidSplitErr, photostore.ErrInvalidPerson, invalidSplitOutput)
	assert.Equal(t, exitUsage, commandExitCode(invalidSplitErr, true))

	split := cliJSON[api.PersonSplitReceipt](t, "people", "split", created.PersonID, "--revision", strconv.FormatInt(merge.SurvivorRevisionAfter, 10),
		"--display-name", "Split Ada", "--identity", identity.IdentityID, "--operation-id", "00000000-0000-4000-8000-000000000004")
	assert.Equal(t, created.PersonID, split.SourcePersonID)
	assert.Equal(t, merge.SurvivorRevisionAfter+1, split.SourceRevisionAfter)

	retired := cliJSON[api.Person](t, "people", "retire", created.PersonID, "--revision", strconv.FormatInt(split.SourceRevisionAfter, 10))
	assert.Equal(t, "retired", retired.State)

	_, err = runCLI(t, "people", "show", created.PersonID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
