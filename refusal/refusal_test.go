package refusal_test

import (
	"maps"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/refusal"
)

const api refusal.Domain = "shop.example"

// refused checks a refusal as a client reads it.
func refused(t *testing.T, err error, code codes.Code, reason, message string, metadata map[string]string) {
	t.Helper()
	st, ok := status.FromError(err)
	if !ok || err == nil || st.Code() != code || st.Message() != message || len(st.Details()) != 1 {
		t.Fatalf("status = %v, want %v %q with one detail", err, code, message)
	}
	info, ok := st.Details()[0].(*errdetails.ErrorInfo)
	if !ok || info.GetReason() != reason || info.GetDomain() != string(api) || !maps.Equal(info.GetMetadata(), metadata) {
		t.Errorf("detail = %v, want %s %v", st.Details()[0], reason, metadata)
	}
}

func TestEveryRefusalCarriesItsReason(t *testing.T) {
	for name, tc := range map[string]struct {
		err             error
		code            codes.Code
		reason, message string
		metadata        map[string]string
	}{
		"status": {
			api.Status(codes.Aborted, "not_draft", "no draft", map[string]string{"a": "b"}),
			codes.Aborted, "not_draft", "no draft", map[string]string{"a": "b"},
		},
		"new": {
			api.New(codes.NotFound, "no_order", "no order", nil).Err(),
			codes.NotFound, "no_order", "no order", nil,
		},
		"invalid argument": {
			api.InvalidArgument("orderId", "bad"),
			codes.InvalidArgument, "invalid_argument", "bad", map[string]string{"field": "orderId"},
		},
		"in progress": {
			api.InProgress("try again", time.Second),
			codes.Unavailable, "in_progress", "try again", map[string]string{"retry_after_ms": "1000"},
		},
		"unavailable": {api.Unavailable("later"), codes.Unavailable, "unavailable", "later", nil},
		"internal":    {api.Internal("internal error"), codes.Internal, "internal", "internal error", nil},
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, tc.err, tc.code, tc.reason, tc.message, tc.metadata)
		})
	}
}

func TestTheRetryDelayIsWholeMillisecondsRoundedUp(t *testing.T) {
	for delay, want := range map[time.Duration]string{
		math.MinInt64:           "0",
		-time.Second:            "0",
		-1:                      "0",
		0:                       "0",
		1:                       "1",
		time.Millisecond:        "1",
		time.Millisecond + 1:    "2",
		1500 * time.Microsecond: "2",
		2 * time.Second:         "2000",
		math.MaxInt64:           strconv.FormatInt(math.MaxInt64/int64(time.Millisecond)+1, 10),
	} {
		refused(t, api.InProgress("wait", delay), codes.Unavailable, "in_progress", "wait",
			map[string]string{refusal.RetryAfterMs: want})
	}
}

func TestTheMapOfTheCallerIsNotKept(t *testing.T) {
	metadata := map[string]string{"order": "1"}
	st := api.New(codes.Aborted, "taken", "taken", metadata)
	err := api.Status(codes.Aborted, "taken", "taken", metadata)
	metadata["order"], metadata["other"] = "2", "3"
	for _, got := range []error{st.Err(), err} {
		refused(t, got, codes.Aborted, "taken", "taken", map[string]string{"order": "1"})
	}
}

// A detail with such bytes cannot be marshaled, and the refusal would lose its reason.
func TestBytesThatAreNotUTF8DoNotTakeTheReasonAway(t *testing.T) {
	refused(t, api.Status(codes.Aborted, "taken\xff", "bad \xff", map[string]string{"k\xff": "v\xff"}),
		codes.Aborted, "taken\uFFFD", "bad \uFFFD", map[string]string{"k\uFFFD": "v\uFFFD"})
}

func TestAKeyThatWasValidKeepsItsValue(t *testing.T) {
	for range 50 {
		refused(t, api.Status(codes.Aborted, "taken", "taken", map[string]string{
			"k\xff": "changed", "k\uFFFD": "valid", "n\xfe": "first", "n\xff": "second",
		}), codes.Aborted, "taken", "taken", map[string]string{"k\uFFFD": "valid", "n\uFFFD": "first"})
	}
}

// The detail is bytes, and a map written in another order would make another status.
func TestEqualRefusalsAreEqual(t *testing.T) {
	made := func() error {
		return api.Status(codes.Aborted, "taken", "taken", map[string]string{
			"a": "1", "b": "2", "c": "3", "d": "4", "e": "5", "f": "6",
		})
	}
	rules := api.Rules(refusal.Rule{Cause: made(), Code: codes.NotFound, Reason: "found"})
	for range 50 {
		refused(t, rules.Error(made()), codes.NotFound, "found", "found", nil)
	}
}

func TestOKRefusesNothing(t *testing.T) {
	if err := api.Status(codes.OK, "fine", "fine", nil); err != nil {
		t.Errorf("Status(OK) = %v", err)
	}
}

func TestImports(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "go", "list", "-f", `{{join .Imports "\n"}}`, ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for name := range strings.FieldsSeq(string(out)) {
		if strings.Contains(name, ".") && !strings.HasPrefix(name, "google.golang.org/grpc/") &&
			!strings.HasPrefix(name, "google.golang.org/genproto/") &&
			!strings.HasPrefix(name, "google.golang.org/protobuf/") {
			t.Errorf("refusal imports %s", name)
		}
	}
}
