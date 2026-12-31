package stream_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/transports/stream"
)

// connected is a client of a server in pipes. end closes both and waits.
func connected(t *testing.T, on handler, opts ...stream.Option) (client *stream.Client, end func()) {
	t.Helper()
	opts = append([]stream.Option{stream.WithLogger(slog.New(slog.DiscardHandler))}, opts...)
	server, err := stream.New(bound(t, on), "v1", opts...)
	if err != nil {
		t.Fatal(err)
	}
	in, w := io.Pipe()
	r, out := io.Pipe()
	served := make(chan error, 1)
	go func() { served <- server.Serve(context.Background(), in, out) }()
	client, err = stream.NewClient(context.Background(), r, w, "v1")
	if err != nil {
		t.Fatal(err)
	}
	return client, func() {
		_ = client.Close()
		if err := <-served; err != nil {
			t.Logf("Serve: %v", err) // the client may have cut an answer off
		}
	}
}

func call(ctx context.Context, client *stream.Client, account string) error {
	return client.Call(ctx, "balance", &testapi.BalanceRequest{Account: account}, &testapi.BalanceResponse{})
}

// outcome checks which of the two errors err has, and not the other.
func outcome(t *testing.T, err, want error) {
	t.Helper()
	for _, sentinel := range []error{stream.ErrNotStarted, stream.ErrOutcomeUnknown} {
		expected := errors.Is(want, sentinel)
		if errors.Is(err, sentinel) != expected {
			t.Errorf("errors.Is(%v, %v) is %v", err, sentinel, !expected)
		}
	}
	if err == nil {
		t.Error("no error")
	}
}

// refusedAsSent checks the form of the refusal of TestCall.
func refusedAsSent(t *testing.T, err error) {
	t.Helper()
	failure, ok := errx.Find(err)
	if !ok || failure.Kind() != errx.Exhausted || failure.Reason() != "too_much" || failure.Message() != "too much" ||
		failure.Metadata()["account"] != "refused" || failure.Domain() != "stream" {
		t.Fatalf("%#v", failure)
	}
	var answered *connect.Error
	if !errors.As(err, &answered) || answered.Code() != connect.CodeResourceExhausted || !answered.IsRemote() {
		t.Fatalf("%v", answered)
	}
	detail, unread := connectproto.UnmarshalErrorDetail(answered.Details()[0])
	if info, ok := detail.(*errdetails.ErrorInfo); unread != nil || !ok || info.GetReason() != "too_much" {
		t.Errorf("%v %v", detail, unread)
	}
	if errors.Is(err, stream.ErrNotStarted) || errors.Is(err, stream.ErrOutcomeUnknown) {
		t.Errorf("the answer of a method has %v", err)
	}
}

func TestCall(t *testing.T) {
	refusal := errx.Define(errx.Exhausted, "ledger", "too_much", "too much", errx.Fields("account"))
	synctest.Test(t, func(t *testing.T) {
		client, end := connected(t, func(_ context.Context, account string) (*testapi.BalanceResponse, error) {
			switch account {
			case "refused":
				return nil, refusal.With("account", account)
			case "bare":
				return nil, errx.New(errx.Forbidden, "not yours")
			}
			return &testapi.BalanceResponse{Amount: int64(len(account))}, nil
		})
		defer end()
		resp := &testapi.BalanceResponse{}
		err := client.Call(t.Context(), "balance", &testapi.BalanceRequest{Account: "four"}, resp)
		if err != nil || resp.GetAmount() != 4 {
			t.Fatalf("%v %v", resp, err)
		}
		refusedAsSent(t, call(t.Context(), client, "refused"))

		err = call(t.Context(), client, "bare")
		if failure, ok := errx.Find(err); !ok || failure.Kind() != errx.Forbidden || failure.Reason() != "" {
			t.Errorf("%v", err)
		}

		err = client.Call(t.Context(), "close", &testapi.BalanceRequest{}, resp)
		outcome(t, err, stream.ErrNotStarted)
		if connect.CodeOf(err) != connect.CodeUnimplemented {
			t.Errorf("%v", err)
		}
	})
}

func TestCallWhoseContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		canceled := make(chan struct{})
		client, end := connected(t, func(ctx context.Context, _ string) (*testapi.BalanceResponse, error) {
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		})
		defer end()
		over, cancel := context.WithCancel(t.Context())
		cancel()
		err := call(over, client, "before")
		outcome(t, err, stream.ErrNotStarted)

		limited, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err = call(limited, client, "during")
		outcome(t, err, stream.ErrOutcomeUnknown)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%v", err)
		}
		<-canceled // the server was told
	})
}

