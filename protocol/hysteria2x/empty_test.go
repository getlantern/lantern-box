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
	"github.com/getlantern/lantern-box/protocol/hysteria2x"
)

// An empty shaping object, which sing-box's decoding drops, reaches the
// outbound as a missing spec once RestoreEmptyShaping has seen the raw
// config, so box.New builds the outbound disabled rather than unshaped.
func TestEmptyShapingDisablesOutbound(t *testing.T) {
	for extra, want := range map[string]string{
		`"shaping": {}`: "missing spec",
		`"pre_initial_junk": true, "shaping": {}`: "pre_initial_junk and shaping are exclusive",
	} {
		t.Run(extra, func(t *testing.T) {
			ctx := box.BaseContext()
			raw := []byte(fmt.Sprintf(`{"log": {"level": "panic"}, "outbounds": [{"type": "direct", "tag": "d"},
				{"type": "hysteria2x", "tag": "hy", "server": "127.0.0.1", "server_port": 443, "password": "pw", %s,
				"tls": {"enabled": true, "server_name": "example.com"}}]}`, extra))
			opts, err := json.UnmarshalExtendedContext[option.Options](ctx, raw)
			require.NoError(t, err)
			require.NoError(t, hysteria2x.RestoreEmptyShaping(raw, &opts))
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
