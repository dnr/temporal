package dynamicconfig

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConvertSimplePartitionScalerSettings_PollExplorePercent(t *testing.T) {
	cfg, err := ConvertSimplePartitionScalerSettings(map[string]any{"Enabled": true})
	require.NoError(t, err)
	require.Equal(t, int32(defaultPollExplorePercent), cfg.PollExplorePercent, "defaults when not set")

	cfg, err = ConvertSimplePartitionScalerSettings(map[string]any{"Enabled": true, "PollExplorePercent": 0})
	require.NoError(t, err)
	require.Equal(t, int32(0), cfg.PollExplorePercent, "can be disabled explicitly")

	cfg, err = ConvertSimplePartitionScalerSettings(map[string]any{"PollExplorePercent": 25})
	require.NoError(t, err)
	require.Equal(t, int32(25), cfg.PollExplorePercent)

	_, err = ConvertSimplePartitionScalerSettings(map[string]any{"PollExplorePercent": -1})
	require.Error(t, err)
	_, err = ConvertSimplePartitionScalerSettings(map[string]any{"PollExplorePercent": 101})
	require.Error(t, err)
}
