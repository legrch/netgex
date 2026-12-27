// Package mcp offers the methods of a connect.Server to assistants as tools, over
// the official MCP SDK.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/interceptors/recovery"
	"github.com/legrch/netgex/internal/contract"
	"github.com/legrch/netgex/internal/safe"
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
	"github.com/legrch/netgex/rpc"
)

// toolName is what assistants accept, narrower than the specification.
var toolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Tool says how a method is offered. Every field is required.
type Tool struct {
	// Description tells the assistant what the tool does and when to use it.
	Description string
	// Output lists the response fields the assistant sees, by their names in the
	// contract. No other field leaves the process, one added later included. A
	// field may not be a message, because its fields would escape the list, except
	// a single google.protobuf.Timestamp: it is sent as an RFC 3339 string in UTC,
	// and left out when it is not set. A time outside the range of the type fails
	// the call.
	Output []string
	// Session returns the context a call runs in, with the trusted caller in it. Take
	// the caller from the process or from what the SDK verified, such as
	// req.Extra.TokenInfo, and never from the arguments: the assistant writes them.
	// When there is no caller, return ctx as it is, so that access is refused.
	//
	// It runs on every call that reaches the tool, before the method's arguments and
	// access are checked, so a call refused there has its effects too. For a tool
	// that must not write, look the caller up without a write, such as an update of
	// the time last seen.
	Session func(ctx context.Context, req *mcp.CallToolRequest) context.Context
}

// Add offers methods, bound by rpc.Bind to the names of tools, on server. methods
// and tools must have the same names. Add checks everything before it adds the
// first tool, and fails for a method whose request has a field other than a
// string, a bool, an integer, an enum or a list of them, and for one whose option
// netgex.rpc.v1.method does not list MCP.
//
// A tool that server already has under the same name is replaced, as by its AddTool,
// which does not tell. To offer the tools of several modules, collect them first,
// refuse a name that comes twice, and call Add once.
//
// A tool is marked read-only when its method declares idempotency_level =
// NO_SIDE_EFFECTS. The mark is a hint to the assistant, not a check.
//
// A classified error reaches the assistant as its public message and any other as
// "internal error", so log the original in an interceptor.
//
// onPanic gets a panic outside the interceptors, such as one of Session, which
// would otherwise end the process: the SDK recovers none. The assistant sees an
// internal error, and the outcome of an action is unknown.
func Add(server *mcp.Server, methods map[string]rpc.Method, tools map[string]Tool, onPanic recovery.Report) error {
	if onPanic == nil {
		return errors.New("mcp: a report of panics is needed")
	}
	for name := range tools {
		if _, ok := methods[name]; !ok {
			return fmt.Errorf("mcp: the tool %s has no method", name)
		}
	}
	names := slices.Sorted(maps.Keys(methods))
	offers := make([]*offer, len(names))
	for i, name := range names {
		var err error
		if offers[i], err = newOffer(name, methods[name], tools[name], onPanic); err != nil {
			return fmt.Errorf("mcp: %s: %w", name, err)
		}
	}
	for i, name := range names {
		o := offers[i]
		server.AddTool(&mcp.Tool{
			Name: name, Description: o.description, InputSchema: o.input,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: o.method.Spec().IdempotencyLevel == connect.IdempotencyNoSideEffects},
		}, o.handle)
	}
	return nil
}

// offer is a tool as it was checked. It shares nothing with the caller of Add.
type offer struct {
	method      rpc.Method
	description string
	input       json.RawMessage
	output      []protoreflect.FieldDescriptor
	session     func(context.Context, *mcp.CallToolRequest) context.Context
	onPanic     recovery.Report
}

func newOffer(name string, method rpc.Method, tool Tool, onPanic recovery.Report) (*offer, error) {
	closed := contract.CheckTransport(method.Descriptor(), rpcv1.Transport_TRANSPORT_MCP)
	switch {
	case !toolName.MatchString(name):
		return nil, errors.New("not a name of a tool")
	case method.Descriptor() == nil:
		return nil, errors.New("the method is not bound")
	case closed != nil:
		return nil, closed
	case tool.Description == "" || len(tool.Output) == 0 || tool.Session == nil:
		return nil, errors.New("a tool needs a description, output fields and a session")
	case specialJSON(method.Descriptor().Input()) || specialJSON(method.Descriptor().Output()):
		return nil, errors.New("the request or the response is not an object in protobuf JSON")
	}
	o := &offer{method: method, description: tool.Description, session: tool.Session, onPanic: onPanic}
	for _, name := range tool.Output {
		field := method.Descriptor().Output().Fields().ByName(protoreflect.Name(name))
		if field == nil || field.Message() != nil && !singleTime(field) {
			return nil, fmt.Errorf("no plain response field %s", name)
		}
		o.output = append(o.output, field)
	}
	var err error
	o.input, err = schemaOf(method.Descriptor().Input())
	return o, err
}

// singleTime reports a field that is one Timestamp, which protobuf JSON writes as a
// string.
func singleTime(field protoreflect.FieldDescriptor) bool {
	return !field.IsList() && field.Message() != nil && field.Message().FullName() == timestampName
}

