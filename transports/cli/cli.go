// Package cli runs unary methods, such as those of a connect.Server, as commands
// of a program.
//
// The name of a command is the key of the map the application gives. rpc.Command reads it
// in the option netgex.api.cli of the contract, and a function of your own given to
// rpc.Bind can take it from elsewhere. The summary in that option is shown in the help.
//
// The fields of a request are flags, and FILE in --request-file FILE is the whole
// request in protobuf JSON, for what a flag cannot express. Other processes can see
// a command line, and a shell keeps it: give a password or a token with
// --request-file -, which reads stdin, and not with a flag.
//
// Streaming methods, a handshake over stdin and inherited file descriptors are out
// of scope: write such a command yourself, for example with package command.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/contract"
	"github.com/legrch/netgex/rpc"
)

// Exit codes of Run.
const (
	OK     = 0  // the method succeeded and its response is on stdout; AnswerCode can choose another code
	Failed = 1  // the method was refused or failed, or its response was not written
	Usage  = 64 // the command line or the request is wrong and no method ran; not 2, which a Go program that panics exits with
)

// ErrNotWritten is in the error ExitCode gets when the method succeeded, but its
// response was not written: the effect happened and the answer was lost. A response that
// AnswerCode takes for something else than a success does not come with it.
var ErrNotWritten = errors.New("cli: the command succeeded, but its result was not written")

// Method is what a command needs of a unary method. rpc.Method is one, and an
// application can put a client of another process behind it.
type Method interface {
	Descriptor() protoreflect.MethodDescriptor
	// Call calls the method once. It makes the request and passes it to decode,
	// which fills it, at most once and never after Call returned. When decode fails,
	// Call returns without calling the method. Whatever can fail before the method
	// may start, such as connecting, belongs before decode: ExitCode is told that
	// the method started once decode returned nil. The error decides what the user
	// sees, as for Run, so a client keeps the classified errors of errx. Without an
	// error there is a response; nil is a failure of Call, and no empty response.
	Call(ctx context.Context, info *connect.CallInfo, decode func(proto.Message) error) (proto.Message, error)
}

// Commands are the methods a program offers on its command line.
type Commands struct {
	// ExitCode, when set, chooses the exit code after an error in place of Failed.
	// It gets the original error and whether the method had started. One that had not
	// has no effect; one that had may have taken effect, unless the error says that it
	// did not. The error matches ErrNotWritten when the method succeeded, also by
	// AnswerCode, and only its response was lost. ExitCode is not asked about a wrong command line or request,
	// which is always Usage. A code that a system would report as success, 0 or a
	// multiple of 256, becomes Failed. Set it before the first Run.
	ExitCode func(err error, started bool) int

	// AnswerCode, when set, chooses the exit code of a response, for a contract that
	// tells a refusal or an unknown outcome in a field of its response and not as an
	// error. OK is the code of a response that is a success; a multiple of 256, which a
	// system would report as 0, becomes Failed. It is asked before the response is
	// written and must not change it. Its code stands when the response is then not
	// written, except OK: ExitCode is asked about ErrNotWritten in that case. Set it
	// before the first Run.
	AnswerCode func(resp proto.Message) int

	methods map[string]command
	names   []string
}

// command is a method with the ways its request can be given.
type command struct {
	Method
	summary  string // of the contract, or empty
	flags    []protoreflect.FieldDescriptor
	jsonOnly []protoreflect.FieldDescriptor // the fields that cannot be flags
	json     bool                           // whether the command has the flag requestFile
}

// New checks the methods bound to command names, such as "plan show". The fields
// of a request become flags: workspace_id is --workspace-id. A field may be a
// string, a bool, a number, an enum, which takes the name of its value, a
// google.protobuf.Timestamp in RFC 3339 or a google.protobuf.Duration such as
// 1h30m. The flag of a repeated field adds one element each time. A field with
// presence is set when its flag is given, even to an empty value.
//
// Every command also has --request-file, whose file, or stdin for "-", holds the
// whole request in protobuf JSON, at most 4 MiB. It does not mix with other flags.
// It is the only way to give any other field: a message, a map, bytes, a member of a
// oneof, or one named like the flags that show help. The help of the command lists
// those.
//
// A field request_file of the contract keeps its flag, and the command then has no
// other --request-file. New fails when such a request also has a field that is no
// flag, so that no field is silently out of reach.
func New(methods map[string]rpc.Method) (*Commands, error) {
	open := make(map[string]Method, len(methods))
	for name, method := range methods {
		open[name] = method
	}
	return NewMethods(open)
}

// NewMethods is New for methods that are not all on a connect.Server of this
// process, such as one that a running program owns the state of. Both fail for a method
// that has options of netgex.api and not cli, whatever its name comes from.
func NewMethods(methods map[string]Method) (*Commands, error) {
	c := &Commands{methods: make(map[string]command, len(methods)), names: slices.Sorted(maps.Keys(methods))}
	for name, method := range methods {
		if !contract.IsCommand(name) {
			return nil, fmt.Errorf("cli: %q is not a command name", name)
		}
		if method == nil || method.Descriptor() == nil {
			return nil, fmt.Errorf("cli: the method of %q is not bound", name)
		}
		if err := contract.CheckCLI(method.Descriptor()); err != nil {
			return nil, fmt.Errorf("cli: %w", err)
		}
		cmd := command{Method: method, json: true, summary: contract.CLI(method.Descriptor()).GetSummary()}
		fields := method.Descriptor().Input().Fields()
		for i := range fields.Len() {
			field := fields.Get(i)
			if !supported(field) {
				cmd.jsonOnly = append(cmd.jsonOnly, field)
				continue
			}
			cmd.flags = append(cmd.flags, field)
			if flagName(field) == requestFile {
				cmd.json = false
			}
		}
		if !cmd.json && len(cmd.jsonOnly) > 0 {
			return nil, fmt.Errorf("cli: %q: the field %s cannot be a flag, and another field takes --%s",
				name, cmd.jsonOnly[0].FullName(), requestFile)
		}
		c.methods[name] = cmd
	}
	return c, nil
}

