package scheduler

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

func TestLockTimeoutDefault(t *testing.T) {
	s, err := New(testkit.QuietLogger())
	require.NoError(t, err)
	assert.Equal(t, defaultLockTimeout, s.lockTimeout)
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		opt  Option
		want string
	}{
		{"nil location", WithLocation(nil), "location must not be nil"},
		{"zero shutdown timeout", WithShutdownTimeout(0), "shutdown timeout must be positive"},
		{"negative shutdown timeout", WithShutdownTimeout(-time.Second), "shutdown timeout must be positive"},
		{"zero lock timeout", WithLockTimeout(0), "lock timeout must be positive"},
		{"negative lock timeout", WithLockTimeout(-time.Second), "lock timeout must be positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(testkit.QuietLogger(), tc.opt)
			require.ErrorContains(t, err, tc.want)
			assert.Nil(t, s)
		})
	}
}
