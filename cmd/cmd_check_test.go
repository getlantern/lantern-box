package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	lbox "github.com/getlantern/lantern-box"
)

// check, which a SIGHUP reload runs first, refuses a glamour outbound whose
// spec a box would only disable, and accepts a good one.
func TestCheckRefusesBadGlamourSpec(t *testing.T) {
	prev := globalCtx
	globalCtx = lbox.BaseContext()
	t.Cleanup(func() { globalCtx = prev })
	write := func(spec string) string {
		p := filepath.Join(t.TempDir(), "config.json")
		cfg := `{"log":{"level":"panic"},"outbounds":[{"type":"glamour","tag":"shape","spec":` + spec + `}]}`
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		return p
	}
	require.ErrorContains(t, check(write(`"{\"shaping\":1,\"rules\":[{\"on\":{\"unit\":\"quic.datagram\",\"dir\":\"out\"},\"do\":[{\"duplicate\":{}}]}]}"`)), "no tls.client_hello rules")
	require.ErrorContains(t, check(write(`""`)), "missing spec")
	// A dial field sing-box's dialer refuses fails the check too.
	require.ErrorContains(t, check(write(`"{\"shaping\":1,\"rules\":[{\"on\":{\"unit\":\"tls.client_hello\",\"dir\":\"out\"},\"do\":[{\"segment\":{\"pieces\":2}}]}]}","domain_resolver":"nowhere"`)), "domain resolver not found")
	require.NoError(t, check(write(`"{\"shaping\":1,\"rules\":[{\"on\":{\"unit\":\"tls.client_hello\",\"dir\":\"out\"},\"do\":[{\"segment\":{\"pieces\":2}}]}]}"`)))
}
