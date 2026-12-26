package processingplan

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

func TestWriteProcessingPlanReportsIneligibleSource(t *testing.T) {
	for _, reason := range []string{"", "unbounded_media_family"} {
		t.Run("reason="+reason, func(t *testing.T) {
			var out bytes.Buffer
			require.NoError(t, Write(&out, api.ProcessingPlan{RenditionIneligibleReason: reason}, "id:42"))
			if reason == "" {
				require.NotContains(t, out.String(), "ineligible:")
				return
			}
			require.Regexp(t, `(?m)^ineligible:\s+unbounded_media_family$`, out.String())
		})
	}
}
