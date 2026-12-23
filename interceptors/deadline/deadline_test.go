package deadline_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/legrch/netgex/interceptors/deadline"
)

// sink is a stream that records what reaches the transport.
type sink struct{ got []string }

func (*sink) Receive(any) error    { return nil }
func (s *sink) SendHeaders() error { s.got = append(s.got, "headers"); return nil }
func (s *sink) Send(msg any) error { s.got = append(s.got, msg.(string)); return nil }

func TestDeadlineHoldsTheResponse(t *testing.T) {
	limit, err := deadline.New(deadline.Policy{Default: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	failed := errors.New("failed")
	for name, tc := range map[string]struct {
		err  error
		want []string
	}{
		"success": {nil, []string{"headers", "one"}},
		"failure": {failed, nil},
	} {
		out := &sink{}
		var late connect.ServerStream
		err := limit(func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
			late = stream
			if err := errors.Join(stream.SendHeaders(), stream.Send("one")); err != nil {
				t.Error(err)
			}
			if stream.Send("two") == nil {
				t.Errorf("%s: a second response was taken", name)
			}
			if len(out.got) != 0 {
				t.Errorf("%s: %q was sent before the call was decided", name, out.got)
			}
			return tc.err
		})(t.Context(), connect.Spec{Procedure: "/x/Y"}, out)
		if !errors.Is(err, tc.err) || !reflect.DeepEqual(out.got, tc.want) {
			t.Errorf("%s: %v, sent %q", name, err, out.got)
		}
		if late.Send("late") == nil || late.SendHeaders() == nil {
			t.Errorf("%s: the stream works after the call ended", name)
		}
	}
}

// A method that an inner interceptor gave up on answers after the call ended.
func TestDeadlineRefusesALateResponse(t *testing.T) {
	limit, err := deadline.New(deadline.Policy{Default: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	out := &sink{}
	var late connect.ServerStream
	err = limit(func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		late = stream
		return nil
	})(t.Context(), connect.Spec{Procedure: "/x/Y"}, out)
	if err != nil || late.Send("late") == nil || len(out.got) != 0 {
		t.Errorf("err = %v, sent %q", err, out.got)
	}
}
