package querystore

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/docbank/internal/processingstore"
)

// TextLimitFailure is the recorded error for text over MaxExtractTextBytes,
// whether the original or only its UTF-8 conversion is too large.
var TextLimitFailure = fmt.Sprintf("text exceeds the %d-byte extraction limit", processingstore.MaxExtractTextBytes)

func HasPublishedLexicalHeadTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var published bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM rendition_lexical_heads WHERE singleton=1)
	`).Scan(&published); err != nil {
		return false, fmt.Errorf("checking published lexical authority: %w", err)
	}
	return published, nil
}