// Run runs the command named by args, without the program's name, and returns the
// exit code. Only a response goes to stdout, as one line of protobuf JSON with
// unset fields included; everything else goes to stderr. A classified error shows
// its public message and any other shows "internal error", so log the original in
// an interceptor.
//
// A response that was not written gives Failed, or the code of ExitCode or AnswerCode,
// after the method took effect, and never OK. When stdout is the one of the process and its reader left,
// SIGPIPE ends the process before Run can say so, unless the program notifies that
// signal.
//
// Run has no stdin, so it refuses --request-file -. See RunWithInput.
func (c *Commands) Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return c.RunWithInput(ctx, args, nil, stdout, stderr)
}

// RunWithInput is Run for a program that lets a request come from stdin. It reads
// stdin only for --request-file -, to its end and before it calls the method. When
// ctx ends first it returns and leaves that read behind, as nothing can stop it.
func (c *Commands) RunWithInput(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	name, ok := c.match(args)
	if !ok {
		say(stderr, "unknown command, expected one of:")
		for _, name := range c.names {
			line := "  " + name
			if summary := c.methods[name].summary; summary != "" {
				line += ": " + summary
			}
			say(stderr, line)
		}
		return Usage
	}
	cmd := c.methods[name]
	given, err := parse(name, &cmd, args[len(strings.Fields(name)):], stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return OK
	case err != nil:
		return Usage
	}
	fill := given.fill
	if given.file != nil {
		body, unread := read(ctx, *given.file, stdin)
		switch {
		case unread != nil && ctx.Err() != nil:
			return c.failed(stderr, ctx.Err(), false)
		case unread != nil:
			say(stderr, "the request was not read: "+unread.Error())
			return Usage
		}
		fill = func(req proto.Message) error { return unmarshal(body, req) }
	}
	var wrong error // both are written by the decoder, which ends before Call returns
	started := false
	resp, err := cmd.Call(ctx, &connect.CallInfo{Protocol: "cli"}, func(req proto.Message) error {
		wrong = fill(req)
		started = wrong == nil
		return wrong
	})
	switch {
	case wrong != nil:
		say(stderr, wrong.Error())
		return Usage
	case err != nil:
		return c.failed(stderr, err, started)
	case resp == nil || !resp.ProtoReflect().IsValid(): // protobuf JSON writes it as {}
		return c.failed(stderr, fmt.Errorf("cli: %s returned neither a response nor an error", cmd.Descriptor().FullName()), started)
	}
	return c.answered(stdout, stderr, resp)
}

// answered writes a response and returns its exit code. What the response says of the
// outcome is read first, so that it is not lost with the response.
func (c *Commands) answered(stdout, stderr io.Writer, resp proto.Message) int {
	code := OK
	if c.AnswerCode != nil {
		if code = c.AnswerCode(resp); code != OK && code&reported == 0 {
			code = Failed
		}
	}
	err := write(stdout, resp)
	switch {
	case err == nil:
		return code
	case code != OK:
		say(stderr, "error: the result was not written")
		return code
	}
	say(stderr, "error: the command succeeded, but its result was not written")
	return c.exitCode(fmt.Errorf("%w: %w", ErrNotWritten, err), true)
}

func (c *Commands) failed(stderr io.Writer, err error, started bool) int {
	message := "internal error"
	if failure, ok := errx.Find(err); ok {
		message = failure.Message()
	}
	say(stderr, "error: "+message)
	return c.exitCode(err, started)
}

const reported = 0xff // the part of an exit code that Unix keeps

func (c *Commands) exitCode(err error, started bool) int {
	if c.ExitCode == nil {
		return Failed
	}
	if code := c.ExitCode(err, started); code&reported != 0 {
		return code
	}
	return Failed
}

// match finds the longest command name args begin with, so that "plan show" is
// never taken for "plan".
func (c *Commands) match(args []string) (string, bool) {
	best, words := "", 0
	for _, name := range c.names {
		if want := strings.Fields(name); len(want) > words && len(args) >= len(want) && slices.Equal(args[:len(want)], want) {
			best, words = name, len(want)
		}
	}
	return best, words > 0
}

func write(stdout io.Writer, resp proto.Message) error {
	out, err := protojson.MarshalOptions{EmitDefaultValues: true}.Marshal(resp)
	if err != nil {
		return err
	}
	var line bytes.Buffer
	err = json.Compact(&line, out) // protojson varies its spaces on purpose
	if err != nil {
		return err
	}
	line.WriteByte('\n')
	n, err := stdout.Write(line.Bytes())
	if err == nil && n != line.Len() {
		err = io.ErrShortWrite
	}
	return err
}

func say(stderr io.Writer, line string) { _, _ = fmt.Fprintln(stderr, line) }
