package vaultrecord

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPhotoAuthoredConfirmationFields(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		bit   PhotoAuthoredFields
		patch PhotoAuthoredPatch
	}{
		{"rating", PhotoConfirmedRating, PhotoAuthoredPatch{Rating: new(5)}},
		{"flag", PhotoConfirmedFlag, PhotoAuthoredPatch{Flag: new("pick")}},
		{"label", PhotoConfirmedLabel, PhotoAuthoredPatch{Label: new("red")}},
		{"caption", PhotoConfirmedCaption, PhotoAuthoredPatch{Caption: new("River")}},
		{"creator", PhotoConfirmedCreator, PhotoAuthoredPatch{Creator: new("Example photographer")}},
		{"copyright", PhotoConfirmedCopyright, PhotoAuthoredPatch{Copyright: new("Example rights")}},
		{"rotation", PhotoConfirmedRotation, PhotoAuthoredPatch{Rotation: new(90)}},
		{"zero rating", PhotoConfirmedRating, PhotoAuthoredPatch{Rating: new(0)}},
		{"empty flag", PhotoConfirmedFlag, PhotoAuthoredPatch{Flag: new("")}},
		{"empty label", PhotoConfirmedLabel, PhotoAuthoredPatch{Label: new("")}},
		{"empty caption", PhotoConfirmedCaption, PhotoAuthoredPatch{Caption: new("")}},
		{"empty creator", PhotoConfirmedCreator, PhotoAuthoredPatch{Creator: new("")}},
		{"empty copyright", PhotoConfirmedCopyright, PhotoAuthoredPatch{Copyright: new("")}},
		{"zero rotation", PhotoConfirmedRotation, PhotoAuthoredPatch{Rotation: new(0)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := test.patch.Apply(PhotoAuthored{})
			require.Equal(t, test.bit, value.Confirmed)
			require.NoError(t, ValidatePhotoAuthored(value))
			value.Confirmed = 0
			if value != (PhotoAuthored{}) {
				require.ErrorIs(t, ValidatePhotoAuthored(value), ErrInvalidPhotoAsset)
			}
		})
	}
	require.ErrorIs(t, ValidatePhotoAuthored(PhotoAuthored{Confirmed: 128}), ErrInvalidPhotoAsset)
}

func TestPhotoAuthoredMultibyteTextBoundary(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("界", MaxPhotoAuthoredTextBytes/3)
	require.NoError(t, ValidatePhotoAuthored(PhotoAuthored{Confirmed: PhotoConfirmedCaption, Caption: text + "x"}))
	err := ValidatePhotoAuthored(PhotoAuthored{Confirmed: PhotoConfirmedCaption, Caption: text + "xx"})
	require.ErrorIs(t, err, ErrInvalidPhotoAsset)
	require.ErrorContains(t, err, fmt.Sprintf("caption exceeds %d UTF-8 bytes", MaxPhotoAuthoredTextBytes))
}
