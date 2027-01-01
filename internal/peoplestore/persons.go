package peoplestore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/kit/search/textmatch"
)

// PersonDetail contains one snapshot of a person and the selectors needed to
// choose explicit members for a split.
type PersonDetail struct {
	photostore.Person

	KeyFaceID            string
	Assertions           []photostore.PersonDocumentAssertion
	AssertionsNextCursor string
	AssertionsTruncated  bool
	ReachedThrough       string
	Identities           []PersonIdentity
	External             []PersonExternalIdentity
}

type PersonIdentity struct {
	IdentityID, PersonID, Kind, ValueNormalized, ValueDisplay, Normalization string
	Origin, EvidenceKind, EvidenceID, Confidence, RecordedAt                 string
	ScopeKind, ScopeValue                                                    string
}

func validPersonConfidence(confidence string) bool {
	return slices.Contains([]string{"exact_identifier", "operator_asserted", "supplied_identity", "name_candidate"}, confidence)
}

func (s *People) CreatePerson(ctx context.Context, displayName, origin string) (photostore.Person, error) {
	var created photostore.Person
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		var err error
		created, err = s.CreatePersonTx(ctx, tx, displayName, origin)
		return err
	})
	if err != nil {
		return photostore.Person{}, err
	}
	return created, nil
}

