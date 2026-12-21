//go:build with_quic

package hysteria2x_test

import (
	"context"
	"fmt"
	"testing"

	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	lbOption "github.com/getlantern/lantern-box/option"
)

const shapingSpec = `{\"shaping\":1,\"key\":{\"kdf\":\"raw\"},\"framing\":{\"stages\":[{\"header\":[{\"name\":\"salt\",\"bytes\":8,\"kind\":\"random\"}]},{\"cipher\":\"blake2b256-xor\",\"salt\":\"salt\"}]}}`

func hysteria2XConfig(extra string) []byte {
	return []byte(fmt.Sprintf(`{"log": {"level": "panic"}, "outbounds": [{"type": "direct", "tag": "d"},
		{"type": "hysteria2x", "tag": "hy", "server": "127.0.0.1", "server_port": 443, "password": "pw", %s,
		"tls": {"enabled": true, "server_name": "example.com"}}]}`, extra))
}

// A config box.New takes, decoded from real JSON, disables the outbound
// for a key without a spec and for junk with a spec.
func TestShapingRefusedThroughBoxNew(t *testing.T) {
	for extra, want := range map[string]string{
		`"shaping_key": "a2V5"`: "shaping_key without shaping",
		`"pre_initial_junk": true, "shaping": "` + shapingSpec + `", "shaping_key": "a2V5"`: "pre_initial_junk and shaping are exclusive",
	} {
		t.Run(extra, func(t *testing.T) {
			ctx := box.BaseContext()
			opts, err := json.UnmarshalExtendedContext[option.Options](ctx, hysteria2XConfig(extra))
			require.NoError(t, err)
			b, err := sbox.New(sbox.Options{Context: ctx, Options: opts})
			require.NoError(t, err)
			t.Cleanup(func() { b.Close() })
			require.NoError(t, b.Start())
			out, ok := b.Outbound().Outbound("hy")
			require.True(t, ok)
			_, err = out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
			require.ErrorContains(t, err, want)
		})
	}
}

// lantern-cloud decodes client options and encodes them again; the spec
// and key must come through.
func TestShapingSurvivesReencoding(t *testing.T) {
	ctx := box.BaseContext()
	opts, err := json.UnmarshalExtendedContext[option.Options](ctx, hysteria2XConfig(`"shaping": "`+shapingSpec+`", "shaping_key": "a2V5"`))
	require.NoError(t, err)
	encoded, err := json.MarshalContext(ctx, opts)
	require.NoError(t, err)
	again, err := json.UnmarshalExtendedContext[option.Options](ctx, encoded)
	require.NoError(t, err)
	o := again.Outbounds[1].Options.(*lbOption.Hysteria2XOutboundOptions)
	require.JSONEq(t, `{"shaping":1,"key":{"kdf":"raw"},"framing":{"stages":[{"header":[{"name":"salt","bytes":8,"kind":"random"}]},{"cipher":"blake2b256-xor","salt":"salt"}]}}`, o.Shaping)
	require.Equal(t, "a2V5", o.ShapingKey)
}
