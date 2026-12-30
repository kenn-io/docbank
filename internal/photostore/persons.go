package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

var ErrPersonIdentityConflict = errors.New("person identity conflict")

var ErrPersonRetired = errors.New("person is retired")

var ErrInvalidPerson = errors.New("invalid person")

const PersonStateRetired = "retired"

type Person struct {
	PersonID, DisplayName, DisplayNameFolded, Origin, State string
	Revision                                                int64
	CreatedAt, UpdatedAt                                    string
}

func ValidPersonName(name string) bool {
	return utf8.ValidString(name) && strings.TrimSpace(name) != "" && len(name) <= document.MaxPersonDisplayNameBytes
}

func ValidPersonOrigin(origin string) bool {
	return slices.Contains([]string{"operator", "derived", "transfer"}, origin)
}

func (s *Photos) CreatePersonTx(ctx context.Context, tx *sql.Tx, displayName, origin string) (Person, error) {
	id, err := corestore.NewUUIDv4()
	if err != nil {
		return Person{}, err
	}
	return s.createPersonWithIDTx(ctx, tx, id, displayName, origin)
}

func (s *Photos) createPersonWithIDTx(ctx context.Context, tx *sql.Tx, id, displayName, origin string) (Person, error) {
	if !ValidPersonName(displayName) || !ValidPersonOrigin(origin) {
		return Person{}, ErrInvalidPerson
	}
	var retired bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_aliases WHERE retired_person_id=$1)`, id).Scan(&retired); err != nil {
		return Person{}, err
	}
	if retired {
		return Person{}, corestore.ErrNotFound
	}
	state := "provisional"
	if origin == "operator" {
		state = "curated"
	}
	now := corestore.NowRFC3339()
	if _, err := tx.ExecContext(ctx, `INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, id, corestore.StoredString(s.PostgresSchema != "", displayName), corestore.StoredString(s.PostgresSchema != "", document.FoldPersonName(displayName)), origin, state, now, now); err != nil {
		return Person{}, err
	}
	var created Person
	err := tx.QueryRowContext(ctx, `SELECT person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at FROM persons WHERE person_id=$1`, id).Scan(
		&created.PersonID, &created.DisplayName, &created.DisplayNameFolded, &created.Origin, &created.State,
		&created.Revision, &created.CreatedAt, &created.UpdatedAt)
	return created, err
}

func RetirePersonTx(ctx context.Context, tx *sql.Tx, id string, revision int64) (Person, error) {
	var retired Person
	if err := FencePersonTx(ctx, tx, id, revision); err != nil {
		return Person{}, err
	}
	now := corestore.NowRFC3339()
	result, err := tx.ExecContext(ctx, `UPDATE persons SET state='retired',revision=revision+1,updated_at=$1 WHERE person_id=$2 AND revision=$3 AND state<>'retired'`, now, id, revision)
	if err != nil {
		return Person{}, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return Person{}, err
	}
	if count != 1 {
		return Person{}, corestore.ErrStaleRevision
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_aliases SET surviving_person_id=NULL,reason='deleted',retired_at=$1 WHERE surviving_person_id=$2`, now, id); err != nil {
		return Person{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_aliases(retired_person_id,surviving_person_id,reason,retired_at) VALUES($1,NULL,'deleted',$2)`, id, now); err != nil {
		return Person{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE custodian_assignments SET person_id=NULL,revision=revision+1 WHERE person_id=$1 AND retired_at IS NULL`, id); err != nil {
		return Person{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_match_candidates SET state='superseded',revision=revision+1 WHERE suggested_person_id=$1 AND state='open'`, id); err != nil {
		return Person{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at FROM persons WHERE person_id=$1`, id).Scan(
		&retired.PersonID, &retired.DisplayName, &retired.DisplayNameFolded, &retired.Origin, &retired.State,
		&retired.Revision, &retired.CreatedAt, &retired.UpdatedAt); err != nil {
		return Person{}, err
	}
	if err := AdvancePersonBindingEpochTx(ctx, tx); err != nil {
		return Person{}, err
	}
	return retired, nil
}

func ResolvePersonIDTx(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	var survivor sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT surviving_person_id FROM person_aliases WHERE retired_person_id=$1`, id).Scan(&survivor)
	if err == nil {
		if !survivor.Valid || survivor.String == "" {
			return "", corestore.ErrNotFound
		}
		id = survivor.String
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM persons WHERE person_id=$1)`, id).Scan(&exists); err != nil {
		return "", err
	}
	if !exists {
		return "", corestore.ErrNotFound
	}
	return id, nil
}

func PersonVisibleAssertionSQL(alias, hideLocked string) string {
	return alias + `.role<>'blind_copy' AND (` + hideLocked + `=0 OR ` + PersonVersionVisibleSQL(alias+".content_version_id") + `)`
}

func PersonVisibleActorSQL(hideLocked string) string {
	return `p.sensitive=0 AND (` + hideLocked + `=0 OR ` + PersonVersionVisibleSQL("p.content_version_id") + `)`
}

func PersonDerivedExactIdentitySQL(alias string) string {
	return alias + `.origin='derived' AND ` + alias + `.confidence='exact_identifier'`
}

// PersonVisibleSQL is the browser's person visibility rule for a page of
// people. It binds visibleOnly, then hideLocked. Its correlated
// subqueries use the person index. visiblePersonByIDSQL applies the same rule
// to one person.
func PersonVisibleSQL(person string, first int) string {
	visible, locked := fmt.Sprintf("$%d", first), fmt.Sprintf("$%d", first+1)
	return `(` + visible + `=0 OR (NOT EXISTS(SELECT 1 FROM person_document_assertions a WHERE a.person_id=` + person + `)
		AND NOT EXISTS(SELECT 1 FROM document_people p WHERE p.person_id=` + person + `)
		AND NOT EXISTS(SELECT 1 FROM person_identities i WHERE i.person_id=` + person + `
			AND ` + PersonDerivedExactIdentitySQL("i") + `)) OR EXISTS(
		SELECT 1 FROM person_document_assertions a
		WHERE a.person_id=` + person + ` AND ` + PersonVisibleAssertionSQL("a", locked) + `) OR EXISTS(
		SELECT 1 FROM document_people p WHERE p.person_id=` + person + `
		AND ` + PersonVisibleActorSQL(locked) + `))`
}

type PersonAssertionPage struct {
	After string
	Limit int
}

func FencePersonTx(ctx context.Context, tx *sql.Tx, personID string, revision int64) error {
	var state string
	var current int64
	err := tx.QueryRowContext(ctx, `SELECT state,revision FROM persons WHERE person_id=$1`, personID).Scan(&state, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return corestore.ErrNotFound
	}
	if err != nil {
		return err
	}
	if state == "retired" {
		return ErrPersonRetired
	}
	if current != revision {
		return corestore.ErrStaleRevision
	}
	return nil
}

// AdvancePersonBindingEpochTx makes every version's derived people stale. Use it only for edits
// that can change any document, such as identities, custodians, merges, and retirement.
// A new person links to nothing yet, a rename changes no link, and a document assertion
// changes one version: use InvalidateDocumentPeopleForVersionsTx for that.
func AdvancePersonBindingEpochTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE document_people_state SET binding_epoch=binding_epoch+1,updated_at=$1 WHERE singleton=1`, corestore.NowRFC3339())
	return err
}

func (s *Photos) PeopleJoin() string {
	return OrderedSQLiteJoin(s.PostgresSchema != "")
}

func OrderedSQLiteJoin(postgres bool) string {
	if postgres {
		return "JOIN"
	}
	return "CROSS JOIN"
}
