//go:build with_quic

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	lbox "github.com/getlantern/lantern-box"
)

// check refuses a hysteria2x outbound whose shaping a box would only
// disable, and accepts pre_initial_junk and a client_only spec.
func TestCheckRefusesBadHysteria2XShaping(t *testing.T) {
	prev := globalCtx
	globalCtx = lbox.BaseContext()
	t.Cleanup(func() { globalCtx = prev })
	write := func(extra string) string {
		p := filepath.Join(t.TempDir(), "config.json")
		cfg := `{"log":{"level":"panic"},"outbounds":[{"type":"hysteria2x","tag":"hy","server":"127.0.0.1","server_port":443,
			"password":"pw","tls":{"enabled":true,"server_name":"example.com"},` + extra + `}]}`
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		return p
	}
	split := `"{\"shaping\":1,\"initial\":{\"crypto\":{\"pieces\":2}}}"`
	salamander := `"{\"shaping\":1,\"key\":{\"kdf\":\"raw\"},\"framing\":{\"stages\":[{\"header\":[{\"name\":\"salt\",\"bytes\":8,\"kind\":\"random\"}]},{\"cipher\":\"blake2b256-xor\",\"salt\":\"salt\"}]}}"`
	require.NoError(t, check(write(`"pre_initial_junk":true`)))
	require.NoError(t, check(write(`"shaping":`+split)))
	require.NoError(t, check(write(`"shaping":`+salamander+`,"shaping_key":"a2V5"`)))
	require.NoError(t, check(write(`"shaping":""`)))
	require.ErrorContains(t, check(write(`"shaping":`+salamander)), "outbound hy: glamour: spec needs a key")
	require.ErrorContains(t, check(write(`"shaping_key":"a2V5"`)), "outbound hy: shaping_key without shaping")
	require.ErrorContains(t, check(write(`"pre_initial_junk":true,"shaping":`+split)),
		"outbound hy: pre_initial_junk and shaping are exclusive")
	require.ErrorContains(t, check(write(`"shaping":"{\"shaping\":1,\"initial\":{\"header\":{\"reserved_bits\":3}}}"`)),
		"outbound hy: spec class engine")
	require.ErrorContains(t, check(write(`"shaping":"{\"shaping\":1,"`)), "outbound hy: compiling spec")
}
