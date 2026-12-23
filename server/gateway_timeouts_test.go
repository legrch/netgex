package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/server/internal/gateway"
)

// The config can carry a budget and the gateway can accept one, and the service
// can still be unbounded — because nothing joined them. Cutting the join broke
// no test in this module until this file existed, which is why the join is what
// it tests, not the option and not the field.
func TestGatewayOptionsCarryTheHTTPBudget(t *testing.T) {
	s := &Server{cfg: &config.Config{
		HTTPReadTimeout:       11 * time.Second,
		HTTPReadHeaderTimeout: 3 * time.Second,
		HTTPWriteTimeout:      0,
		HTTPIdleTimeout:       77 * time.Second,
	}}

	// Build a gateway with exactly what the server would pass it, then ask the
	// listener what it ended up with. Asserting on the option list would only
	// prove an option was created.
	gw := gateway.NewServer(nil, time.Second, ":0", "127.0.0.1:0", s.gatewayOptions()...)

	assert.Equal(t, 11*time.Second, gw.HTTPServer().ReadTimeout,
		"the read budget must reach the listener; this is the line whose absence nothing caught")
	assert.Equal(t, 3*time.Second, gw.HTTPServer().ReadHeaderTimeout)
	assert.Equal(t, 77*time.Second, gw.HTTPServer().IdleTimeout)
	assert.Zero(t, gw.HTTPServer().WriteTimeout,
		"a zero write budget must stay unlimited, or server-streaming is silently truncated")
}

func TestGatewayOptionsApplyTheBudgetLast(t *testing.T) {
	// Swagger is the one conditional option above the budget. With it enabled the
	// budget must still be the last word, or an option added later could drop it.
	s := &Server{cfg: &config.Config{
		SwaggerEnabled:  true,
		SwaggerDir:      "docs",
		HTTPReadTimeout: 5 * time.Second,
	}}
	gw := gateway.NewServer(nil, time.Second, ":0", "127.0.0.1:0", s.gatewayOptions()...)
	assert.Equal(t, 5*time.Second, gw.HTTPServer().ReadTimeout)
}