func (s *People) UpdatePerson(ctx context.Context, id string, revision int64, name string) (photostore.Person, error) {
	if !photostore.ValidPersonName(name) {
		return photostore.Person{}, photostore.ErrInvalidPerson
	}
	var updated photostore.Person
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		if err := s.FenceVisiblePeopleTx(ctx, tx, id); err != nil {
			return err
		}
		if err := photostore.FencePersonTx(ctx, tx, id, revision); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE persons SET display_name=$1,display_name_folded=$2,revision=revision+1,state='curated',updated_at=$3 WHERE person_id=$4 AND revision=$5 AND state<>'retired'`, corestore.StoredString(s.PostgresSchema != "", name), corestore.StoredString(s.PostgresSchema != "", document.FoldPersonName(name)), corestore.NowRFC3339(), id, revision)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return corestore.ErrStaleRevision
		}
		return tx.QueryRowContext(ctx, `SELECT person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at FROM persons WHERE person_id=$1`, id).Scan(
			&updated.PersonID, &updated.DisplayName, &updated.DisplayNameFolded, &updated.Origin, &updated.State,
			&updated.Revision, &updated.CreatedAt, &updated.UpdatedAt)
	})
	if err != nil {
		return photostore.Person{}, err
	}
	return updated, nil
}

// RetirePerson keeps document assertions as historical operator decisions.
// They remain readable, but the retired person cannot receive new assertions.
func (s *People) RetirePerson(ctx context.Context, id string, revision int64) (photostore.Person, error) {
	var retired photostore.Person
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		var err error
		retired, err = photostore.RetirePersonTx(ctx, tx, id, revision)
		return err
	})
	if err != nil {
		return photostore.Person{}, err
	}
	return retired, nil
}

func personByIDTx(ctx context.Context, q corestore.MetadataQuerier, id string) (photostore.Person, string, error) {
	var person photostore.Person
	err := q.QueryRowContext(ctx, `SELECT person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at
		FROM persons WHERE person_id=COALESCE((SELECT surviving_person_id FROM person_aliases WHERE retired_person_id=$1),$2)
		AND state<>'retired'`, id, id).Scan(&person.PersonID, &person.DisplayName, &person.DisplayNameFolded, &person.Origin,
		&person.State, &person.Revision, &person.CreatedAt, &person.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return photostore.Person{}, "", corestore.ErrNotFound
	}
	if err != nil {
		return photostore.Person{}, "", err
	}
	reachedThrough := ""
	if person.PersonID != id {
		reachedThrough = id
	}
	return person, reachedThrough, nil
}

func (s *People) PersonByID(ctx context.Context, id string) (photostore.Person, string, error) {
	return personByIDTx(ctx, s.DB, id)
}

// Materialize the bounded matches before reading their visible identity labels.
var peopleByDisplayNameSQL = `WITH matches AS MATERIALIZED (
 SELECT persons.* FROM persons WHERE %s state<>'retired'
	AND (%s)
	ORDER BY display_name_folded,person_id LIMIT $%[3]d)
SELECT person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at,'',
	COALESCE((SELECT CASE WHEN i.kind='handle' THEN i.value_display || ' (' || i.scope_kind || ': ' || i.scope_value || ')' ELSE i.value_display END
		FROM person_identities i WHERE i.person_id=persons.person_id
		AND (i.kind IN ('email','phone') OR (i.kind='handle' AND i.scope_kind<>'' AND i.scope_value<>''))
		AND ($%[4]d=0 OR i.origin='operator' OR EXISTS(SELECT 1 FROM document_people dp
			WHERE dp.person_id=i.person_id AND dp.actor_key=i.kind || ':' || i.value_normalized
			AND dp.sensitive=0 AND ($%[5]d=0 OR ` + photostore.PersonVersionVisibleSQL("dp.content_version_id") + `)))
		ORDER BY CASE i.kind WHEN 'email' THEN 0 WHEN 'phone' THEN 1 ELSE 2 END,i.value_normalized,i.identity_id LIMIT 1),'')
 FROM matches persons ORDER BY display_name_folded,person_id`

type PersonSearchResult struct {
	photostore.Person

	IdentityLabel string
	// RecentRank is the name group's newest visible depicted evidence time
	// when ranked recent-first, and empty otherwise. Cursors carry it.
	RecentRank   string
	PhotoSummary *PersonPhotoSummary
}

type PersonPhotoSummary struct {
	HiddenCount  *int64                        `json:"hidden_count,omitzero"`
	FaceHidden   bool                          `json:"face_hidden,omitzero"`
	LibraryCount int64                         `json:"library_count"`
	Face         *photostore.PersonFacePreview `json:"face,omitzero"`
}

type PeopleSearchOptions struct {
	FaceID     string
	FaceReader processingstore.RenditionBlobReader
	// RecentFirst orders name groups by their newest visible depicted
	// evidence, then by folded name and ID. AfterRecent continues that order.
	RecentFirst  bool
	AfterRecent  string
	PhotoSummary bool
	GridRecipe   string
}

// peopleCandidatesSQL narrows the matches to a typed name prefix and, for the
// Photos page, to people with a visible depicted photo: Library photos, and
// Hidden photos too while unlocked.
func (s *People) peopleCandidatesSQL(prefix string, photosOnly, unlocked bool) (string, []any) {
	clause, args := "", []any{}
	if prefix != "" {
		// Stored names keep accents, so both sides take the matching rule here; an
		// ASCII miss skips the calls. Names holding NUL match exact letters.
		folded := textmatch.Fold(prefix)
		clause, args = `(instr(persons.display_name_folded, $1) > 0 OR length(persons.display_name_folded) <> octet_length(persons.display_name_folded))
 AND docbank_person_name_starts_with_word_v1(iif(instr(persons.display_name_folded, char(0)), persons.display_name_folded, docbank_match_text_v1(persons.display_name_folded)), iif(instr(persons.display_name_folded, char(0)), $2, $1)) AND `, []any{folded, prefix}
		if s.PostgresSchema != "" {
			start := personWordStartPostgres
			if query.PersonNameMatchesAnywhere(prefix) {
				start = ""
			}
			// The escape form holds a backslash for every non-ASCII or NUL byte.
			clause = `(position($5 in persons.display_name_folded)>0 OR position('\' in encode(persons.display_name_folded,'escape'))>0) AND CASE WHEN position('\x00'::bytea in persons.display_name_folded)=0
 THEN match_text(convert_from(persons.display_name_folded,'UTF8')) COLLATE "C" ~ ($2 || match_text($3))
 ELSE ` + fmt.Sprintf(personBytePrefixPostgres, "$4") + ` END AND `
			args = []any{[]byte(prefix), start, regexp.QuoteMeta(prefix), personWordStartPostgres + "$", []byte(folded)}
			if strings.ContainsRune(prefix, 0) {
				clause = fmt.Sprintf(personBytePrefixPostgres, "$2") + " AND "
				args = []any{[]byte(prefix), personWordStartPostgres + "$"}
			}
		}
	}
	if photosOnly {
		clause += s.personHasPhotoSQL(unlocked, "") + " AND "
	}
	return clause, args
}

// personHasPhotoSQL builds the eligible person list once. The recent walk has
// already checked its person's photo, so only namesakes need the list.
func (s *People) personHasPhotoSQL(unlocked bool, walkerAlias string) string {
	joins, where := s.personPhotoSource(unlocked)
	clause := `persons.person_id IN (SELECT assertion.person_id FROM person_document_assertions assertion
 ` + s.PeopleJoin() + ` content_versions cv ON cv.version_id=assertion.content_version_id` + joins + where + `
 AND assertion.action='assert' AND assertion.role='depicted')`
	if walkerAlias != "" {
		clause = "(persons.person_id=" + walkerAlias + ".person_id OR " + clause + ")"
	}
	return clause
}

// PeopleByDisplayName returns active people in stable folded-name order, or
// recent-first when requested. It also returns the Hidden scope the page used,
// or nil when the page doesn't depend on it.
func (s *People) PeopleByDisplayName(ctx context.Context, query, afterName, afterID string, limit int, visibleOnly bool, options PeopleSearchOptions) ([]PersonSearchResult, *photostore.PhotoHiddenState, error) {
	if !utf8.ValidString(query) || len(query) > document.MaxPersonDisplayNameBytes || limit < 1 || limit > 251 ||
		(afterName == "") != (afterID == "") || (!options.RecentFirst && options.FaceID == "" && options.AfterRecent != "") {
		return nil, nil, photostore.ErrInvalidPerson
	}
	people := []PersonSearchResult{}
	var scope *photostore.PhotoHiddenState
	err := s.WithReadTx(ctx, func(tx *sql.Tx) (err error) {
		if visibleOnly || options.PhotoSummary || options.RecentFirst || options.FaceID != "" {
			if scope, err = s.PhotoHiddenStateTx(ctx, tx); err != nil {
				return err
			}
		}
		hideLocked := scope != nil && scope.ExpiresAt == nil
		// The recent walk adds its own photo check, reusing its evidence joins.
		prefix := document.FoldPersonName(query)
		photosOnly := options.PhotoSummary && !options.RecentFirst
		// Per-person checks slow down when the people they walk have only
		// Hidden photos, so locked pages with Hidden photos use the full set.
		// Look for them only with a passcode; the scan costs every page.
		usePhotoSet := false
		if photosOnly && hideLocked && scope.Configured {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_assets WHERE hidden_at IS NOT NULL)`).Scan(&usePhotoSet); err != nil {
				return err
			}
		}
		candidates, args := s.peopleCandidatesSQL(prefix, photosOnly && usePhotoSet, !hideLocked)
		if photosOnly && !usePhotoSet {
			joins, where := s.personPhotoSource(!hideLocked)
			// Unary + keeps SQLite on the name index so it can stop after the page fills.
			indexHint := ""
			if s.PostgresSchema == "" {
				indexHint = "+"
			}
			candidates += indexHint + `persons.person_id IN (SELECT person_id FROM person_document_assertions WHERE role='depicted' AND action='assert')
 AND EXISTS (SELECT 1 FROM person_document_assertions assertion
 ` + s.PeopleJoin() + ` content_versions cv ON cv.version_id=assertion.content_version_id` + joins + where + `
 AND assertion.person_id=persons.person_id AND assertion.action='assert' AND assertion.role='depicted') AND `
		}
		// Photo eligibility already supplies visible, non-sensitive evidence.
		// Identity labels still use visibleOnly below.
		if visibleOnly && !options.PhotoSummary {
			candidates += photostore.PersonVisibleSQL("persons.person_id", len(args)+1) + " AND "
			args = append(args, 1, corestore.BoolInt(hideLocked))
		}
		if options.FaceID != "" {
			people, err = s.peopleForFaceTx(ctx, tx, options, candidates, args, afterName, afterID, limit, visibleOnly, hideLocked, prefix)
		} else if options.RecentFirst {
			people, err = s.peopleRecentTx(ctx, tx, candidates, args, afterName, afterID, options.AfterRecent, limit, visibleOnly, hideLocked, options.PhotoSummary, prefix)
		} else {
			people, err = s.peopleByDisplayNameTx(ctx, tx, candidates, args, afterName, afterID, limit, visibleOnly, hideLocked)
		}
		if err != nil {
			return err
		}
		if options.PhotoSummary {
			return s.personPhotoSummaries(ctx, tx, people, options.GridRecipe, !hideLocked)
		}
		return nil
	})
	return people, scope, err
}

