package main

import (
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfirmPromptNeedsAnAnswer(t *testing.T) {
	for _, test := range []struct {
		name, input string
		want        bool
		wantErr     string
	}{
		{name: "yes", input: "y\n", want: true},
		{name: "yes without a newline", input: "yes", want: true},
		{name: "no", input: "n\n"},
		{name: "enter declines", input: "\n"},
		{name: "input ends without an answer", wantErr: "pass --yes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			cmd.SetIn(strings.NewReader(test.input))
			got, err := confirmPrompt(cmd, io.Discard, "install?")
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}
