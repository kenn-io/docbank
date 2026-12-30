package peoplestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
)

const (
	factsStateNone    = "none"
	factsStatePending = "pending"
	factsStateFailed  = "failed"
)

// DocumentDateFacts is a version and its current derived events, read together.
type DocumentDateFacts struct {
	Version corestore.ContentVersion
	State   string
	View    DocumentEventView
}

func (s *People) DocumentDateFacts(ctx context.Context, versionID string) (DocumentDateFacts, error) {
	var facts DocumentDateFacts
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		version, _, err := s.factsVersionTx(ctx, tx, versionID)
		if err != nil {
			return err
		}
		state, err := s.freshEventStateInTx(ctx, tx, versionID)
		if err != nil {
			return err
		}
		facts = DocumentDateFacts{Version: version, State: state}
		if state == "published" {
			facts.View, err = s.documentEventsForVersionTx(ctx, tx, version)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return DocumentDateFacts{}, err
	}
	return facts, nil
}

// freshEventStateInTx checks the current input epoch in the caller's snapshot.
func (s *People) freshEventStateInTx(ctx context.Context, tx *sql.Tx, versionID string) (string, error) {
	state, err := querystore.EffectiveDocumentEventState(ctx, tx, querystore.DocumentEventsDeriverFingerprint)
	if err != nil {
		return "", err
	}
	// SQLite binds $n parameters in first-appearance order; keep it aligned with PostgreSQL.
	var attempt, head, fresh, failed bool
	err = tx.QueryRowContext(ctx, `SELECT a.content_version_id IS NOT NULL,h.content_version_id IS NOT NULL,
 COALESCE(`+querystore.DocumentEventFreshIndexedSQL("a", "d", "h", "g", "$1", "$2", "$3")+`,false),
 COALESCE(a.input_epoch=$1 AND a.input_revision=COALESCE(d.revision,0) AND a.state IN ('failed','unavailable'),false)
 FROM content_versions cv LEFT JOIN document_event_dirty d ON d.content_version_id=cv.version_id
 LEFT JOIN document_event_attempts a ON a.content_version_id=cv.version_id
 LEFT JOIN document_event_heads h ON h.content_version_id=cv.version_id
 LEFT JOIN document_event_generations g ON g.generation_id=h.generation_id WHERE cv.version_id=$4`, state.InputEpoch, state.ContractVersion, state.DeriverFingerprint, versionID).Scan(&attempt, &head, &fresh, &failed)
	if err != nil {
		return "", fmt.Errorf("reading date state: %w", err)
	}
	if fresh {
		return "published", nil
	}
	if failed {
		return factsStateFailed, nil
	}
	if !attempt && !head {
		return factsStateNone, nil
	}
	return factsStatePending, nil
}

// DocumentPeopleFacts is an attribution snapshot with version-scoped evidence.
type DocumentPeopleFacts struct {
	Version    corestore.ContentVersion
	State      string
	Edges      []document.DocumentPersonEdgeV1
	Assertions []photostore.PersonDocumentAssertion
	Unresolved []UnresolvedPersonOccurrence
	Persons    map[string]FactPerson
}

// UnresolvedPersonOccurrence groups the available matches for a single source claim.
type UnresolvedPersonOccurrence struct {
	photostore.PersonCandidateOccurrence

	ActorKey, Label string
	CandidateIDs    []string
}

type peopleFactOccurrence struct {
	actorKey string
	evidence photostore.PersonCandidateOccurrence
}

type FactPerson struct {
	Person   photostore.Person
	External []PersonExternalIdentity
	Visible  bool
}

