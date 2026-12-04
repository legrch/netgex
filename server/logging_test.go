package server

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func rpcLines(logs *logBuffer) []string {
	var lines []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "msg=rpc ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestServer_RequestLogging(t *testing.T) {
	tests := []struct {
		name   string
		handle func() error
		level  string
		code   string
	}{
		{"success", func() error { return nil }, "INFO", "OK"},
		{"refusal", func() error { return status.Error(codes.NotFound, "secret detail") }, "INFO", "NotFound"},
		{"failure", func() error { return status.Error(codes.Unavailable, "secret detail") }, "ERROR", "Unavailable"},
		{"context error", func() error { return context.Canceled }, "INFO", "Canceled"},
		{"panic", func() error { panic("boom") }, "ERROR", "Internal"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &logBuffer{}
			r := start(t, WithLogger(logs.logger()), WithRequestLogging(true), WithServices(calls{tt.handle}))
			conn := dial(t, r.grpcAddress)

			_ = callUnary(t, conn)
			_ = callStream(t, conn)
			require.NoError(t, r.stop(t))

			lines := rpcLines(logs)
			require.Len(t, lines, 2)
			for i, method := range []string{unaryMethod, streamMethod} {
				for _, want := range []string{"level=" + tt.level, "method=" + method, "code=" + tt.code, "duration="} {
					assert.Contains(t, lines[i], want)
				}
				assert.NotContains(t, lines[i], "secret detail")
			}
		})
	}
}

func TestServer_RequestLoggingIsOptIn(t *testing.T) {
	logs := &logBuffer{}
	r := start(t, WithLogger(logs.logger()), WithServices(calls{func() error { return nil }}))
	require.NoError(t, callUnary(t, dial(t, r.grpcAddress)))
	require.NoError(t, r.stop(t))
	assert.Empty(t, rpcLines(logs))
}
