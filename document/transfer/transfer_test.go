package transfer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecordKeySeparatesDelimiterCollisions(t *testing.T) {
	a, err := RecordKey("account/chat_message/x", KindChatMessage, "y")
	require.NoError(t, err)
	b, err := RecordKey("account", KindChatMessage, "x/chat_message/y")
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	require.Len(t, a, 64)

	_, err = RecordKey("", KindChatMessage, "record")
	require.Error(t, err)
	_, err = RecordKey("source", "message", "record")
	require.Error(t, err)
	_, err = RecordKey(strings.Repeat("s", MaxSourceRefBytes+1), KindChatMessage, "record")
	require.Error(t, err)
}