func (s *People) PeopleNamePageSQL(candidates string, first int) string {
	cursor := fmt.Sprintf(`$%[1]d='' OR display_name_folded>$%[1]d OR (display_name_folded=$%[1]d AND person_id>$%[2]d)`, first, first+1)
	if s.PostgresSchema != "" {
		cursor = fmt.Sprintf(`CAST($%[1]d AS bytea)='' OR display_name_folded>$%[1]d OR (display_name_folded=$%[1]d AND person_id>$%[2]d)`, first, first+1)
	}
	return fmt.Sprintf(peopleByDisplayNameSQL, candidates, cursor, first+2, first+3, first+4)
}

// peopleByDisplayNameTx bounds the name matches before reading identity labels.
func (s *People) peopleByDisplayNameTx(ctx context.Context, tx *sql.Tx, candidates string, args []any, afterName, afterID string, limit int, visibleOnly, hideLocked bool) ([]PersonSearchResult, error) {
	query := s.PeopleNamePageSQL(candidates, len(args)+1)
	args = append(slices.Clone(args), corestore.StoredString(s.PostgresSchema != "", afterName), afterID, limit, corestore.BoolInt(visibleOnly), corestore.BoolInt(hideLocked))
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	people := []PersonSearchResult{}
	for rows.Next() {
		var person PersonSearchResult
		if err := rows.Scan(&person.PersonID, &person.DisplayName, &person.DisplayNameFolded, &person.Origin,
			&person.State, &person.Revision, &person.CreatedAt, &person.UpdatedAt, &person.RecentRank, &person.IdentityLabel); err != nil {
			return nil, err
		}
		people = append(people, person)
	}
	return people, rows.Err()
}