// specialJSON reports a type such as Timestamp or StringValue, which protobuf JSON
// does not write as an object of its fields.
func specialJSON(message protoreflect.MessageDescriptor) bool {
	switch message.FullName() {
	case "google.protobuf.Any", timestampName, "google.protobuf.Duration", "google.protobuf.FieldMask",
		"google.protobuf.Struct", "google.protobuf.Value", "google.protobuf.ListValue",
		"google.protobuf.BoolValue", "google.protobuf.StringValue", "google.protobuf.BytesValue",
		"google.protobuf.Int32Value", "google.protobuf.UInt32Value", "google.protobuf.Int64Value", "google.protobuf.UInt64Value",
		"google.protobuf.FloatValue", "google.protobuf.DoubleValue":
		return true
	}
	return false
}

func (o *offer) handle(ctx context.Context, req *mcp.CallToolRequest) (res *mcp.CallToolResult, err error) {
	safe.Call(func() { res = o.call(ctx, req) }, func(value any, stack []byte) {
		res = failed("internal error")
		safe.Call(func() { o.onPanic(ctx, o.method.Spec().Procedure, value, stack) }, func(any, []byte) {})
	})
	return res, nil
}

func (o *offer) call(ctx context.Context, req *mcp.CallToolRequest) *mcp.CallToolResult {
	args := req.Params.Arguments
	if len(args) == 0 || string(args) == "null" { // a tool without arguments
		args = json.RawMessage(`{}`)
	}
	resp, err := o.method.CallJSON(o.session(ctx, req), &connect.CallInfo{Protocol: "mcp"}, args)
	var out json.RawMessage
	if err == nil {
		out, err = o.narrow(resp)
	}
	if err != nil {
		return failed(public(err))
	}
	return &mcp.CallToolResult{StructuredContent: out, Content: text(string(out))}
}

func failed(message string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: text(message)}
}

func text(s string) []mcp.Content { return []mcp.Content{&mcp.TextContent{Text: s}} }

func public(err error) string {
	if rpc.IsInvalidParams(err) {
		return "invalid arguments"
	}
	if failure, ok := errx.Find(err); ok {
		return failure.Message()
	}
	return "internal error"
}

// narrow marshals the listed fields and nothing else. The other fields do not
// even reach the marshaler, so none of them can fail a call that succeeded. A
// field that is not set is included with its zero, unless it is optional or a time.
func (o *offer) narrow(resp proto.Message) (json.RawMessage, error) {
	from := resp.ProtoReflect()
	if from.Descriptor() != o.method.Descriptor().Output() {
		return nil, fmt.Errorf("mcp: the response is a %s", from.Descriptor().FullName())
	}
	listed := from.New()
	for _, field := range o.output {
		if from.Has(field) {
			listed.Set(field, from.Get(field))
		}
	}
	data, err := protojson.MarshalOptions{EmitDefaultValues: true, AllowPartial: true}.Marshal(listed.Interface())
	if err != nil {
		return nil, err
	}
	var all map[string]json.RawMessage // with the zeros of the other fields
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	kept := make(map[string]json.RawMessage, len(o.output))
	for _, field := range o.output {
		if value, ok := all[field.JSONName()]; ok {
			kept[field.JSONName()] = value
		}
	}
	return json.Marshal(kept)
}

const (
	stringType    = "string"
	timestampName = "google.protobuf.Timestamp"
)

// schema is the part of JSON Schema that describes one argument.
type schema struct {
	Type    string   `json:"type"`
	Items   *schema  `json:"items,omitempty"`
	Enum    []string `json:"enum,omitempty"`
	Minimum *int64   `json:"minimum,omitempty"`
	Maximum *int64   `json:"maximum,omitempty"`
	Pattern string   `json:"pattern,omitempty"`
}

func schemaOf(input protoreflect.MessageDescriptor) (json.RawMessage, error) {
	properties := map[string]*schema{}
	for i := range input.Fields().Len() {
		field := input.Fields().Get(i)
		item := scalar(field)
		// The schema would not say that a field is required or excludes another.
		choice := field.ContainingOneof() != nil && !field.ContainingOneof().IsSynthetic()
		if item == nil || field.IsMap() || choice || field.Cardinality() == protoreflect.Required {
			return nil, fmt.Errorf("the request field %s cannot be an argument", field.Name())
		}
		if field.IsList() {
			item = &schema{Type: "array", Items: item}
		}
		properties[field.JSONName()] = item
	}
	return json.Marshal(map[string]any{"type": "object", "properties": properties, "additionalProperties": false})
}

// scalar describes one value the way protobuf JSON writes it: 64-bit integers are
// strings there. A pattern gives their form, and the decoder checks their range.
// It returns nil for a kind that is not offered.
func scalar(field protoreflect.FieldDescriptor) *schema {
	switch field.Kind() {
	case protoreflect.StringKind:
		return &schema{Type: stringType}
	case protoreflect.BoolKind:
		return &schema{Type: "boolean"}
	case protoreflect.EnumKind:
		values := field.Enum().Values()
		names := make([]string, values.Len())
		for i := range names {
			names[i] = string(values.Get(i).Name())
		}
		return &schema{Type: stringType, Enum: names}
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return &schema{Type: "integer", Minimum: new(int64(math.MinInt32)), Maximum: new(int64(math.MaxInt32))}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return &schema{Type: "integer", Minimum: new(int64(0)), Maximum: new(int64(math.MaxUint32))}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return &schema{Type: stringType, Pattern: "^(0|-?[1-9][0-9]{0,18})$"}
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return &schema{Type: stringType, Pattern: "^(0|[1-9][0-9]{0,19})$"}
	default:
		return nil
	}
}
