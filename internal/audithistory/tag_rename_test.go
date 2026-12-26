package audithistory

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuditedTagDefinitionReplayRejectsOmittedScopeFanout(t *testing.T) {
	t.Parallel()
	candidates := []replayedAuditedTagCandidate{
		{nodeID: 10, scopeID: "11111111-1111-4111-8111-111111111111"},
		{nodeID: 20, scopeID: "22222222-2222-4222-8222-222222222222"},
	}
	err := requireAuditedTagScopeFanout(
		"rename", []string{"11111111-1111-4111-8111-111111111111"}, candidates,
	)
	require.ErrorContains(t, err, "scope chains do not match assigned audited nodes")
}