// personLatestPhotoSQL selects when personID's newest visible photo evidence
// was recorded, or NULL when there is none.
func (s *People) personLatestPhotoSQL(personID string, includeHidden bool) string {
	joins, where := s.personPhotoSource(includeHidden)
	return `(SELECT assertion.recorded_at FROM person_document_assertions assertion
 ` + s.PeopleJoin() + ` content_versions cv ON cv.version_id=assertion.content_version_id` + joins + where + `
 AND assertion.person_id=` + personID + ` AND assertion.role='depicted' AND assertion.action='assert'
 ORDER BY assertion.recorded_at DESC LIMIT 1)`
}

// peopleRecentTx probes each matching person's newest eligible evidence for
// typed prefixes. Empty queries probe people with depicted assertions and
// finish timestamp ties.
func (s *People) peopleRecentTx(ctx context.Context, tx *sql.Tx, candidates string, args []any, afterName, afterID, afterRecent string, limit int, visibleOnly, hideLocked, photosOnly bool, prefix string) ([]PersonSearchResult, error) {
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	walkCandidates, walkArgs := s.peopleCandidatesSQL(prefix, false, !hideLocked)
	if visibleOnly && !photosOnly {
		walkCandidates += "(persons.person_id=person.person_id OR " + photostore.PersonVisibleSQL("persons.person_id", len(walkArgs)+1) + ") AND "
		walkArgs = append(walkArgs, 1, corestore.BoolInt(hideLocked))
	}
	if photosOnly {
		walkCandidates += s.personHasPhotoSQL(!hideLocked, "person") + " AND "
	}
	query := `WITH depicted AS MATERIALIZED (
 SELECT DISTINCT person_id FROM person_document_assertions WHERE role='depicted' AND action='assert'
 ), latest AS MATERIALIZED (
 SELECT depicted.person_id, ` + s.personLatestPhotoSQL("depicted.person_id", !hideLocked) + ` recorded_at FROM depicted
 )
 SELECT persons.person_id,persons.display_name_folded,latest.recorded_at
 FROM latest
 ` + s.PeopleJoin() + ` persons person ON person.person_id=latest.person_id
 ` + s.PeopleJoin() + ` persons ON persons.display_name_folded=person.display_name_folded
 WHERE latest.recorded_at IS NOT NULL AND person.state<>'retired'
 AND ` + walkCandidates + ` persons.state<>'retired'
 ORDER BY latest.recorded_at DESC`
	var rankedSQL string
	var rankedArgs []any
	if prefix != "" {
		matches, matchArgs := s.peopleCandidatesSQL(prefix, false, !hideLocked)
		rankedSQL = `WITH own AS MATERIALIZED (
 SELECT persons.*, ` + s.personLatestPhotoSQL("persons.person_id", !hideLocked) + ` own
 FROM persons WHERE ` + matches + ` state<>'retired'),
 ranked AS (SELECT own.*,MAX(own) OVER (PARTITION BY display_name_folded) rank FROM own)
 `
		rankedArgs = matchArgs
		eligible := "rank IS NOT NULL AND "
		if photosOnly {
			eligible += "own IS NOT NULL AND "
		} else if visibleOnly {
			eligible += photostore.PersonVisibleSQL("persons.person_id", len(matchArgs)+1) + " AND "
			matchArgs = append(slices.Clone(matchArgs), 1, corestore.BoolInt(hideLocked))
		}
		first := len(matchArgs) + 1
		emptyCursor := fmt.Sprintf("$%d=''", first)
		if s.PostgresSchema != "" {
			emptyCursor = fmt.Sprintf("CAST($%d AS bytea)=''", first)
		}
		query = rankedSQL + `SELECT person_id,display_name_folded,rank FROM ranked persons WHERE ` + eligible + fmt.Sprintf(`
 (%[5]s OR rank<$%[2]d OR (rank=$%[2]d AND (display_name_folded>$%[1]d OR (display_name_folded=$%[1]d AND person_id>$%[3]d))))
 ORDER BY rank DESC,display_name_folded,person_id LIMIT $%[4]d`, first, first+1, first+2, first+3, emptyCursor)
		matchArgs = append(matchArgs, corestore.StoredString(s.PostgresSchema != "", afterName), afterRecent, afterID, limit)
		walkArgs = matchArgs
	}
	rows, err := tx.QueryContext(ctx, query, walkArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	people := []PersonSearchResult{}
	seen := map[string]bool{}
	names := map[string]bool{}
	for rows.Next() {
		var person PersonSearchResult
		if err := rows.Scan(&person.PersonID, &person.DisplayNameFolded, &person.RecentRank); err != nil {
			return nil, err
		}
		if prefix != "" {
			people = append(people, person)
			continue
		}
		if len(people) >= limit && person.RecentRank < people[limit-1].RecentRank {
			break
		}
		if seen[person.PersonID] {
			continue
		}
		seen[person.PersonID], names[person.DisplayNameFolded] = true, true
		// Mark the first (newest) rank seen even when it precedes the cursor;
		// an older assertion mustn't bring the group back into this pass.
		if afterName != "" && (person.RecentRank > afterRecent || person.RecentRank == afterRecent &&
			(person.DisplayNameFolded < afterName || person.DisplayNameFolded == afterName && person.PersonID <= afterID)) {
			continue
		}
		people = append(people, person)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	// The walk already orders ranks. Finish the boundary's ties before paging.
	slices.SortFunc(people, comparePeopleRecent)
	if len(people) > limit {
		people = people[:limit]
	}
	if len(people) > 0 {
		ids := make([]string, len(people))
		ranks := make(map[string]string, len(people))
		for i, person := range people {
			ids[i], ranks[person.PersonID] = person.PersonID, person.RecentRank
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		people, err = s.peopleByDisplayNameTx(ctx, tx, "person_id IN (SELECT value FROM "+d.ArrayValues("$1")+") AND ", []any{string(encoded)}, "", "", limit, visibleOnly, hideLocked)
		if err != nil {
			return nil, err
		}
		for i := range people {
			people[i].RecentRank = ranks[people[i].PersonID]
		}
		slices.SortFunc(people, comparePeopleRecent)
	}
	if !photosOnly && len(people) < limit {
		if prefix != "" {
			// The cursor can skip ranked groups. Exclude those groups from the
			// existing unranked tail as well as groups returned on this page.
			rankedRows, err := tx.QueryContext(ctx, rankedSQL+`SELECT DISTINCT display_name_folded FROM ranked WHERE rank IS NOT NULL`, rankedArgs...)
			if err != nil {
				return nil, err
			}
			defer func() { _ = rankedRows.Close() }()
			for rankedRows.Next() {
				var name string
				if err := rankedRows.Scan(&name); err != nil {
					return nil, err
				}
				names[name] = true
			}
			if err := errors.Join(rankedRows.Err(), rankedRows.Close()); err != nil {
				return nil, err
			}
		}
		// Exhausting the walk identifies all eligible ranked groups. The rest
		// use the name index and stop as soon as the page fills.
		unrankedNames := make([]string, 0, len(names))
		for name := range names {
			unrankedNames = append(unrankedNames, name)
		}
		encoded, err := json.Marshal(unrankedNames)
		if err != nil {
			return nil, err
		}
		if afterRecent != "" {
			afterName, afterID = "", ""
		}
		excluded := "display_name_folded NOT IN (SELECT value FROM " + d.ArrayValues(fmt.Sprintf("$%d", len(args)+1)) + ") AND "
		var excludedNames any = string(encoded)
		if s.PostgresSchema != "" {
			excluded = fmt.Sprintf("display_name_folded <> ALL($%d::bytea[]) AND ", len(args)+1)
			values := make([][]byte, len(unrankedNames))
			for i, name := range unrankedNames {
				values[i] = []byte(name)
			}
			excludedNames = values
		}
		unranked, err := s.peopleByDisplayNameTx(ctx, tx, candidates+excluded, append(slices.Clone(args), excludedNames), afterName, afterID, limit-len(people), visibleOnly, hideLocked)
		if err != nil {
			return nil, err
		}
		people = append(people, unranked...)
	}
	return people, nil
}

func comparePeopleRecent(a, b PersonSearchResult) int {
	return cmp.Or(cmp.Compare(b.RecentRank, a.RecentRank), cmp.Compare(a.DisplayNameFolded, b.DisplayNameFolded), cmp.Compare(a.PersonID, b.PersonID))
}

// visiblePersonContextKey marks browser writes, which may only change people
// the browser can list.
type visiblePersonContextKey struct{}

func WithVisiblePeopleOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, visiblePersonContextKey{}, true)
}

// visiblePersonByIDSQL is PersonVisibleSQL for the person bound as $1, with
// hideLocked as $2. Correlated EXISTS stops at the person's first assertion
// instead of collecting every person's assertions, so the browser write fence
// stays cheap in a mail-heavy vault.
var visiblePersonByIDSQL = `SELECT EXISTS(SELECT 1 FROM persons WHERE person_id=$1 AND (
 (NOT EXISTS(SELECT 1 FROM person_document_assertions a WHERE a.person_id=$1)
	AND NOT EXISTS(SELECT 1 FROM document_people p WHERE p.person_id=$1)
	AND NOT EXISTS(SELECT 1 FROM person_identities i WHERE i.person_id=$1
		AND ` + photostore.PersonDerivedExactIdentitySQL("i") + `))
 OR EXISTS(SELECT 1 FROM person_document_assertions a WHERE a.person_id=$1
	AND ` + photostore.PersonVisibleAssertionSQL("a", "$2") + `)
 OR EXISTS(SELECT 1 FROM document_people p WHERE p.person_id=$1
	AND ` + photostore.PersonVisibleActorSQL("$2") + `)))`

// FenceVisiblePeopleTx reports a person concealed from a browser write as not
// found, so a person that Hidden locking or sensitivity conceals from the list
// cannot be edited by ID. API-key writes keep their full scope.
func (s *People) FenceVisiblePeopleTx(ctx context.Context, tx *sql.Tx, ids ...string) error {
	if visible, _ := ctx.Value(visiblePersonContextKey{}).(bool); !visible {
		return nil
	}
	_, err := s.HiddenSession(ctx, tx)
	if err != nil && !errors.Is(err, photostore.ErrHiddenLocked) {
		return err
	}
	hideLocked := errors.Is(err, photostore.ErrHiddenLocked)
	for _, id := range ids {
		var found bool
		if err := tx.QueryRowContext(ctx, visiblePersonByIDSQL, id, corestore.BoolInt(hideLocked)).Scan(&found); err != nil {
			return err
		}
		if !found {
			return corestore.ErrNotFound
		}
	}
	return nil
}

func (s *People) AddPersonIdentity(ctx context.Context, personID string, revision int64, identity PersonIdentity) (PersonIdentity, error) {
	if len(identity.EvidenceKind) > document.MaxPersonEvidenceKindBytes || len(identity.EvidenceID) > document.MaxPersonEvidenceIDBytes ||
		!slices.Contains(document.PersonEvidenceKinds(), document.PersonEvidenceKind(identity.EvidenceKind)) || identity.EvidenceID == "" ||
		!photostore.ValidPersonOrigin(identity.Origin) || !validPersonConfidence(identity.Confidence) {
		return PersonIdentity{}, photostore.ErrInvalidPerson
	}
	normalized, err := document.NormalizeScopedPersonIdentity(document.PersonIdentityKind(identity.Kind), identity.ValueDisplay, identity.ScopeKind, identity.ScopeValue)
	if err != nil {
		return PersonIdentity{}, photostore.ErrInvalidPerson
	}
	id, err := corestore.NewUUIDv4()
	if err != nil {
		return PersonIdentity{}, err
	}
	identity.IdentityID, identity.PersonID = id, personID
	identity.ValueNormalized, identity.Normalization = normalized.ValueNormalized, normalized.Normalization
	identity.RecordedAt = corestore.NowRFC3339()
	err = s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		if err := photostore.FencePersonTx(ctx, tx, personID, revision); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_identities WHERE person_id=$1`, personID).Scan(&count); err != nil {
			return err
		}
		if count >= document.MaxPersonIdentitiesPerPerson {
			return photostore.ErrPersonIdentityConflict
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO person_identities(identity_id,person_id,kind,value_normalized,value_display,scope_kind,scope_value,normalization,origin,evidence_kind,evidence_id,confidence,recorded_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT DO NOTHING`, identity.IdentityID, personID, identity.Kind, identity.ValueNormalized, identity.ValueDisplay, identity.ScopeKind, identity.ScopeValue, identity.Normalization, identity.Origin, identity.EvidenceKind, corestore.StoredString(s.PostgresSchema != "", identity.EvidenceID), identity.Confidence, identity.RecordedAt)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if inserted != 1 {
			return photostore.ErrPersonIdentityConflict
		}
		if _, err := tx.ExecContext(ctx, `UPDATE persons SET revision=revision+1,updated_at=$1 WHERE person_id=$2`, corestore.NowRFC3339(), personID); err != nil {
			return err
		}
		return photostore.AdvancePersonBindingEpochTx(ctx, tx)
	})
	if err != nil {
		return PersonIdentity{}, err
	}
	return identity, nil
}

