package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMissLogConfigDefaultsAndBounds(t *testing.T) {
	dir := privateTestConfigDir(t)
	cfg, err := Load(dir)
	require.NoError(t, err)
	require.False(t, cfg.MissLog.Enabled)
	require.Equal(t, 90, cfg.MissLog.RetentionDays)
	require.Equal(t, 5000, cfg.MissLog.MaxRecords)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[miss_log]\nenabled=false\nretention_days=0\nmax_records=0\n"), 0o600))
	cfg, err = Load(dir)
	require.NoError(t, err)
	require.Zero(t, cfg.MissLog.RetentionDays)
	require.Zero(t, cfg.MissLog.MaxRecords)

	for _, tc := range []struct {
		days, count int
		valid       bool
	}{
		{0, 0, true},
		{1, 1, true},
		{365, 100000, true},
		{-1, 1, false},
		{366, 1, false},
		{1, -1, false},
		{1, 100001, false},
	} {
		for _, enabled := range []bool{false, true} {
			c := Default()
			c.MissLog = MissLogConfig{Enabled: enabled, RetentionDays: tc.days, MaxRecords: tc.count}
			err := c.Validate()
			if tc.valid {
				require.NoError(t, err, "days=%d count=%d enabled=%t", tc.days, tc.count, enabled)
			} else {
				require.Error(t, err, "days=%d count=%d enabled=%t", tc.days, tc.count, enabled)
			}
		}
	}
}