// script is a server by hand: it greets, and then hands the client a writer whose
// behavior the test chooses.
type script struct {
	in  *io.PipeReader // what the client writes
	out *io.PipeWriter // to the client
	w   *tap
}

type tap struct {
	*io.PipeWriter
	mu    sync.Mutex
	write func(w *io.PipeWriter, p []byte) (int, error)
}

func (t *tap) Write(p []byte) (int, error) {
	t.mu.Lock()
	write := t.write
	t.mu.Unlock()
	if write != nil {
		return write(t.PipeWriter, p)
	}
	return t.PipeWriter.Write(p)
}

func (t *tap) set(write func(w *io.PipeWriter, p []byte) (int, error)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.write = write
}

func next(r io.Reader) (string, error) {
	var length [4]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return "", err
	}
	body := make([]byte, binary.BigEndian.Uint32(length[:]))
	_, err := io.ReadFull(r, body)
	return string(body), err
}

func scripted(t *testing.T) (*script, *stream.Client) {
	t.Helper()
	in, w := io.Pipe()
	r, out := io.Pipe()
	s := &script{in: in, out: out, w: &tap{PipeWriter: w}}
	go func() {
		if _, err := next(in); err == nil {
			_, _ = out.Write(framed(`{"protocol":1,"version":"v1"}`))
		}
	}()
	client, err := stream.NewClient(context.Background(), r, s.w, "v1")
	if err != nil {
		t.Fatal(err)
	}
	return s, client
}

func TestBrokenBeforeAndDuringTheWrite(t *testing.T) {
	for name, tt := range map[string]struct {
		write func(w *io.PipeWriter, p []byte) (int, error)
		want  error
	}{
		"nothing written": {func(*io.PipeWriter, []byte) (int, error) { return 0, io.ErrClosedPipe }, stream.ErrNotStarted},
		"part written":    {func(_ *io.PipeWriter, p []byte) (int, error) { return len(p) - 1, io.ErrClosedPipe }, stream.ErrNotStarted},
		"short":           {func(*io.PipeWriter, []byte) (int, error) { return 3, nil }, stream.ErrNotStarted},
		"all written":     {func(_ *io.PipeWriter, p []byte) (int, error) { return len(p), io.ErrClosedPipe }, stream.ErrOutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, client := scripted(t)
				s.w.set(tt.write)
				outcome(t, call(t.Context(), client, "a"), tt.want)
				outcome(t, call(t.Context(), client, "later"), stream.ErrNotStarted)
				_ = client.Close()
			})
		})
	}
}

func TestBrokenAfterTheWrite(t *testing.T) {
	for name, after := range map[string]func(s *script){
		"the end of the stream": func(s *script) { _ = s.out.Close() },
		"a broken frame":        func(s *script) { _, _ = s.out.Write(framed(`{"id":1}`)) },
		"an error of no shape":  func(s *script) { _, _ = s.out.Write(framed(`{"id":1,"error":{"message":"no code"}}`)) },
		"an unknown outcome": func(s *script) {
			_, _ = s.out.Write(framed(`{"id":1,"error":{"code":"internal","outcome":"maybe"}}`))
		},
		"a frame too long": func(s *script) { _, _ = s.out.Write(binary.BigEndian.AppendUint32(nil, 1<<30)) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, client := scripted(t)
				go func() {
					_, _ = next(s.in)
					after(s)
				}()
				outcome(t, call(t.Context(), client, "a"), stream.ErrOutcomeUnknown)
				_ = client.Close()
			})
		})
	}
}

// The end of the stream during a write: what the peer took says how the call ended.
func TestBrokenInTheWrite(t *testing.T) {
	for name, tt := range map[string]struct {
		taken int // of the bytes of the frame, or all of them
		want  error
	}{
		"part": {5, stream.ErrNotStarted},
		"all":  {-1, stream.ErrOutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, client := scripted(t)
				go func() {
					if tt.taken < 0 {
						_, _ = next(s.in)
					} else {
						_, _ = io.ReadFull(s.in, make([]byte, tt.taken))
					}
					_ = s.out.Close()
				}()
				outcome(t, call(t.Context(), client, "a"), tt.want)
				_ = client.Close()
			})
		})
	}
}

