package docbank_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/docbank"
	"go.kenn.io/docbank/internal/processing"
)

func TestResolutionChangedErrorIsPublic(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("resolve renditions: %w", processing.ErrResolutionChanged)
	require.ErrorIs(t, err, docbank.ErrResolutionChanged)
}
