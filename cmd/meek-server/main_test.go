package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseOptions_Defaults(t *testing.T) {
	opts, err := parseOptions(nil)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:8080", opts.listen)
	assert.Empty(t, opts.upstream, "destinations are dialed in-process unless -upstream is given")
}

func TestRun_RefusesUnfilteredUpstreamWithoutOptIn(t *testing.T) {
	// Without the refusal, run fails on the unusable -listen address instead.
	err := run([]string{"-listen", "invalid:address:0", "-upstream", "127.0.0.1:1080"})
	require.ErrorContains(t, err, "-allow-unfiltered-upstream")
}

func TestParseOptions_UnfilteredUpstreamOptIn(t *testing.T) {
	opts, err := parseOptions([]string{"-upstream", "127.0.0.1:1080", "-allow-unfiltered-upstream"})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:1080", opts.upstream)

	_, err = parseOptions([]string{"-allow-unfiltered-upstream"})
	assert.Error(t, err, "the opt-in without -upstream is a leftover")
}

func TestParseOptions_RejectsEmptyListenAddress(t *testing.T) {
	_, err := parseOptions([]string{"-listen", ""})
	assert.ErrorContains(t, err, "-listen")
}

func TestParseOptions_RejectsPositionalArguments(t *testing.T) {
	// "false" ends flag parsing, which would drop -auth-token.
	_, err := parseOptions([]string{"-debug", "false", "-auth-token", "secret"})
	assert.ErrorContains(t, err, `unexpected argument "false"`)
}
