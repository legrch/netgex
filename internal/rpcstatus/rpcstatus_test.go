package rpcstatus

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// okStatus is a non-nil error that carries a status with the code OK.
type okStatus struct{}

func (okStatus) Error() string              { return "ok and failed" }
func (okStatus) GRPCStatus() *status.Status { return status.New(codes.OK, "") }

func TestOf(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		code    codes.Code
		message string
	}{
		"plain":  {errors.New("boom"), codes.Unknown, "boom"},
		"status": {status.Error(codes.NotFound, "gone"), codes.NotFound, "gone"},
		"wrapped status": {
			fmt.Errorf("call: %w", status.Error(codes.NotFound, "gone")), codes.NotFound, "call: rpc error: code = NotFound desc = gone",
		},
		"canceled":             {context.Canceled, codes.Canceled, "context canceled"},
		"wrapped canceled":     {fmt.Errorf("call: %w", context.Canceled), codes.Canceled, "call: context canceled"},
		"deadline exceeded":    {context.DeadlineExceeded, codes.DeadlineExceeded, "context deadline exceeded"},
		"OK status of a error": {okStatus{}, codes.Unknown, "ok and failed"},
	} {
		t.Run(name, func(t *testing.T) {
			st := Of(tc.err)
			assert.Equal(t, tc.code, st.Code())
			assert.Equal(t, tc.message, st.Message())
		})
	}
	assert.Nil(t, Of(nil))
}