func (s *People) RemovePersonIdentity(ctx context.Context, personID, identityID string, revision int64) error {
	return s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		if err := photostore.FencePersonTx(ctx, tx, personID, revision); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM person_identities WHERE person_id=$1 AND identity_id=$2`, personID, identityID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return corestore.ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `UPDATE persons SET revision=revision+1,updated_at=$1 WHERE person_id=$2`, corestore.NowRFC3339(), personID); err != nil {
			return err
		}
		return photostore.AdvancePersonBindingEpochTx(ctx, tx)
	})
}

func personIdentitiesTx(ctx context.Context, q corestore.MetadataQuerier, personID string) ([]PersonIdentity, error) {
	rows, err := q.QueryContext(ctx, `SELECT identity_id,person_id,kind,value_normalized,value_display,normalization,origin,evidence_kind,evidence_id,confidence,recorded_at,scope_kind,scope_value FROM person_identities WHERE person_id=$1 ORDER BY kind,value_normalized,identity_id`, personID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	identities := []PersonIdentity{}
	for rows.Next() {
		var identity PersonIdentity
		if err := rows.Scan(&identity.IdentityID, &identity.PersonID, &identity.Kind, &identity.ValueNormalized, &identity.ValueDisplay, &identity.Normalization, &identity.Origin, &identity.EvidenceKind, &identity.EvidenceID, &identity.Confidence, &identity.RecordedAt, &identity.ScopeKind, &identity.ScopeValue); err != nil {
			return nil, err
		}
		identities = append(identities, identity)
	}
	return identities, rows.Err()
}

func (s *People) PersonIdentities(ctx context.Context, personID string) ([]PersonIdentity, error) {
	person, _, err := personByIDTx(ctx, s.DB, personID)
	if err != nil {
		return nil, err
	}
	return personIdentitiesTx(ctx, s.DB, person.PersonID)
}

func (s *People) PersonDetailPage(ctx context.Context, personID string, page photostore.PersonAssertionPage) (PersonDetail, error) {
	if page.Limit == 0 {
		page.Limit = 1000
	}
	if page.Limit < 1 || page.Limit > 1000 || page.After != "" && corestore.ValidateUUIDv4(page.After) != nil {
		return PersonDetail{}, photostore.ErrInvalidPerson
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return PersonDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()
	person, reachedThrough, err := personByIDTx(ctx, tx, personID)
	if err != nil {
		return PersonDetail{}, err
	}
	identities, err := personIdentitiesTx(ctx, tx, person.PersonID)
	if err != nil {
		return PersonDetail{}, err
	}
	external, err := personExternalIdentitiesTx(ctx, tx, person.PersonID)
	if err != nil {
		return PersonDetail{}, err
	}
	assertions, key, truncated, err := s.PersonFaceDetailTx(ctx, tx, person.PersonID, page)
	if err != nil {
		return PersonDetail{}, err
	}
	if err := tx.Commit(); err != nil {
		return PersonDetail{}, err
	}
	next := ""
	if truncated && len(assertions) > 0 {
		next = assertions[len(assertions)-1].AssertionID
	}
	return PersonDetail{AssertionsNextCursor: next, KeyFaceID: key, Assertions: assertions, AssertionsTruncated: truncated, Person: person, ReachedThrough: reachedThrough, Identities: identities, External: external}, nil
}

// PostgreSQL's locale-defined word classes differ from Go's Unicode letters,
// numbers and marks. Render those same ranges once, using literal code points.
var personWordStartPostgres = func() string {
	class, err := syntax.Parse(`[\pL\pN\pM]`, syntax.Perl)
	if err != nil {
		panic(err)
	}
	var pattern strings.Builder
	pattern.WriteString("(^|[^")
	for i := 0; i < len(class.Rune); i += 2 {
		pattern.WriteRune(class.Rune[i])
		if class.Rune[i] != class.Rune[i+1] {
			pattern.WriteRune('-')
			pattern.WriteRune(class.Rune[i+1])
		}
	}
	pattern.WriteString("])")
	return pattern.String()
}()

// NUL-bearing names cannot be decoded as PostgreSQL TEXT. Find exact UTF-8 byte
// occurrences and decode only the preceding rune to test the same word boundary.
// The ordinary NUL-free name path keeps its regexp; no rows are filtered in Go.
const personBytePrefixPostgres = `EXISTS (
 WITH RECURSIVE matches(at) AS (
  SELECT position($1 in persons.display_name_folded)
  UNION ALL
  SELECT at+position($1 in substring(persons.display_name_folded,at+1)) FROM matches
  WHERE at>0 AND position($1 in substring(persons.display_name_folded,at+1))>0
 ) SELECT 1 FROM matches WHERE CASE
 WHEN at<=1 THEN at=1
 WHEN get_byte(persons.display_name_folded,at-2)=0 THEN true
 ELSE convert_from(substring(persons.display_name_folded,
 at-CASE WHEN get_byte(persons.display_name_folded,at-2)<128 THEN 1
         WHEN get_byte(persons.display_name_folded,at-3) BETWEEN 192 AND 223 THEN 2
         WHEN get_byte(persons.display_name_folded,at-4) BETWEEN 224 AND 239 THEN 3
         ELSE 4 END,
 CASE WHEN get_byte(persons.display_name_folded,at-2)<128 THEN 1
      WHEN get_byte(persons.display_name_folded,at-3) BETWEEN 192 AND 223 THEN 2
      WHEN get_byte(persons.display_name_folded,at-4) BETWEEN 224 AND 239 THEN 3
      ELSE 4 END),'UTF8') COLLATE "C" ~ %s END
)`
