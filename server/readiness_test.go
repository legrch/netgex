package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

func TestWithReadiness(t *testing.T) {
	pass := func(context.Context) error { return nil }
	for name, tt := range map[string]struct {
		checks []ReadinessCheck
		want   string
	}{
		"no name":     {[]ReadinessCheck{{Check: pass}}, "a readiness check has no name"},
		"no function": {[]ReadinessCheck{{Name: "database"}}, `readiness check "database" has no function`},
		"twice": {
			[]ReadinessCheck{{"database", pass}, {"cache", pass}, {"database", pass}},
			`readiness check "database" is given twice`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var opts []Option
			for _, check := range tt.checks { // one call for each, which add up
				opts = append(opts, WithReadiness(check))
			}
			err := NewServer(append(opts, WithLogger(testkit.QuietLogger()))...).Run(t.Context())
			require.EqualError(t, err, tt.want)
		})
	}
	assert.Nil(t, NewServer().newReadiness(), "it is off by default")
}
