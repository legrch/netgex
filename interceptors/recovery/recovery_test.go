package recovery_test

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/legrch/netgex/interceptors/recovery"
)

// A report runs inside the recovery itself, where a panic would end the process.
func TestAPanicOfTheReportIsDropped(t *testing.T) {
	srv := connect.NewServer(recovery.New(func(context.Context, string, any, []byte) { panic("report") }))
	srv.Register(connect.Method{Spec: connect.Spec{Procedure: "/x/Y"}, Handler: func(
		context.Context, connect.Spec, connect.ServerStream,
	) error {
		panic("method")
	}})
	if err := srv.Call(t.Context(), "/x/Y", nil, nil); !errors.Is(err, recovery.ErrPanic) {
		t.Errorf("err = %v", err)
	}
}

func TestGoexitIsNotAPanic(t *testing.T) {
	reported := false
	srv := connect.NewServer(recovery.New(func(context.Context, string, any, []byte) { reported = true }))
	srv.Register(connect.Method{Spec: connect.Spec{Procedure: "/x/Y"}, Handler: func(
		context.Context, connect.Spec, connect.ServerStream,
	) error {
		runtime.Goexit()
		return nil
	}})
	done := make(chan struct{})
	returned := false
	go func() {
		defer close(done)
		_ = srv.Call(context.Background(), "/x/Y", nil, nil)
		returned = true
	}()
	<-done
	if returned || reported {
		t.Errorf("returned %v, reported %v", returned, reported)
	}
}

func TestAPanicIsReportedOnce(t *testing.T) {
	type panicked struct {
		procedure string
		value     any
	}
	var reports []panicked
	var trace string
	srv := connect.NewServer(recovery.New(func(_ context.Context, procedure string, value any, stack []byte) {
		reports, trace = append(reports, panicked{procedure, value}), string(stack)
	}))
	srv.Register(connect.Method{Spec: connect.Spec{Procedure: "/x/Y"}, Handler: func(
		context.Context, connect.Spec, connect.ServerStream,
	) error {
		panic("method")
	}})
	if err := srv.Call(t.Context(), "/x/Y", nil, nil); !errors.Is(err, recovery.ErrPanic) {
		t.Errorf("err = %v", err)
	}
	if len(reports) != 1 || reports[0] != (panicked{"/x/Y", "method"}) || !strings.Contains(trace, "recovery_test.go") {
		t.Errorf("reports %v, stack %s", reports, trace)
	}
}

func TestAReportIsRequired(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New(nil) did not panic")
		}
	}()
	recovery.New(nil)
}
