package loadfile

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFieldCatalogResolvesAliases(t *testing.T) {
	for header, want := range map[string]string{
		"BEGBATES":       "loadfile.label.begin",
		"NATIVELINK":     "loadfile.file.native",
		"TEXTLINK":       "loadfile.file.supplied_text",
		"TEXTPRECEDENCE": "loadfile.file.supplied_text",
		"Begin Doc":      "loadfile.label.begin",
		"Sent Date/Time": "loadfile.date.sent",
		"ModifyDate":     "loadfile.date.modified",
	} {
		entry, ok := ResolveColumn(header)
		require.True(t, ok, header)
		require.Equal(t, want, entry.Canonical)
	}
	for _, key := range []string{"loadfile.date.family", "loadfile.date.sort"} {
		entry, ok := ResolveColumn(key)
		require.True(t, ok)
		require.Empty(t, entry.DateKind)
		require.False(t, entry.Primary)
	}
}