func (s *People) DocumentPeopleFacts(ctx context.Context, versionID string, safe bool) (DocumentPeopleFacts, error) {
	var facts DocumentPeopleFacts
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		version, hideLocked, err := s.factsVersionTx(ctx, tx, versionID)
		if err != nil {
			return err
		}
		facts = DocumentPeopleFacts{Version: version, Edges: []document.DocumentPersonEdgeV1{}, Assertions: []photostore.PersonDocumentAssertion{}, Unresolved: []UnresolvedPersonOccurrence{}, Persons: map[string]FactPerson{}}
		eventState, err := s.freshEventStateInTx(ctx, tx, versionID)
		if err != nil {
			return err
		}
		facts.State = eventState
		var generationID string
		resolved := make(map[peopleFactOccurrence]bool)
		assigned := make(map[string]bool)
		if eventState == "published" {
			edges, head, headErr := documentPeopleForVersionTx(ctx, tx, versionID, document.PersonResolverFingerprint())
			switch {
			case headErr != nil && !errors.Is(headErr, corestore.ErrNotFound):
				return headErr
			case headErr == nil && (head.State == DocumentPeopleStateFailed || head.State == DocumentPeopleStateUnavailable):
				facts.State = factsStateFailed
			case headErr == nil && head.State == DocumentPeopleStatePublished && head.GenerationID != "":
				generationID = head.EventGenerationID
				for _, edge := range edges {
					resolved[peopleFactOccurrence{edge.ActorKey, photostore.PersonCandidateOccurrence{ContentVersionID: versionID, Role: edge.Role, EvidenceKind: edge.EvidenceKind, EvidenceID: edge.EvidenceID}}] = true
					if edge.EvidenceKind == "operator_assertion" {
						assigned[edge.EvidenceID] = true
					}
				}
				facts.Edges = edges
				if safe {
					facts.Edges = slices.DeleteFunc(facts.Edges, func(e document.DocumentPersonEdgeV1) bool { return e.Sensitive || e.Role == "blind_copy" })
				}
			default:
				facts.State = factsStatePending
			}
		}
		// Assertions are independent operator evidence.
		facts.Assertions, err = documentPersonAssertionsTx(ctx, tx, versionID)
		if err != nil {
			return err
		}
		if safe {
			facts.Assertions = slices.DeleteFunc(facts.Assertions, func(a photostore.PersonDocumentAssertion) bool { return a.Role == "blind_copy" })
		}
		if generationID != "" {
			facts.Unresolved, err = s.unresolvedPeopleFactsTx(ctx, tx, versionID, generationID, safe, resolved, assigned, facts.Assertions)
			if err != nil {
				return err
			}
		}
		ids := map[string]bool{}
		for _, e := range facts.Edges {
			ids[e.PersonID] = true
		}
		for _, a := range facts.Assertions {
			ids[a.PersonID] = true
		}
		for id := range ids {
			person, _, err := personByIDTx(ctx, tx, id)
			if errors.Is(err, corestore.ErrNotFound) {
				// Retired persons remain the owners of historical assertions.
				err = tx.QueryRowContext(ctx, `SELECT person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at FROM persons WHERE person_id=$1 AND state='retired'`, id).Scan(&person.PersonID, &person.DisplayName, &person.DisplayNameFolded, &person.Origin, &person.State, &person.Revision, &person.CreatedAt, &person.UpdatedAt)
				if errors.Is(err, sql.ErrNoRows) {
					return ErrDocumentPeopleCorrupt
				}
			}
			if err != nil {
				return err
			}
			fp := FactPerson{Person: person, Visible: true, External: []PersonExternalIdentity{}}
			if safe && person.State == "provisional" {
				if err := tx.QueryRowContext(ctx, visiblePersonByIDSQL, person.PersonID, corestore.BoolInt(hideLocked)).Scan(&fp.Visible); err != nil {
					return err
				}
			}
			identities, err := personExternalIdentitiesTx(ctx, tx, person.PersonID)
			if err != nil {
				return err
			}
			for _, identity := range identities {
				if identity.UIDState == "current" {
					fp.External = append(fp.External, identity)
				}
			}
			facts.Persons[id] = fp
		}
		return nil
	})
	if err != nil {
		return DocumentPeopleFacts{}, err
	}
	return facts, nil
}

