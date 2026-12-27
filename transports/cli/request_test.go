package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	_ "google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	_ "google.golang.org/protobuf/types/known/timestamppb"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/transports/cli"
)

// remote is a method of another process, as an application would write one. It has
// no connect.Server.
type remote struct {
	desc    protoreflect.MethodDescriptor
	refuse  error         // before the request is decoded
	fail    error         // after it was sent
	answer  proto.Message // instead of an empty response
	silent  bool          // answer is what it returns, also when that is nil
	calls   int
	request proto.Message
}

func (r *remote) Descriptor() protoreflect.MethodDescriptor { return r.desc }

func (r *remote) Call(_ context.Context, info *connect.CallInfo, decode func(proto.Message) error) (proto.Message, error) {
	if info.Protocol != "cli" {
		return nil, errors.New("not from a command line")
	}
	if r.refuse != nil {
		return nil, r.refuse
	}
	req := dynamicpb.NewMessage(r.desc.Input())
	if err := decode(req); err != nil {
		return nil, err
	}
	r.calls++
	r.request = req
	if r.fail != nil {
		return nil, r.fail
	}
	if r.answer != nil || r.silent {
		return r.answer, nil
	}
	return dynamicpb.NewMessage(r.desc.Output()), nil
}

// method makes a method whose request has the fields, in the text of descriptor.proto.
func method(t *testing.T, syntax, fields string) *remote {
	t.Helper()
	file := &descriptorpb.FileDescriptorProto{}
	err := prototext.Unmarshal([]byte(`
		name: "test.proto" package: "test" syntax: "`+syntax+`"
		dependency: "google/protobuf/timestamp.proto" dependency: "google/protobuf/duration.proto"
		message_type { name: "Nested" field { name: "text" number: 1 type: TYPE_STRING label: LABEL_OPTIONAL } }
		message_type { name: "Response" }
		message_type { name: "Request" `+fields+` }
		service { name: "Service" method { name: "Do" input_type: ".test.Request" output_type: ".test.Response" } }`), file)
	if err != nil {
		t.Fatal(err)
	}
	made, err := protodesc.NewFile(file, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	return &remote{desc: made.Services().Get(0).Methods().Get(0)}
}

const everyKind = `
	field { name: "words" number: 1 type: TYPE_STRING label: LABEL_REPEATED }
	field { name: "counts" number: 2 type: TYPE_INT32 label: LABEL_REPEATED }
	field { name: "title" number: 3 type: TYPE_STRING label: LABEL_OPTIONAL proto3_optional: true oneof_index: 1 }
	field { name: "ratio" number: 4 type: TYPE_DOUBLE label: LABEL_OPTIONAL }
	field { name: "share" number: 5 type: TYPE_FLOAT label: LABEL_OPTIONAL }
	field { name: "since" number: 6 type: TYPE_MESSAGE type_name: ".google.protobuf.Timestamp" label: LABEL_OPTIONAL }
	field { name: "waits" number: 7 type: TYPE_MESSAGE type_name: ".google.protobuf.Duration" label: LABEL_REPEATED }
	field { name: "nested" number: 8 type: TYPE_MESSAGE type_name: ".test.Nested" label: LABEL_OPTIONAL }
	field { name: "list" number: 9 type: TYPE_MESSAGE type_name: ".test.Nested" label: LABEL_REPEATED }
	field { name: "labels" number: 10 type: TYPE_MESSAGE type_name: ".test.Request.LabelsEntry" label: LABEL_REPEATED }
	field { name: "secret" number: 11 type: TYPE_BYTES label: LABEL_OPTIONAL }
	field { name: "left" number: 12 type: TYPE_STRING label: LABEL_OPTIONAL oneof_index: 0 }
	field { name: "right" number: 13 type: TYPE_INT32 label: LABEL_OPTIONAL oneof_index: 0 }
	field { name: "help" number: 14 type: TYPE_BOOL label: LABEL_OPTIONAL }
	nested_type { name: "LabelsEntry" options { map_entry: true }
		field { name: "key" number: 1 type: TYPE_STRING label: LABEL_OPTIONAL }
		field { name: "value" number: 2 type: TYPE_MESSAGE type_name: ".test.Nested" label: LABEL_OPTIONAL } }
	oneof_decl { name: "side" } oneof_decl { name: "_title" }`

func newMethods(t *testing.T, r *remote) *cli.Commands {
	t.Helper()
	c, err := cli.NewMethods(map[string]cli.Method{"do": r})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRequest(t *testing.T) {
	do := method(t, "proto3", everyKind)
	c := newMethods(t, do)
	const whole = `{"nested":{"text":"n"},"list":[{"text":"a"},{}],"labels":{"k":{"text":"v"}},"secret":"AQI=","right":0,"help":true}`
	file := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(file, []byte(whole), 0o600); err != nil {
		t.Fatal(err)
	}
	const notJSON = "the request is not a test.Request in protobuf JSON"
	big := `{"title":"` + strings.Repeat("a", 4<<20-len(`{"title":""}`)) + `"}`
	for name, tc := range map[string]struct {
		args, stdin string
		want        string // the request in protobuf JSON, "" when the method must not run
		stderr      string // a part of the text
	}{
		"a list":             {"--words a --words= --words a", "", `{"words":["a","","a"]}`, ""},
		"a list of numbers":  {"--counts 1 --counts -2", "", `{"counts":[1,-2]}`, ""},
		"presence, empty":    {"--title=", "", `{"title":""}`, ""},
		"presence, none":     {"", "", `{}`, ""},
		"the last one wins":  {"--title a --title b", "", `{"title":"b"}`, ""},
		"fractions":          {"--ratio 0.25 --share -1.5", "", `{"ratio":0.25,"share":-1.5}`, ""},
		"a time":             {"--since 2026-01-02T03:04:05.5+01:00", "", `{"since":"2026-01-02T02:04:05.5Z"}`, ""},
		"the zero time":      {"--since 1970-01-01T00:00:00Z", "", `{"since":"1970-01-01T00:00:00Z"}`, ""},
		"durations":          {"--waits 1h30m --waits -1.5s", "", `{"waits":["5400s","-1.5s"]}`, ""},
		"a file":             {"--request-file " + file, "", whole, ""},
		"stdin":              {"--request-file -", whole, whole, ""},
		"an empty request":   {"--request-file -", "{}", `{}`, ""},
		"the largest":        {"--request-file -", big, big, ""},
		"too large":          {"--request-file -", big + " ", "", "larger than 4194304 bytes"},
		"nothing in stdin":   {"--request-file -", "", "", notJSON},
		"malformed":          {"--request-file -", `{"title":`, "", notJSON},
		"two requests":       {"--request-file -", `{}{}`, "", notJSON},
		"an unknown field":   {"--request-file -", "{\n\"other\":1}", "", notJSON + " (line 2:1)"},
		"a wrong type":       {"--request-file -", `{"title":1}`, "", notJSON},
		"both of a oneof":    {"--request-file -", `{"left":"a","right":1}`, "", notJSON},
		"no such file":       {"--request-file " + file + ".none", "", "", "the request was not read: open "},
		"a directory":        {"--request-file " + filepath.Dir(file), "", "", "the request was not read: "},
		"a file twice":       {"--request-file - --request-file -", "{}", "", "given twice"},
		"a flag beside it":   {"--request-file - --title a", "{}", "", "does not mix with other flags"},
		"a flag before it":   {"--words= --request-file -", "{}", "", "does not mix with other flags"},
		"only in JSON":       {"--secret AQI=", "", "", "Only -request-file can give these fields:\n  nested: test.Nested\n"},
		"a member of oneof":  {"--left a", "", "", "not defined: -left"},
		"a wrong element":    {"--counts 1 --counts a", "", "", "invalid value"},
		"not a time":         {"--since yesterday", "", "", "not a time in RFC 3339"},
		"a time too early":   {"--since 0000-01-01T00:00:00Z", "", "", "invalid value"},
		"not a duration":     {"--waits 5", "", "", "missing unit"},
		"a fraction too big": {"--share 1e39", "", "", "out of range"},
	} {
		t.Run(name, func(t *testing.T) {
			do.calls = 0
			var stdout, stderr bytes.Buffer
			code := c.RunWithInput(t.Context(), append([]string{"do"}, strings.Fields(tc.args)...), strings.NewReader(tc.stdin), &stdout, &stderr)
			if tc.want == "" {
				if code != cli.Usage || do.calls != 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.stderr) {
					t.Errorf("RunWithInput() = %d, calls %d, stdout %q, stderr %q", code, do.calls, &stdout, &stderr)
				}
				return
			}
			want := dynamicpb.NewMessage(do.desc.Input())
			if err := protojson.Unmarshal([]byte(tc.want), want); err != nil {
				t.Fatal(err)
			}
			if code != cli.OK || do.calls != 1 || stdout.String() != "{}\n" || stderr.Len() != 0 {
				t.Fatalf("RunWithInput() = %d, calls %d, stdout %q, stderr %q", code, do.calls, &stdout, &stderr)
			}
			if !proto.Equal(do.request, want) {
				t.Errorf("the request is %v, want %v", do.request, want)
			}
		})
	}
}

// The generated types of a connect.Server take the same requests.
func TestRequestOfAServer(t *testing.T) {
	workspace, c := commands(t, map[string]string{"Read": "read", "Search": "search"})
	var got *testapi.ReadRequest
	workspace.OnRead = func(_ context.Context, req *testapi.ReadRequest) (*testapi.ReadResponse, error) {
		got = req
		return &testapi.ReadResponse{}, nil
	}
	in := strings.NewReader(`{"workspaceId":"w1","offset":"0"}`)
	if code := c.RunWithInput(t.Context(), []string{"read", "--request-file", "-"}, in, io.Discard, io.Discard); code != cli.OK {
		t.Errorf("read = %d", code)
	}
	if want := (&testapi.ReadRequest{WorkspaceId: "w1", Offset: new(uint64(0))}); !proto.Equal(got, want) {
		t.Errorf("request %v, want %v", got, want)
	}
	if code := c.Run(t.Context(), []string{"search", "--words", "a", "--words", "b"}, io.Discard, io.Discard); code != cli.OK {
		t.Errorf("search = %d", code)
	}
}

func TestHelp(t *testing.T) {
	c := newMethods(t, method(t, "proto3", `
		field { name: "name" number: 1 type: TYPE_STRING label: LABEL_OPTIONAL }
		field { name: "tags" number: 2 type: TYPE_STRING label: LABEL_REPEATED }
		field { name: "since" number: 3 type: TYPE_MESSAGE type_name: ".google.protobuf.Timestamp" label: LABEL_OPTIONAL }
		field { name: "wait" number: 4 type: TYPE_MESSAGE type_name: ".google.protobuf.Duration" label: LABEL_OPTIONAL }
		field { name: "filter" number: 5 type: TYPE_MESSAGE type_name: ".test.Nested" label: LABEL_REPEATED }
		field { name: "labels" number: 6 type: TYPE_MESSAGE type_name: ".test.Request.LabelsEntry" label: LABEL_REPEATED }
		field { name: "h" number: 7 type: TYPE_BOOL label: LABEL_OPTIONAL }
		nested_type { name: "LabelsEntry" options { map_entry: true }
			field { name: "key" number: 1 type: TYPE_STRING label: LABEL_OPTIONAL }
			field { name: "value" number: 2 type: TYPE_INT64 label: LABEL_OPTIONAL } }`))
	const want = `Usage of do:
  -name value
    	string
  -request-file file
    	file with the whole request in protobuf JSON, or - for stdin; not with other flags
  -since value
    	time, such as 2006-01-02T15:04:05Z
  -tags value
    	string; repeat the flag for more
  -wait value
    	duration, such as 1h30m
Only -request-file can give these fields:
  filter: repeated test.Nested
  labels: map<string, int64>
  h: bool
`
	var stderr bytes.Buffer
	if code := c.Run(t.Context(), []string{"do", "--help"}, io.Discard, &stderr); code != cli.OK || stderr.String() != want {
		t.Errorf("Run() = %d, %s", code, &stderr)
	}
}

// A field that had the flag before keeps it, and nothing may be out of reach then.
func TestAFieldNamedLikeTheReservedFlag(t *testing.T) {
	const field = `field { name: "request_file" number: 1 type: TYPE_STRING label: LABEL_OPTIONAL }`
	do := method(t, "proto3", field)
	if code := newMethods(t, do).Run(t.Context(), []string{"do", "--request-file", "-"}, io.Discard, io.Discard); code != cli.OK {
		t.Errorf("Run() = %d", code)
	}
	if got := do.request.ProtoReflect().Get(do.desc.Input().Fields().Get(0)).String(); got != "-" {
		t.Errorf("the field is %q", got)
	}
	do = method(t, "proto3", field+` field { name: "raw" number: 2 type: TYPE_BYTES label: LABEL_OPTIONAL }`)
	c, err := cli.NewMethods(map[string]cli.Method{"do": do})
	if c != nil || err == nil || !strings.Contains(err.Error(), "test.Request.raw cannot be a flag") {
		t.Errorf("NewMethods() = %v", err)
	}
}

func TestARequiredField(t *testing.T) {
	do := method(t, "proto2", `field { name: "id" number: 1 type: TYPE_STRING label: LABEL_REQUIRED }`)
	c := newMethods(t, do)
	for args, want := range map[string]int{"do": cli.Usage, "do --id=": cli.OK, "do --request-file -": cli.Usage} {
		do.calls = 0
		var stderr bytes.Buffer
		code := c.RunWithInput(t.Context(), strings.Fields(args), strings.NewReader("{}"), io.Discard, &stderr)
		if code != want || (do.calls == 1) != (want == cli.OK) || (stderr.Len() == 0) != (want == cli.OK) {
			t.Errorf("%s = %d, calls %d, stderr %q", args, code, do.calls, &stderr)
		}
	}
}

// What is wrong with a secret must not bring it to a log.
func TestAWrongRequestIsNotShown(t *testing.T) {
	c := newMethods(t, method(t, "proto3", everyKind))
	for _, body := range []string{`{"right":"hunter2"}`, `{"since":"hunter2"}`, `{"title":hunter2}`, `hunter2`, `{"hunter2":1}`} {
		var stderr bytes.Buffer
		code := c.RunWithInput(t.Context(), []string{"do", "--request-file", "-"}, strings.NewReader(body), io.Discard, &stderr)
		if code != cli.Usage || strings.Contains(stderr.String(), "hunter2") || !strings.Contains(stderr.String(), "(line 1:") {
			t.Errorf("%s: %d, stderr %q", body, code, &stderr)
		}
	}
}

// failing is a stdin that fails, and must not be read when nobody asked for it.
type failing struct{ reads int }

func (f *failing) Read([]byte) (int, error) { f.reads++; return 0, errors.New("broken") }

func TestStdin(t *testing.T) {
	do := method(t, "proto3", everyKind)
	c := newMethods(t, do)
	in := &failing{}
	if code := c.RunWithInput(t.Context(), []string{"do", "--title", "a"}, in, io.Discard, io.Discard); code != cli.OK || in.reads != 0 {
		t.Errorf("a command with flags = %d, reads %d", code, in.reads)
	}
	do.calls = 0
	var stderr bytes.Buffer
	args := []string{"do", "--request-file", "-"}
	if code := c.RunWithInput(t.Context(), args, in, io.Discard, &stderr); code != cli.Usage || !strings.Contains(stderr.String(), "broken") {
		t.Errorf("a broken stdin = %d, %q", code, &stderr)
	}
	stderr.Reset()
	if code := c.Run(t.Context(), args, io.Discard, &stderr); code != cli.Usage || !strings.Contains(stderr.String(), "from stdin") {
		t.Errorf("no stdin = %d, %q", code, &stderr)
	}
	// Nobody writes, as at a terminal, and the program is told to stop.
	silent, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	c.ExitCode = func(err error, started bool) int {
		if !errors.Is(err, context.Canceled) || started {
			t.Errorf("ExitCode(%v, %t)", err, started)
		}
		return 130
	}
	time := make(chan int)
	go func() { time <- c.RunWithInput(ctx, args, silent, io.Discard, io.Discard) }()
	cancel()
	if code := <-time; code != 130 || do.calls != 0 {
		t.Errorf("a canceled read = %d, calls %d", code, do.calls)
	}
}

func TestExitCode(t *testing.T) {
	const unknown, refused, lost = 75, 77, 70
	denied := errx.Define(errx.Unavailable, "test", "denied", "not allowed")
	broken := errors.New("connection reset")
	choose := func(err error, started bool) int {
		_, classified := errx.Find(err)
		switch {
		case errors.Is(err, cli.ErrNotWritten):
			return lost
		case classified:
			return refused
		case started:
			return unknown
		}
		return cli.Failed
	}
	always := func(code int) func(error, bool) int { return func(error, bool) int { return code } }
	never := func(err error, _ bool) int { t.Errorf("ExitCode(%v)", err); return unknown }
	for name, tc := range map[string]struct {
		refuse, fail error
		args         string
		stdout       io.Writer
		exitCode     func(error, bool) int
		want         int
	}{
		"refused before the method":   {denied, nil, "do", io.Discard, choose, refused},
		"failed before the method":    {broken, nil, "do", io.Discard, choose, cli.Failed},
		"refused by the method":       {nil, denied, "do", io.Discard, choose, refused},
		"unknown":                     {nil, broken, "do", io.Discard, choose, unknown},
		"the answer was lost":         {nil, nil, "do", closedPipe{}, choose, lost},
		"the default":                 {nil, broken, "do", io.Discard, nil, cli.Failed},
		"a failure is not 0":          {nil, broken, "do", io.Discard, always(0), cli.Failed},
		"nor 0 for the system":        {nil, broken, "do", io.Discard, always(256), cli.Failed},
		"nor is a lost answer":        {nil, nil, "do", closedPipe{}, always(0), cli.Failed},
		"not asked about success":     {nil, nil, "do", io.Discard, never, cli.OK},
		"not asked about help":        {nil, nil, "do --help", io.Discard, never, cli.OK},
		"not asked about the usage":   {nil, nil, "do --other", io.Discard, never, cli.Usage},
		"not asked about a command":   {nil, nil, "other", io.Discard, never, cli.Usage},
		"not asked about the request": {nil, nil, "do --request-file -", io.Discard, never, cli.Usage},
	} {
		t.Run(name, func(t *testing.T) {
			do := method(t, "proto3", everyKind)
			do.refuse, do.fail = tc.refuse, tc.fail
			c := newMethods(t, do)
			c.ExitCode = tc.exitCode
			if code := c.RunWithInput(t.Context(), strings.Fields(tc.args), strings.NewReader("["), tc.stdout, io.Discard); code != tc.want {
				t.Errorf("RunWithInput() = %d, want %d", code, tc.want)
			}
		})
	}
}

// The cause of a lost answer stays in the error, and the method did start.
func TestALostAnswerKeepsItsCause(t *testing.T) {
	c := newMethods(t, method(t, "proto3", ""))
	c.ExitCode = func(err error, started bool) int {
		if !errors.Is(err, io.ErrShortWrite) || !errors.Is(err, cli.ErrNotWritten) || !started {
			t.Errorf("ExitCode(%v, %t)", err, started)
		}
		return 3
	}
	if code := c.Run(t.Context(), []string{"do"}, &shortWriter{}, io.Discard); code != 3 {
		t.Errorf("Run() = %d", code)
	}
}

// A contract can tell a refusal in its response: the response is written, and the
// application chooses the code.
func TestAnswerCode(t *testing.T) {
	always := func(code int) func(proto.Message) int { return func(proto.Message) int { return code } }
	never := func(proto.Message) int { t.Error("AnswerCode was asked"); return 75 }
	for name, tc := range map[string]struct {
		fail       error
		args       string
		stdout     io.Writer
		answerCode func(proto.Message) int
		want       int
	}{
		"the default":               {nil, "do", io.Discard, nil, cli.OK},
		"a success":                 {nil, "do", io.Discard, always(0), cli.OK},
		"a refusal in the answer":   {nil, "do", io.Discard, always(75), 75},
		"not 0 for the system":      {nil, "do", io.Discard, always(256), cli.Failed},
		"not asked about a failure": {errors.New("broken"), "do", io.Discard, never, cli.Failed},
		"a lost success":            {nil, "do", closedPipe{}, always(0), cli.Failed},
		"a lost refusal":            {nil, "do", closedPipe{}, always(75), 75},
		"lost, and 0 for a system":  {nil, "do", &shortWriter{}, always(256), cli.Failed},
		"not about help":            {nil, "do --help", io.Discard, never, cli.OK},
	} {
		t.Run(name, func(t *testing.T) {
			do := method(t, "proto3", everyKind)
			do.fail = tc.fail
			c := newMethods(t, do)
			c.AnswerCode = tc.answerCode
			if code := c.Run(t.Context(), strings.Fields(tc.args), tc.stdout, io.Discard); code != tc.want {
				t.Errorf("Run() = %d, want %d", code, tc.want)
			}
		})
	}
	do := method(t, "proto3", "")
	c := newMethods(t, do)
	var out strings.Builder
	c.AnswerCode = func(resp proto.Message) int {
		if resp == nil || out.Len() != 0 {
			t.Errorf("AnswerCode(%v) with %q written", resp, out.String())
		}
		return 75
	}
	if code := c.Run(t.Context(), []string{"do"}, &out, io.Discard); code != 75 || out.String() != "{}\n" {
		t.Errorf("Run() = %d with %q", code, out.String())
	}
}

// What a response says of the outcome is not lost with the response, whether it could
// not be written or not even be put into JSON.
func TestALostAnswerKeepsItsCode(t *testing.T) {
	const refused, lost = 77, 70
	invalid := &testapi.BalanceRequest{Account: "\xff"} // no JSON has this
	for name, tc := range map[string]struct {
		answer proto.Message
		stdout io.Writer
		code   int // of AnswerCode
		want   int
		says   string
	}{
		"a refusal and a closed pipe": {nil, closedPipe{}, refused, refused, "error: the result was not written\n"},
		"a refusal and a short write": {nil, &shortWriter{}, refused, refused, "error: the result was not written\n"},
		"a refusal that is not JSON":  {invalid, io.Discard, refused, refused, "error: the result was not written\n"},
		"a success and a closed pipe": {nil, closedPipe{}, cli.OK, lost, "error: the command succeeded, but its result was not written\n"},
		"a success that is not JSON":  {invalid, io.Discard, cli.OK, lost, "error: the command succeeded, but its result was not written\n"},
	} {
		t.Run(name, func(t *testing.T) {
			do := method(t, "proto3", "")
			if do.answer = dynamicpb.NewMessage(do.desc.Output()); tc.answer != nil {
				do.answer = tc.answer
			}
			c := newMethods(t, do)
			c.AnswerCode = func(proto.Message) int { return tc.code }
			c.ExitCode = func(err error, started bool) int {
				if tc.code != cli.OK || !errors.Is(err, cli.ErrNotWritten) || !started {
					t.Errorf("ExitCode(%v, %t)", err, started)
				}
				return lost
			}
			var says strings.Builder
			if code := c.Run(t.Context(), []string{"do"}, tc.stdout, &says); code != tc.want || says.String() != tc.says {
				t.Errorf("Run() = %d and %q, want %d and %q", code, says.String(), tc.want, tc.says)
			}
		})
	}
}

// A method that returns neither a response nor an error has failed.
func TestNoAnswer(t *testing.T) {
	for name, answer := range map[string]proto.Message{"nil": nil, "typed nil": (*testapi.BalanceResponse)(nil)} {
		do := method(t, "proto3", "")
		do.answer, do.silent = answer, true
		c := newMethods(t, do)
		c.AnswerCode = func(proto.Message) int { t.Error("AnswerCode was asked"); return cli.OK }
		c.ExitCode = func(err error, started bool) int {
			if !strings.Contains(err.Error(), "neither a response nor an error") || !started {
				t.Errorf("ExitCode(%v, %t)", err, started)
			}
			return 75
		}
		var out strings.Builder
		if code := c.Run(t.Context(), []string{"do"}, &out, io.Discard); code != 75 || out.Len() != 0 {
			t.Errorf("%s: Run() = %d with %q", name, code, out.String())
		}
	}
	do := method(t, "proto3", "")
	do.answer = &emptypb.Empty{}
	var out strings.Builder
	if code := newMethods(t, do).Run(t.Context(), []string{"do"}, &out, io.Discard); code != cli.OK || out.String() != "{}\n" {
		t.Errorf("an empty response: Run() = %d with %q", code, out.String())
	}
}
