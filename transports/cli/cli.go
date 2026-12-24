// Package cli runs the methods of a connect.Server as commands of a program.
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
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/rpc"
)

// Exit codes of Run.
const (
	OK     = 0  // the method succeeded and its response is on stdout
	Failed = 1  // the method was refused or failed, or its response was not written
	Usage  = 64 // the command line is wrong and nothing ran; not 2, which a Go program that panics exits with
)

// Commands are the methods a program offers on its command line.
type Commands struct {
	methods map[string]rpc.Method
	names   []string
}

// New checks the methods bound to command names, such as "plan show". The fields
// of a request become flags: workspace_id is --workspace-id. A field may be a
// string, a bool, an integer or an enum, which takes the name of its value. New
// fails for a request with any other field, so that no field is silently out of
// reach, and for a field named like the flags that show help.
func New(methods map[string]rpc.Method) (*Commands, error) {
	for name, method := range methods {
		words := strings.Fields(name)
		if len(words) == 0 || strings.Join(words, " ") != name || strings.HasPrefix(name, "-") || strings.Contains(name, " -") {
			return nil, fmt.Errorf("cli: %q is not a command name", name)
		}
		if method.Descriptor() == nil {
			return nil, fmt.Errorf("cli: the method of %q is not bound", name)
		}
		fields := method.Descriptor().Input().Fields()
		for i := range fields.Len() {
			if field := fields.Get(i); !supported(field) {
				return nil, fmt.Errorf("cli: %q: the field %s cannot be a flag", name, field.FullName())
			}
		}
	}
	return &Commands{methods: maps.Clone(methods), names: slices.Sorted(maps.Keys(methods))}, nil
}

// Run runs the command named by args, without the program's name, and returns the
// exit code. Only a response goes to stdout, as one line of protobuf JSON with
// unset fields included; everything else goes to stderr. A classified error shows
// its public message and any other shows "internal error", so log the original in
// an interceptor.
//
// A response that was not written gives Failed after the method took effect. When
// stdout is the one of the process and its reader left, SIGPIPE ends the process
// before Run can say so, unless the program notifies that signal.
func (c *Commands) Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	name, ok := c.match(args)
	if !ok {
		say(stderr, "unknown command, expected one of:")
		for _, name := range c.names {
			say(stderr, "  "+name)
		}
		return Usage
	}
	method := c.methods[name]
	fill, err := parse(name, method.Descriptor().Input().Fields(), args[len(strings.Fields(name)):], stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return OK
	case err != nil:
		return Usage
	}
	resp, err := method.Call(ctx, &connect.CallInfo{Protocol: "cli"}, func(req proto.Message) error {
		fill(req.ProtoReflect())
		return nil
	})
	if err != nil {
		message := "internal error"
		if failure, ok := errx.Find(err); ok {
			message = failure.Message()
		}
		say(stderr, "error: "+message)
		return Failed
	}
	if err := write(stdout, resp); err != nil {
		say(stderr, "error: the command succeeded, but its result was not written")
		return Failed
	}
	return OK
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

// parse reads flags into a function that sets the fields given. It reports a
// mistake to stderr itself.
func parse(name string, fields protoreflect.FieldDescriptors, args []string, stderr io.Writer) (func(protoreflect.Message), error) {
	given := map[protoreflect.FieldDescriptor]protoreflect.Value{}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	for i := range fields.Len() {
		field := fields.Get(i)
		define := flags.Func
		if field.Kind() == protoreflect.BoolKind {
			define = flags.BoolFunc
		}
		define(flagName(field), field.Kind().String(), func(text string) error {
			value, err := parseValue(field, text)
			given[field] = value
			return err
		})
	}
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	if flags.NArg() > 0 {
		err := fmt.Errorf("unexpected argument %q", flags.Arg(0))
		say(stderr, err.Error())
		return nil, err
	}
	return func(req protoreflect.Message) {
		for field, value := range given {
			req.Set(field, value)
		}
	}, nil
}

func flagName(field protoreflect.FieldDescriptor) string {
	return strings.ReplaceAll(string(field.Name()), "_", "-")
}

func supported(field protoreflect.FieldDescriptor) bool {
	// A required field, which proto3 does not have, would need a check of its own.
	if field.Cardinality() != protoreflect.Optional {
		return false
	}
	if name := flagName(field); name == "h" || name == "help" || strings.HasPrefix(name, "-") {
		return false
	}
	// The members of a oneof exclude each other, and flags cannot say so.
	if oneof := field.ContainingOneof(); oneof != nil && !oneof.IsSynthetic() {
		return false
	}
	switch field.Kind() {
	case protoreflect.FloatKind, protoreflect.DoubleKind, protoreflect.BytesKind, protoreflect.MessageKind, protoreflect.GroupKind:
		return false
	default:
		return true
	}
}

func parseValue(field protoreflect.FieldDescriptor, text string) (protoreflect.Value, error) {
	const decimal, short, long = 10, 32, 64
	switch field.Kind() {
	case protoreflect.StringKind:
		if !utf8.ValidString(text) {
			return protoreflect.Value{}, errors.New("not valid UTF-8")
		}
		return protoreflect.ValueOfString(text), nil
	case protoreflect.BoolKind:
		v, err := strconv.ParseBool(text)
		return protoreflect.ValueOfBool(v), err
	case protoreflect.EnumKind:
		value := field.Enum().Values().ByName(protoreflect.Name(text))
		if value == nil {
			return protoreflect.Value{}, fmt.Errorf("not a value of %s", field.Enum().Name())
		}
		return protoreflect.ValueOfEnum(value.Number()), nil
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		v, err := strconv.ParseInt(text, decimal, short)
		return protoreflect.ValueOfInt32(int32(v)), err
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		v, err := strconv.ParseInt(text, decimal, long)
		return protoreflect.ValueOfInt64(v), err
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		v, err := strconv.ParseUint(text, decimal, short)
		return protoreflect.ValueOfUint32(uint32(v)), err
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		v, err := strconv.ParseUint(text, decimal, long)
		return protoreflect.ValueOfUint64(v), err
	default:
		return protoreflect.Value{}, errors.New("not supported as a flag")
	}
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