// unresolvedPeopleFactsTx reads the same actor projection as the resolver. A
// single exact binding is resolved or suppressed, even if old suggestions remain.
func (s *People) unresolvedPeopleFactsTx(ctx context.Context, tx *sql.Tx, versionID, generationID string, safe bool,
	resolved map[peopleFactOccurrence]bool, assigned map[string]bool, assertions []photostore.PersonDocumentAssertion,
) ([]UnresolvedPersonOccurrence, error) {
	actors, err := documentEventActorClaimsTx(ctx, tx, generationID)
	if err != nil {
		return nil, err
	}
	type occurrenceInfo struct {
		label             string
		sensitive, linked bool
		candidateIDs      []string
	}
	evidence := make(map[peopleFactOccurrence]occurrenceInfo)
	var order []peopleFactOccurrence
	var keys []string
	for _, actor := range actors {
		o := photostore.PersonCandidateOccurrence{ContentVersionID: versionID, Role: actor.Role, EvidenceKind: actor.EvidenceKind, EvidenceID: actor.EvidenceID}
		key := peopleFactOccurrence{actor.ActorKey, o}
		if resolved[key] {
			continue
		}
		info, exists := evidence[key]
		if !exists {
			order = append(order, key)
			keys = append(keys, actor.ActorKey)
			info.label = actor.DisplayLabel()
		}
		info.sensitive = info.sensitive || actor.Sensitive || actor.Role == "blind_copy"
		evidence[key] = info
	}

	candidates, err := s.PeopleCandidatesForVersion(ctx, tx, versionID, keys)
	if err != nil {
		return nil, err
	}
	type personRole struct{ person, role string }
	effective := make(map[personRole]bool, len(assertions))
	for _, a := range assertions {
		effective[personRole{a.PersonID, a.Role}] = a.Action == "suppress" || assigned[a.AssertionID]
	}
	for _, candidate := range candidates {
		for _, occurrence := range candidate.Occurrences {
			key := peopleFactOccurrence{candidate.ActorKey, occurrence}
			info, exists := evidence[key]
			if !exists || safe && info.sensitive {
				continue
			}
			switch candidate.State {
			case photostore.PersonCandidateStateOpen:
				info.candidateIDs = append(info.candidateIDs, candidate.CandidateID)
			case "linked":
				// Old decisions identify an owner and role, but carry no assertion ID.
				// A split can move the assertion without proving how the label was linked.
				info.linked = info.linked || effective[personRole{candidate.DecidedPersonID, occurrence.Role}]
			}
			evidence[key] = info
		}
	}

	unresolved := []UnresolvedPersonOccurrence{}
	boundActors := make(map[string]bool)
	for _, key := range order {
		info := evidence[key]
		if safe && info.sensitive || info.linked {
			continue
		}
		if !strings.HasPrefix(key.actorKey, "name_alias:") && document.ValidPersonIdentityText(key.actorKey) {
			bound, seen := boundActors[key.actorKey]
			if !seen {
				people, err := peopleBoundToActorKeyTx(ctx, tx, key.actorKey)
				if err != nil {
					return nil, err
				}
				bound = len(people) == 1
				boundActors[key.actorKey] = bound
			}
			if bound {
				continue
			}
		}
		unresolved = append(unresolved, UnresolvedPersonOccurrence{
			PersonCandidateOccurrence: key.evidence, ActorKey: key.actorKey, Label: info.label, CandidateIDs: info.candidateIDs,
		})
	}
	return unresolved, nil
}

// factsVersionTx reads the version and applies the caller's Hidden session once.
func (s *People) factsVersionTx(ctx context.Context, tx *sql.Tx, versionID string) (corestore.ContentVersion, bool, error) {
	version, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx, `SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID))
	if err != nil {
		return corestore.ContentVersion{}, false, err
	}
	_, err = s.HiddenSession(ctx, tx)
	if err == nil {
		return version, false, nil
	}
	if !errors.Is(err, photostore.ErrHiddenLocked) {
		return corestore.ContentVersion{}, false, err
	}
	var allowed bool
	if err := tx.QueryRowContext(ctx, `SELECT `+photostore.PersonVersionVisibleSQL("$1"), versionID).Scan(&allowed); err != nil {
		return corestore.ContentVersion{}, false, err
	}
	if !allowed {
		return corestore.ContentVersion{}, false, corestore.ErrNotFound
	}
	return version, true, nil
}
