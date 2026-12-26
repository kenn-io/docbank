package vaultrecord

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTagNameValidation(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]string{
		"empty":        "",
		"invalid utf8": string([]byte{0xff}),
		"nul":          "bad\x00tag",
		"newline":      "bad\ntag",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NormalizeTagName(input)
			require.ErrorIs(t, err, ErrInvalidTag)
		})
	}
}
