//go:build unix

package home

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unusedUserID is far above the IDs that systems give to real accounts.
const unusedUserID = "2147480001"

func TestUserHomeWithoutAnAccount(t *testing.T) {
	for _, tc := range []struct {
		name, home string
		wantErr    bool
	}{
		{name: "uses HOME", home: "/srv/reader"},
		{name: "refuses a missing HOME", home: "", wantErr: true},
		{name: "refuses a relative HOME", home: "reader", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", tc.home)
			got, err := userHome(unusedUserID)
			if tc.wantErr {
				require.ErrorContains(t, err, "set HOME or DOCBANK_LOCK_DIR")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.home, got)
		})
	}
}

// Processes of one user must share their locks whatever HOME each one has.
func TestUserHomeOfAnAccountIgnoresHOME(t *testing.T) {
	t.Setenv("HOME", "/srv/reader")
	got, err := userHome("0")
	require.NoError(t, err)
	assert.NotEqual(t, "/srv/reader", got)
}