// A call whose frame is being written may still reach the peer; one behind it cannot.
func TestContextEndsWhileNobodyReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, client := scripted(t)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		first := make(chan error)
		go func() { first <- call(ctx, client, "first") }()
		synctest.Wait()
		later, cancelLater := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancelLater()
		outcome(t, call(later, client, "second"), stream.ErrNotStarted)
		outcome(t, <-first, stream.ErrOutcomeUnknown)

		// The first frame and its cancellation arrive, and nothing of the second
		if got, _ := next(s.in); !strings.Contains(got, "first") {
			t.Errorf("got %s", got)
		}
		if got, _ := next(s.in); got != `{"cancel":1}` {
			t.Errorf("got %s", got)
		}
		_ = client.Close()
	})
}

func TestClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, client := scripted(t)
		waiting := make(chan error)
		go func() { waiting <- call(t.Context(), client, "a") }()
		if _, err := next(s.in); err != nil {
			t.Fatal(err)
		}
		if err := client.Close(); err != nil {
			t.Fatal(err)
		}
		outcome(t, <-waiting, stream.ErrOutcomeUnknown)
		outcome(t, call(t.Context(), client, "b"), stream.ErrNotStarted)
		if _, err := next(s.in); !errors.Is(err, io.EOF) {
			t.Errorf("the server reads %v", err)
		}
	})
}

// Close answers a call also when it does not end the write of that call.
func TestCloseWithAWriteThatStays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, client := scripted(t)
		release := make(chan struct{})
		s.w.set(func(*io.PipeWriter, []byte) (int, error) {
			<-release
			return 0, io.ErrClosedPipe
		})
		waiting := make(chan error)
		go func() { waiting <- call(t.Context(), client, "a") }()
		synctest.Wait()
		_ = client.Close()
		outcome(t, <-waiting, stream.ErrOutcomeUnknown)
		close(release)
	})
}

func TestRequestTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, end := connected(t, func(context.Context, string) (*testapi.BalanceResponse, error) {
			return &testapi.BalanceResponse{}, nil
		})
		defer end()
		outcome(t, call(t.Context(), client, strings.Repeat("a", 5<<20)), stream.ErrNotStarted)
		if err := call(t.Context(), client, "a"); err != nil {
			t.Errorf("the connection did not stay: %v", err)
		}
	})
}

// A server with a lower limit ends the connection.
func TestRequestOverTheLimitOfTheServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, end := connected(t, nil, stream.WithMaxFrame(100))
		defer end()
		err := call(t.Context(), client, strings.Repeat("a", 200))
		if !errors.Is(err, stream.ErrNotStarted) && !errors.Is(err, stream.ErrOutcomeUnknown) {
			t.Errorf("%v", err)
		}
		outcome(t, call(t.Context(), client, "a"), stream.ErrNotStarted)
	})
}

func TestNewClientRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, err := stream.New(nil, "v2")
		if err != nil {
			t.Fatal(err)
		}
		in, w := io.Pipe()
		r, out := io.Pipe()
		served := make(chan error)
		go func() { served <- server.Serve(context.Background(), in, out) }()
		_, err = stream.NewClient(t.Context(), r, w, "v1")
		if failure, ok := errx.Find(err); !ok || failure.Reason() != "version_mismatch" {
			t.Errorf("%v", err)
		}
		if err := <-served; err == nil {
			t.Error("Serve: no error")
		}
	})
}

