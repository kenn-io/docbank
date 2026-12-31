package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/kataevidence"
	"go.kenn.io/kit/packstore"
)

func TestKataProblemClassifiesPermanentReferenceFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
		detail string
	}{
		{"invalid_reference", &kataevidence.ClientError{Code: "invalid_reference"}, 422, "invalid_kata_evidence", ""},
		{"wrong_project", &kataevidence.ClientError{Code: "wrong_project", Ref: "outside#abcd"}, 422, "invalid_kata_evidence", "outside#abcd is in a project that is not allowed for writes"},
		{"project_unavailable", &kataevidence.ClientError{Code: "project_unavailable"}, 422, "invalid_kata_evidence", ""},
		{"incompatible_schema", &kataevidence.ClientError{Code: "incompatible_api"}, 503, "kata_incompatible", "unsupported Kata API schema"},
		{"unsupported", kataevidence.ErrUnsupported, 409, "kata_evidence_unsupported", ""},
		{"unauthorized", &kataevidence.ClientError{Status: 401, Code: "http_error"}, 401, "kata_unauthorized", ""},
		{"forbidden", &kataevidence.ClientError{Status: 403, Code: "http_error"}, 403, "kata_forbidden", ""},
		{"unavailable", &kataevidence.ClientError{Status: 404, Code: "http_error"}, 404, "kata_issue_unavailable", ""},
		{"invalid_range", document.ErrInvalidCitationRange, 422, "invalid_kata_evidence", "end_rune or start_rune"},
		{"invalid_citation", document.ErrInvalidTextCitation, 422, "invalid_kata_evidence", "citation is invalid"},
		{"entry_limit", kataevidence.ErrEntryLimit, 409, "kata_evidence_limit", "issue already holds the maximum of 64 Docbank quotes"},
		{"deleted_replay", &kataevidence.ClientError{Status: 409, Code: "idempotency_deleted"}, 409, "kata_idempotency_deleted", "restore the issue or use a new idempotency key"},
		{"bad_request", &kataevidence.ClientError{Status: 400, Code: "request_failed"}, 400, "invalid_kata_evidence", "Kata rejected"},
		{"too_large", &kataevidence.ClientError{Status: 413, Code: "request_failed"}, 413, "invalid_kata_evidence", "Kata rejected"},
		{"unprocessable", &kataevidence.ClientError{Status: 422, Code: "request_failed"}, 422, "invalid_kata_evidence", "Kata rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problem, ok := errors.AsType[*Error](kataProblem(tc.err, true))
			require.True(t, ok)
			require.Equal(t, tc.status, problem.Status)
			require.Equal(t, tc.code, problem.Code)
			if tc.detail != "" {
				require.Contains(t, problem.Detail, tc.detail)
			}
			require.NotContains(t, strings.ToLower(problem.Detail), "retry")
			require.NotContains(t, problem.Detail, "--")
		})
	}
}

func TestKataProblemAdvisesRetryOnlyForWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		err    error
		code   string
		detail string
	}{
		{"failed", &kataevidence.ClientError{Status: 502, Code: "request_failed"}, "kata_request_failed", "operation failed"},
		{"unreachable", &kataevidence.ClientError{Code: "unreachable"}, "kata_request_failed", "could not be reached"},
		{"timeout", context.DeadlineExceeded, "kata_timeout", "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, writes := range []bool{true, false} {
				problem, ok := errors.AsType[*Error](kataProblem(tc.err, writes))
				require.True(t, ok)
				require.Equal(t, tc.code, problem.Code)
				require.Contains(t, problem.Detail, tc.detail)
				require.Equal(t, writes, strings.Contains(problem.Detail, "retry"), problem.Detail)
			}
		})
	}
}

func TestKataProblemKeepsLocalFailuresOutOfKata(t *testing.T) {
	t.Parallel()
	problem, ok := errors.AsType[*Error](kataProblem(errors.New("database is locked"), true))
	require.True(t, ok)
	require.Equal(t, 500, problem.Status)
	require.Equal(t, "internal", problem.Code)
	problem, ok = errors.AsType[*Error](kataProblem(packstore.ErrPhysicalMissing, true))
	require.True(t, ok)
	require.Equal(t, "content_missing", problem.Code)
}
