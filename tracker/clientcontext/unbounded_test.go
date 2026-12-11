package clientcontext

import (
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testdata/clientinfo.json is a copy of the unbounded egress's fixture, which
// the egress decodes; marshaling must produce exactly those bytes.
func TestUnboundedCredentials_MatchesEgressFixture(t *testing.T) {
	fixture, err := os.ReadFile("testdata/clientinfo.json")
	require.NoError(t, err)
	fixture = bytes.TrimRight(fixture, "\n")

	info := ClientInfo{
		DeviceID:    "9f1c2e4a-0b7d-4c1e-8a2f-3d5e6f708192",
		Platform:    "android",
		IsPro:       true,
		CountryCode: "IR",
		Version:     "9.0.12",
	}
	creds := unboundedCredentials(func() ClientInfo { return info })
	require.NotNil(t, creds)
	user, pass := creds()
	assert.Equal(t, info.DeviceID, user)
	assert.Equal(t, string(fixture), pass)
}

func TestUnboundedCredentials_NilGetter(t *testing.T) {
	assert.Nil(t, unboundedCredentials(nil))
}

func TestUnboundedCredentials_ZeroInfo(t *testing.T) {
	creds := unboundedCredentials(func() ClientInfo { return ClientInfo{} })
	require.NotNil(t, creds)
	user, pass := creds()
	assert.Empty(t, user)
	assert.Empty(t, pass)
}
