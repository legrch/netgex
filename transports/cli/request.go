package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	requestFile = "request-file" // the flag of the whole request
	maxRequest  = 4 << 20        // bytes of its JSON
)

const (
	timestampName protoreflect.FullName = "google.protobuf.Timestamp"
	durationName  protoreflect.FullName = "google.protobuf.Duration"
)

// input is a request as the command line gave it: in flags or in a file.
type input struct {
	values map[protoreflect.FieldDescriptor][]protoreflect.Value
	file   *string
}

// parse reads the flags of a command. It reports a mistake to stderr itself.
func parse(name string, cmd *command, args []string, stderr io.Writer) (*input, error) {
	given := &input{values: map[protoreflect.FieldDescriptor][]protoreflect.Value{}}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	for _, field := range cmd.flags {
		define := flags.Func
		if field.Kind() == protoreflect.BoolKind {
			define = flags.BoolFunc
		}
		define(flagName(field), usage(field), func(text string) error {
			value, err := parseValue(field, text)
			if field.IsList() {
				given.values[field] = append(given.values[field], value)
			} else {
				given.values[field] = []protoreflect.Value{value}
			}
			return err
		})
	}
	if cmd.json {
		flags.Func(requestFile, "`file` with the whole request in protobuf JSON, or - for stdin; not with other flags", func(path string) error {
			if given.file != nil {
				return errors.New("given twice")
			}
			given.file = &path
			return nil
		})
	}
	flags.Usage = func() {
		if cmd.summary != "" {
			say(stderr, cmd.summary)
		}
		say(stderr, "Usage of "+name+":")
		flags.PrintDefaults()
		if len(cmd.jsonOnly) > 0 {
			say(stderr, "Only -"+requestFile+" can give these fields:")
		}
		for _, field := range cmd.jsonOnly {
			say(stderr, "  "+string(field.Name())+": "+typeOf(field))
		}
	}
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	var err error
	switch {
	case flags.NArg() > 0:
		err = fmt.Errorf("unexpected argument %q", flags.Arg(0))
	case given.file != nil && len(given.values) > 0:
		err = errors.New("-" + requestFile + " gives the whole request and does not mix with other flags")
	default:
		return given, nil
	}
	say(stderr, err.Error())
	return nil, err
}

// fill sets the fields given by flags.
func (in *input) fill(message proto.Message) error {
	req := message.ProtoReflect()
	for field, values := range in.values {
		for _, value := range values {
			switch {
			case field.Message() == nil && field.IsList():
				req.Mutable(field).List().Append(value)
			case field.Message() == nil:
				req.Set(field, value)
			case field.IsList():
				copyTime(req.Mutable(field).List().AppendMutable().Message(), value.Message())
			default:
				copyTime(req.Mutable(field).Message(), value.Message())
			}
		}
	}
	if proto.CheckInitialized(message) != nil { // proto3 has no required fields
		return errors.New("a required field of the request is not given")
	}
	return nil
}

// copyTime copies a Timestamp or a Duration, which have the same two fields, into
// whatever Go type the request has for it.
func copyTime(to, from protoreflect.Message) {
	from.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		to.Set(to.Descriptor().Fields().ByNumber(field.Number()), value)
		return true
	})
}

// read reads the whole request from a file, or from stdin for "-", until ctx ends.
func read(ctx context.Context, path string, stdin io.Reader) ([]byte, error) {
	if path == "-" && stdin == nil {
		return nil, errors.New("this program takes no request from stdin")
	}
	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	go func() { // opening a pipe waits for its writer, and reading waits for its end
		body, err := readAll(path, stdin)
		done <- result{body, err}
	}()
	select {
	case r := <-done:
		return r.body, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func readAll(path string, from io.Reader) ([]byte, error) {
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = file.Close() }()
		from = file
	}
	body, err := io.ReadAll(io.LimitReader(from, maxRequest+1))
	if err == nil && len(body) > maxRequest {
		err = fmt.Errorf("it is larger than %d bytes", maxRequest)
	}
	return body, err
}

var position = regexp.MustCompile(`\(line \d+:\d+\)`)

// unmarshal reports where the JSON is wrong, but not what is there: the text of
// protojson can have a value in it, and this is the way to give a secret.
func unmarshal(body []byte, req proto.Message) error {
	err := protojson.Unmarshal(body, req)
	if err == nil {
		return nil
	}
	text := fmt.Sprintf("the request is not a %s in protobuf JSON", req.ProtoReflect().Descriptor().FullName())
	if at := position.FindString(err.Error()); at != "" {
		text += " " + at
	}
	return errors.New(text)
}

func flagName(field protoreflect.FieldDescriptor) string {
	return strings.ReplaceAll(string(field.Name()), "_", "-")
}

func supported(field protoreflect.FieldDescriptor) bool {
	if name := flagName(field); name == "h" || name == "help" || strings.HasPrefix(name, "-") {
		return false
	}
	// The members of a oneof exclude each other, and flags cannot say so.
	if oneof := field.ContainingOneof(); oneof != nil && !oneof.IsSynthetic() {
		return false
	}
	switch field.Kind() {
	case protoreflect.MessageKind:
		name := field.Message().FullName()
		return name == timestampName || name == durationName
	case protoreflect.BytesKind, protoreflect.GroupKind:
		return false
	default:
		return true
	}
}

// usage describes the value of a flag in the help.
func usage(field protoreflect.FieldDescriptor) string {
	text := field.Kind().String()
	if message := field.Message(); message != nil {
		text = "duration, such as 1h30m"
		if message.FullName() == timestampName {
			text = "time, such as 2006-01-02T15:04:05Z"
		}
	}
	if field.IsList() {
		text += "; repeat the flag for more"
	}
	return text
}

// typeOf names the type of a field as its contract does.
func typeOf(field protoreflect.FieldDescriptor) string {
	if field.IsMap() {
		return "map<" + typeOf(field.MapKey()) + ", " + typeOf(field.MapValue()) + ">"
	}
	text := field.Kind().String()
	switch {
	case field.Message() != nil:
		text = string(field.Message().FullName())
	case field.Enum() != nil:
		text = string(field.Enum().FullName())
	}
	if field.IsList() {
		text = "repeated " + text
	}
	return text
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
	case protoreflect.FloatKind:
		v, err := strconv.ParseFloat(text, short)
		return protoreflect.ValueOfFloat32(float32(v)), err
	case protoreflect.DoubleKind:
		v, err := strconv.ParseFloat(text, long)
		return protoreflect.ValueOfFloat64(v), err
	case protoreflect.MessageKind:
		return parseTime(field, text)
	default:
		return protoreflect.Value{}, errors.New("not supported as a flag")
	}
}

// parseTime reads a Timestamp or a Duration.
func parseTime(field protoreflect.FieldDescriptor, text string) (protoreflect.Value, error) {
	if field.Message().FullName() == durationName {
		v, err := time.ParseDuration(text)
		return protoreflect.ValueOfMessage(durationpb.New(v).ProtoReflect()), err
	}
	v, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return protoreflect.Value{}, errors.New("not a time in RFC 3339")
	}
	value := timestamppb.New(v)
	return protoreflect.ValueOfMessage(value.ProtoReflect()), value.CheckValid()
}
