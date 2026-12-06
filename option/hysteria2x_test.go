package option

import (
	"testing"

	"github.com/sagernet/sing/common/json"
	"github.com/stretchr/testify/require"
)

// Options are written out and read back on their way to a client, so what
// they say has to survive the trip.
func TestHysteria2XOptionsRoundTrip(t *testing.T) {
	for _, raw := range []string{
		`{"pre_initial_junk":true}`,
		`{"pre_initial_junk":false}`,
		`{"pre_initial_junk":{"count":3,"min":100,"max":300}}`,
		`{"initial_layout":"padded_split"}`,
		`{"initial_layout":{"frames":[{"crypto":true}],"from_a_newer_client":1}}`,
	} {
		var first, second struct {
			PreInitialJunk *PreInitialJunk `json:"pre_initial_junk,omitempty"`
			InitialLayout  *InitialLayout  `json:"initial_layout,omitempty"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &first), raw)
		out, err := json.Marshal(first)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(out, &second), raw)
		require.Equal(t, first, second, raw)
	}

	// Junk turned off by its count stays off: an object without a count means
	// one datagram.
	var off, back PreInitialJunk
	require.NoError(t, json.Unmarshal([]byte(`{"count":0,"min":100,"max":300}`), &off))
	require.Zero(t, off.Count)
	out, err := json.Marshal(off)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(out, &back))
	require.Zero(t, back.Count)

	// A layout with a field this build doesn't know loads, and is refused only
	// when it is to be applied.
	var layout InitialLayout
	require.NoError(t, json.Unmarshal([]byte(`{"frames":[{"crypto":true}],"from_a_newer_client":1}`), &layout))
	_, err = layout.Strategy()
	require.Error(t, err)
	// A layout written in JSON only this loader takes, a trailing comma here,
	// is applied like any other.
	var options Hysteria2XOutboundOptions
	require.NoError(t, json.Unmarshal([]byte(`{"initial_layout": {"frames": [{"crypto": {"type_size": 2}},], }}`), &options))
	_, err = options.InitialLayout.Strategy()
	require.NoError(t, err)
	require.JSONEq(t, `{"frames": [{"crypto": {"type_size": 2}}]}`, string(options.InitialLayout.Raw))
	_, err = json.Marshal(options)
	require.NoError(t, err)

	require.NoError(t, json.Unmarshal([]byte(`"long_frame_type"`), &layout))
	_, err = layout.Strategy()
	require.NoError(t, err)
}
