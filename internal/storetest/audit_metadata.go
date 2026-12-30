package storetest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
)

const TestAuditScopeID = "66666666-6666-4666-8666-666666666666"

const TestAuditOperationID = "77777777-7777-4777-8777-777777777777"

const testAuditLineageID = "88888888-8888-4888-8888-888888888888"

const TestAuditTimestamp = "2026-07-17T12:34:56.123456789Z"

// AuditProjects seeds the standard synthetic tree and enrolls /Projects in
// auditing.
func AuditProjects(t *testing.T, s *store.Store) corestore.Node {
	t.Helper()
	SeedMetadataRoundTrip(t, s)
	projects := MustNodeAt(t, s, "/Projects")
	SeedInitialAuditAuthority(t, s, projects.ID)
	return projects
}

func SeedInitialAuditAuthority(t *testing.T, s *store.Store, targetNodeID int64) {
	t.Helper()
	result, err := s.InitializeAuditAuthorityWithInput(context.Background(), auditstore.InitialAuditEnrollmentInput{
		TargetNodeID: targetNodeID,
		ScopeID:      TestAuditScopeID,
		OperationID:  TestAuditOperationID,
		LineageID:    testAuditLineageID,
		RecordedAt:   TestAuditTimestamp,
		Origin:       "cli",
	})
	require.NoError(t, err)
	require.NotEmpty(t, result.BaselineDigest)
}