func TestNewClientFails(t *testing.T) {
	for name, answer := range map[string]string{
		"another version": `{"protocol":1,"version":"v2"}`,
		"no shape":        `{"version":"v1"}`,
		"no JSON":         `v1`,
		"no error":        `{"error":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				in, w := io.Pipe()
				r, out := io.Pipe()
				go func() {
					_, _ = next(in)
					_, _ = out.Write(framed(answer))
				}()
				if _, err := stream.NewClient(t.Context(), r, w, "v1"); err == nil {
					t.Error("no error")
				}
			})
		})
	}
}

func TestNewClientTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in, w := io.Pipe()
		r, _ := io.Pipe()
		go func() { _, _ = next(in) }()
		begun := time.Now()
		if _, err := stream.NewClient(t.Context(), r, w, "v1"); err == nil || time.Since(begun) != 10*time.Second {
			t.Errorf("after %v: %v", time.Since(begun), err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		in, w = io.Pipe()
		if _, err := stream.NewClient(ctx, r, w, "v1"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%v", err)
		}
		_ = in.Close()
	})
}

// For the race detector.
func TestManyGoroutines(t *testing.T) {
	client, end := connected(t, func(context.Context, string) (*testapi.BalanceResponse, error) {
		return &testapi.BalanceResponse{Amount: 1}, nil
	}, stream.WithMode(func(name string) stream.Mode { return map[string]stream.Mode{"audit": 1, "post": 2}[name] }),
		stream.WithMaxWaiting(1000))
	var calls sync.WaitGroup
	for i := range 200 {
		calls.Go(func() {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if i%5 == 0 {
				go cancel()
			}
			method := []string{"balance", "audit", "post"}[i%3]
			err := client.Call(ctx, method, &testapi.BalanceRequest{Account: strconv.Itoa(i)}, &testapi.BalanceResponse{})
			if err != nil && i%5 != 0 {
				t.Errorf("%s: %v", method, err)
			}
		})
	}
	calls.Wait()
	end()
}

// What the server says of the outcome of a call is what the error matches, and a
// response that cannot be read means that the method ran.
func TestOutcomeOfAnAnswer(t *testing.T) {
	for name, tt := range map[string]struct {
		answer string
		want   error // nil for neither of the two
	}{
		"not started":  {`"error":{"code":"internal","message":"m","outcome":"not_started"}`, stream.ErrNotStarted},
		"unknown":      {`"error":{"code":"internal","message":"m","outcome":"unknown"}`, stream.ErrOutcomeUnknown},
		"a refusal":    {`"error":{"code":"not_found","message":"m"}`, nil},
		"not readable": {`"result":{"nothing":1}`, stream.ErrOutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, client := scripted(t)
				go func() {
					_, _ = next(s.in)
					_, _ = s.out.Write(framed(`{"id":1,` + tt.answer + `}`))
				}()
				outcome(t, call(t.Context(), client, "a"), tt.want)
				_ = client.Close()
			})
		})
	}
}

// halfBroken is a client of a server by hand that has read the calls "a" and "b",
// numbered 1 and 2, when the write of the call "c" fails.
func halfBroken(t *testing.T) (s *script, client *stream.Client, a, b chan error) {
	t.Helper()
	s, client = scripted(t)
	sent := func(account string) chan error {
		got := make(chan error, 1)
		go func() { got <- call(t.Context(), client, account) }()
		if _, err := next(s.in); err != nil {
			t.Fatal(err)
		}
		return got
	}
	a, b = sent("a"), sent("b")
	s.w.set(func(*io.PipeWriter, []byte) (int, error) { return 0, io.ErrClosedPipe })
	outcome(t, call(t.Context(), client, "c"), stream.ErrNotStarted)
	outcome(t, call(t.Context(), client, "d"), stream.ErrNotStarted)
	return s, client, a, b
}

// The answers that have arrived when a write fails are not thrown away.
func TestAnswersAfterAFailedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, client, a, b := halfBroken(t)
		begun := time.Now()
		synctest.Wait()
		if _, err := s.out.Write(framed(`{"id":1,"result":{"amount":"1"}}`)); err != nil {
			t.Fatal(err)
		}
		if err := <-a; err != nil {
			t.Errorf("a: %v", err)
		}
		outcome(t, <-b, stream.ErrOutcomeUnknown)
		if time.Since(begun) != time.Second {
			t.Errorf("after %v", time.Since(begun))
		}
		synctest.Wait()
		if _, err := s.out.Write(framed(`{}`)); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("r is open: %v", err)
		}
		_ = client.Close()
	})
}

// Close and the end of r do not wait for the rest of that time.
func TestEndAfterAFailedWrite(t *testing.T) {
	for name, end := range map[string]func(s *script, client *stream.Client){
		"close":             func(_ *script, client *stream.Client) { _ = client.Close() },
		"the end of stream": func(s *script, _ *stream.Client) { _ = s.out.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, client, a, b := halfBroken(t)
				begun := time.Now()
				end(s, client)
				outcome(t, <-a, stream.ErrOutcomeUnknown)
				outcome(t, <-b, stream.ErrOutcomeUnknown)
				if time.Since(begun) != 0 {
					t.Errorf("after %v", time.Since(begun))
				}
				_ = client.Close()
			})
		})
	}
}
