package peoplestore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPersonNameSearchFollowsAuthority(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	s := newStore(t)
	person := storetest.MustPerson(t, s, "Anne Smith", "operator")
	person, err := s.UpdatePerson(ctx, person.PersonID, person.Revision, "Jo Brown")
	require.NoError(t, err)
	current, _, err := s.PeopleByDisplayName(ctx, "Brown", "", "", 10, true, peoplestore.PeopleSearchOptions{})
	require.NoError(t, err)
	require.Len(t, current, 1)
	require.Equal(t, person.PersonID, current[0].PersonID)
	old, _, err := s.PeopleByDisplayName(ctx, "Smith", "", "", 10, true, peoplestore.PeopleSearchOptions{})
	require.NoError(t, err)
	require.Empty(t, old)
}

// BenchmarkPeopleByDisplayNameWordStart measures name-prefix search across 100,000 people.
func BenchmarkPeopleByDisplayNameWordStart(b *testing.B) {
	s := storetest.New(b)
	storetest.MustExec(b, s.DB, `WITH RECURSIVE people(i) AS (
	 VALUES(1) UNION ALL SELECT i+1 FROM people WHERE i<100000
	) INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at)
	 SELECT printf('00000000-0000-4000-8000-%012d',i),
	 CASE WHEN i%100=0 THEN 'Synthetic Smith' ELSE printf('Synthetic Person%05d',i) END,
	 CASE WHEN i%100=0 THEN 'synthetic smith' ELSE printf('synthetic person%05d',i) END,
	 'operator','curated',1,?,? FROM people`, corestore.NowRFC3339(), corestore.NowRFC3339())
	for b.Loop() {
		people, _, err := s.PeopleByDisplayName(b.Context(), "Smith", "", "", 100, true, peoplestore.PeopleSearchOptions{})
		require.NoError(b, err)
		require.Len(b, people, 100)
	}
}
