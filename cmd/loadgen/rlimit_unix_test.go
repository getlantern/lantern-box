//go:build linux || darwin

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRaiseFileLimitRaisesTheSoftLimitToItsCeiling(t *testing.T) {
	var original unix.Rlimit
	require.NoError(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &original))
	t.Cleanup(func() { _ = unix.Setrlimit(unix.RLIMIT_NOFILE, &original) })
	ceiling := fileLimitCeiling(original.Max)
	// The hard limit itself where it is finite; macOS reports an infinite
	// one and takes no soft limit above its per-process maximum.
	assert.LessOrEqual(t, ceiling, original.Max)
	if ceiling < 512 {
		t.Skipf("the hard limit of %d leaves no room to lower the soft limit", ceiling)
	}

	lowered := original
	lowered.Cur = ceiling / 2
	require.NoError(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &lowered))
	limit, err := raiseFileLimit()
	require.NoError(t, err, "the ceiling must be a soft limit the system accepts")
	assert.Equal(t, ceiling, limit)
	var now unix.Rlimit
	require.NoError(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &now))
	assert.Equal(t, ceiling, now.Cur)
	assert.Equal(t, original.Max, now.Max, "the hard limit must be left alone")

	limit, err = raiseFileLimit()
	require.NoError(t, err)
	assert.Equal(t, ceiling, limit, "a limit already at its ceiling stays")
}
