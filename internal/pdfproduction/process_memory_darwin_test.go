package pdfproduction

import (
	"errors"
	"os"
	"testing"

	"github.com/ebitengine/purego"
	"github.com/stretchr/testify/require"
)

func TestRSSAdmissionUsesPhysicalFootprint(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resident  uint64
		footprint uint64
		refused   bool
	}{
		{name: "returned pages stay resident", resident: 4096, footprint: 512},
		{name: "compressed pages still count", resident: 512, footprint: 2048, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observedPID, observedFlavor int32
			// Supply the OS response at the C boundary. The independent buffer
			// uses the sys/resource.h offsets: resident size at byte 64 and
			// physical footprint at byte 72 in the 160-byte rusage_info_v2.
			callback := purego.NewCallback(func(pid, flavor int32, usage *[20]uint64) int32 {
				observedPID, observedFlavor = pid, flavor
				*usage = [20]uint64{8: tc.resident, 9: tc.footprint}
				return 0
			})
			previous := procPidRusage
			t.Cleanup(func() { procPidRusage = previous })
			procPidRusage = func() (uintptr, error) { return callback, nil }

			measured, err := readProcessRSS(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.footprint, measured)
			require.EqualValues(t, os.Getpid(), observedPID)
			require.Equal(t, int32(2), observedFlavor)

			err = admitRSS(t.Context(), 1024, readProcessRSS)
			if tc.refused {
				cause, ok := errors.AsType[*RSSLimitError](err)
				require.True(t, ok, "%v", err)
				require.Equal(t, uint64(2048), cause.ObservedBytes)
				require.Equal(t, int64(1024), cause.LimitBytes)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
