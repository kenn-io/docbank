package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
)

func registerPeopleRoutes(api huma.API, d Deps, g *gate) {
	registerFaceCandidateRoutes(api, d, g)
	huma.Register(api, huma.Operation{
		OperationID: "createPerson", Method: http.MethodPost, Path: "/api/v1/people",
		Summary: "Create one canonical person", DefaultStatus: http.StatusCreated,
	}, func(ctx context.Context, in *struct{ Body CreatePersonRequest }) (*personOutput, error) {
		var out *personOutput
		err := g.mutate(ctx, func() error {
			person, err := d.Store.CreatePerson(ctx, in.Body.DisplayName, "operator")
			if err != nil {
				return FromStoreError(err)
			}
			out = &personOutput{ETag: revisionETag(person.Revision), Body: fromStorePerson(person, "")}
			return nil
		})
		return out, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "getPerson", Method: http.MethodGet, Path: "/api/v1/people/by-id/{person_id}",
		Summary: "Inspect one canonical person",
	}, func(ctx context.Context, in *struct {
		PersonID        string `path:"person_id" format:"uuid"`
		AssertionCursor string `query:"assertion_cursor" format:"uuid"`
		AssertionLimit  int    `query:"assertion_limit" default:"1000" minimum:"1" maximum:"1000"`
	}) (*personDetailOutput, error) {
		person, err := d.Store.PersonDetailPage(ctx, in.PersonID, photostore.PersonAssertionPage{After: in.AssertionCursor, Limit: in.AssertionLimit})
		if err != nil {
			return nil, FromStoreError(err)
		}
		out := fromStorePersonDetail(person)
		return &personDetailOutput{ETag: revisionETag(out.Revision), Body: out}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "renamePerson", Method: http.MethodPatch, Path: "/api/v1/people/by-id/{person_id}",
		Summary: "Rename one canonical person",
	}, func(ctx context.Context, in *struct {
		PersonID string `path:"person_id" format:"uuid"`
		IfMatch  string `header:"If-Match"`
		Body     RenamePersonRequest
	}) (*personOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var out *personOutput
		err = g.mutate(ctx, func() error {
			person, callErr := d.Store.UpdatePerson(browserPeopleScope(ctx), in.PersonID, revision, in.Body.DisplayName)
			if callErr != nil {
				return FromStoreError(callErr)
			}
			out = &personOutput{ETag: revisionETag(person.Revision), Body: fromStorePerson(person, "")}
			return nil
		})
		return out, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "retirePerson", Method: http.MethodPost, Path: "/api/v1/people/by-id/{person_id}/retire",
		Summary: "Retire one canonical person",
	}, func(ctx context.Context, in *struct {
		PersonID string `path:"person_id" format:"uuid"`
		IfMatch  string `header:"If-Match"`
	}) (*personOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var out *personOutput
		err = g.mutate(ctx, func() error {
			person, callErr := d.Store.RetirePerson(ctx, in.PersonID, revision)
			if callErr != nil {
				return FromStoreError(callErr)
			}
			out = &personOutput{ETag: revisionETag(person.Revision), Body: fromStorePerson(person, "")}
			return nil
		})
		return out, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "mergePerson", Method: http.MethodPost, Path: "/api/v1/people/by-id/{person_id}/merge",
		Summary: "Merge one person into another",
	}, func(ctx context.Context, in *struct {
		PersonID string `path:"person_id" format:"uuid"`
		IfMatch  string `header:"If-Match"`
		Body     MergePersonRequest
	}) (*personMergeOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var out *personMergeOutput
		err = g.mutate(ctx, func() error {
			receipt, callErr := d.Store.MergePersons(browserPeopleScope(ctx), in.PersonID, in.Body.AbsorbedPersonID, in.Body.OperationID, revision, in.Body.AbsorbedRevision)
			if callErr != nil {
				return FromStoreError(callErr)
			}
			if browserSessionRequest(ctx) {
				receipt.Moved = peoplestore.PersonMergeMoved{}
				receipt.AbsorbedDisplayName = ""
			}
			out = &personMergeOutput{ETag: revisionETag(receipt.SurvivorRevisionAfter), Body: fromStorePersonMergeReceipt(receipt)}
			return nil
		})
		return out, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "splitPerson", Method: http.MethodPost, Path: "/api/v1/people/by-id/{person_id}/split",
		Summary: "Split selected members into a new person",
	}, func(ctx context.Context, in *struct {
		PersonID string `path:"person_id" format:"uuid"`
		IfMatch  string `header:"If-Match"`
		Body     SplitPersonRequest
	}) (*personSplitOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var out *personSplitOutput
		err = g.mutate(ctx, func() error {
			external := make([]peoplestore.PersonExternalUID, len(in.Body.ExternalIdentities))
			for index, identity := range in.Body.ExternalIdentities {
				external[index] = peoplestore.PersonExternalUID{System: identity.System, ArchiveID: identity.ArchiveID, UID: identity.UID}
			}
			receipt, callErr := d.Store.SplitPerson(ctx, peoplestore.PersonSplitRequest{PersonID: in.PersonID, OperationID: in.Body.OperationID,
				DisplayName: in.Body.DisplayName, Revision: revision, AssertionIDs: in.Body.AssertionIDs, IdentityIDs: in.Body.IdentityIDs, AssignmentIDs: in.Body.AssignmentIDs, External: external})
			if callErr != nil {
				return FromStoreError(callErr)
			}
			body := fromStorePersonSplitReceipt(receipt)
			out = &personSplitOutput{ETag: revisionETag(body.SourceRevisionAfter), Body: body}
			return nil
		})
		return out, err
	})
}

// browserPeopleScope limits browser writes to people the browser can list.
func browserPeopleScope(ctx context.Context) context.Context {
	if browserSessionRequest(ctx) {
		return peoplestore.WithVisiblePeopleOnly(ctx)
	}
	return ctx
}
