package glamour

import (
	"runtime"
	"testing"

	"github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/require"

	lopt "github.com/getlantern/lantern-box/option"
)

func inboundOptions(edit func(*lopt.GlamourInboundOptions)) lopt.GlamourInboundOptions {
	o := lopt.GlamourInboundOptions{
		ListenOptions: option.ListenOptions{Detour: "ss-in"},
		Spec:          testStreamSpec,
		Key:           testKey,
		StateDir:      "/var/lib/lantern-box/glamour",
		Masquerade:    lopt.GlamourMasqueradeOptions{Upstreams: []string{"192.0.2.1:8333"}, Seed: "c2VlZA=="},
	}
	if edit != nil {
		edit(&o)
	}
	return o
}

// validateInbound refuses what the inbound can't serve, without ever
// quoting the key.
func TestValidateInbound(t *testing.T) {
	prog, key, masq, err := validateInbound(inboundOptions(nil))
	require.NoError(t, err)
	require.True(t, prog.HasStream())
	require.Len(t, key, 32)
	require.NotNil(t, masq)

	for _, c := range []struct {
		edit func(*lopt.GlamourInboundOptions)
		want string
	}{
		{func(o *lopt.GlamourInboundOptions) { o.Detour = "" }, "missing detour"},
		{func(o *lopt.GlamourInboundOptions) { o.StateDir = "" }, "missing state_dir"},
		{func(o *lopt.GlamourInboundOptions) { o.Spec = "" }, "missing spec"},
		{func(o *lopt.GlamourInboundOptions) { o.Spec = "{" }, "compiling spec"},
		{func(o *lopt.GlamourInboundOptions) {
			o.Spec = `{"shaping":1,"rules":[{"on":{"unit":"tls.client_hello","dir":"out"},"do":[{"segment":{"pieces":2}}]}]}`
		}, "no stream section"},
		{func(o *lopt.GlamourInboundOptions) { o.Key = "" }, "missing key"},
		{func(o *lopt.GlamourInboundOptions) { o.Key = "secret key!" }, "not valid base64"},
		{func(o *lopt.GlamourInboundOptions) { o.Masquerade.Upstreams = nil }, "needs an upstream"},
		{func(o *lopt.GlamourInboundOptions) { o.Masquerade.Upstreams = []string{"no-port"} }, "no-port"},
		{func(o *lopt.GlamourInboundOptions) { o.Masquerade.Seed = "!!" }, "seed is not valid base64"},
		{func(o *lopt.GlamourInboundOptions) { o.Masquerade.Mark = 5 }, `for mode "transparent"`},
		{func(o *lopt.GlamourInboundOptions) {
			o.Masquerade = lopt.GlamourMasqueradeOptions{Mode: "transparent", Upstreams: []string{"192.0.2.1:8333"}}
		}, `for mode "dial"`},
		{func(o *lopt.GlamourInboundOptions) { o.Masquerade.Mode = "bounce" }, "unknown mode"},
		{func(o *lopt.GlamourInboundOptions) { o.Masquerade.Upstreams = []string{"192.0.2.1:65536"} }, "not a number in 1-65535"},
		{func(o *lopt.GlamourInboundOptions) {
			o.Masquerade.Upstreams = []string{"192.0.2.1:8333", "192.0.2.1:0"}
		}, "not a number in 1-65535"},
		{func(o *lopt.GlamourInboundOptions) { o.Masquerade.Upstreams = []string{"192.0.2.1:btc"} }, "not a number in 1-65535"},
		{func(o *lopt.GlamourInboundOptions) {
			o.Masquerade = lopt.GlamourMasqueradeOptions{Mode: "transparent", Upstream: "10.0.0.2:65536", Mark: 51}
		}, "not a number in 1-65535"},
	} {
		_, _, _, err := validateInbound(inboundOptions(c.edit))
		require.ErrorContains(t, err, c.want)
		require.NotContains(t, err.Error(), "secret")
	}
}

// A transparent masquerade takes an upstream and a mark, and needs Linux.
func TestValidateInboundTransparent(t *testing.T) {
	_, _, masq, err := validateInbound(inboundOptions(func(o *lopt.GlamourInboundOptions) {
		o.Masquerade = lopt.GlamourMasqueradeOptions{Mode: "transparent", Upstream: "10.0.0.2:8333", Mark: 51}
	}))
	if runtime.GOOS != "linux" {
		require.ErrorContains(t, err, "needs Linux")
		return
	}
	require.NoError(t, err)
	require.NotNil(t, masq)
	_, _, _, err = validateInbound(inboundOptions(func(o *lopt.GlamourInboundOptions) {
		o.Masquerade = lopt.GlamourMasqueradeOptions{Mode: "transparent", Upstream: "10.0.0.2:8333"}
	}))
	require.ErrorContains(t, err, "mark")
}
