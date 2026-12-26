package vaultrecord

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"plain", "report.pdf", "report.pdf", false},
		{"unicode nfc kept", "café.txt", "café.txt", false},
		// NFD "café" (e + combining acute) normalizes to NFC.
		{"nfd normalized", "café.txt", "café.txt", false},
		{"case preserved", "README.md", "README.md", false},
		{"empty", "", "", true},
		{"dot", ".", "", true},
		{"dotdot", "..", "", true},
		{"slash", "a/b", "", true},
		{"nul", "a\x00b", "", true},
		{"invalid UTF-8", "bad-" + string([]byte{0xff}), "", true},
		{"dotfile ok", ".bashrc", ".bashrc", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeName(tt.in)
			if tt.wantErr {
				require.ErrorIs(t, err, ErrInvalidName)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
