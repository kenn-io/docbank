package scanfixture

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMeasureLabelsSkippedInputs(t *testing.T) {
	for _, input := range []Fixture{
		{Name: "image", MediaType: "image/png"},
		{Name: "oversized", MediaType: mediaTypePDF, Generated: true},
	} {
		require.NotEmpty(t, Measure(t.Context(), input, 128<<20).Skipped, input.Name)
	}
}

func TestMeasureUsesTheSourceBoundForStreamLimits(t *testing.T) {
	input := Fixture{
		Name: "bounded", MediaType: mediaTypePDF,
		Bytes: textPDF(1, "Synthetic text that exceeds a small configured stream bound."),
	}
	got := Measure(t.Context(), input, 16)
	withRoom := Measure(t.Context(), input, 128<<20)
	require.Equal(t, int64(1), got.Pages)
	require.NotEmpty(t, got.InspectError)
	require.Empty(t, withRoom.InspectError)
}

func TestMeasureBoundsJPEGStreamsWithoutCallingThemScans(t *testing.T) {
	var input Fixture
	for _, fixture := range Corpus() {
		if fixture.Name == "image-only" {
			input = fixture
		}
	}
	require.NotEmpty(t, input.Bytes)
	got := Measure(t.Context(), input, 128<<20)
	require.Equal(t, int64(3), got.Pages)
	require.False(t, got.Unbounded)
	require.Empty(t, got.InspectError)
	// Three 8×8 RGB JPEGs: each 597-byte codestream exceeds its 192-byte raster.
	require.Equal(t, int64(597), got.Inspect.MaxEntryBytes)
	require.Equal(t, int64(576), got.Inspect.ImageRasterBytes)
}
