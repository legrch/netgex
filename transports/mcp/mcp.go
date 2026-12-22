// Package mcp offers the methods of a connect.Server to assistants as tools, over
// the official MCP SDK.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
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
	// field may not be a message, because its fields would escape the list.
	Output []string
	// Session returns the context a call runs in, with the trusted caller in it. Take
	// the caller from the process or from what the SDK verified, such as
	// req.Extra.TokenInfo, and never from the arguments: the assistant writes them.
	// It runs before the interceptors, so no recovery interceptor covers its panic.
	Session func(ctx context.Context, req *mcp.CallToolRequest) context.Context
}

// Add offers methods, bound by rpc.Bind to the names of tools, on server. methods
// and tools must have the same names. Add checks everything before it adds the
// first tool, and fails for a method whose request has a field other than a
// string, a bool, an integer, an enum or a list of them.
//
// A tool is marked read-only when its method declares idempotency_level =
// NO_SIDE_EFFECTS. The mark is a hint to the assistant, not a check.
//
// A classified error reaches the assistant as its public message and any other as
// "internal error", so log the original in an interceptor.
func Add(server *mcp.Server, methods map[string]rpc.Method, tools map[string]Tool) error {
	for name := range tools {
		if _, ok := methods[name]; !ok {
			return fmt.Errorf("mcp: the tool %s has no method", name)
		}
	}
	// Handlers keep what was checked, whatever the caller does with its slices.
	tools = maps.Clone(tools)
	for name, tool := range tools {
		tool.Output = slices.Clone(tool.Output)
		tools[name] = tool
	}
	names := slices.Sorted(maps.Keys(methods))
	schemas := make(map[string]json.RawMessage, len(names))
	for _, name := range names {
		schema, err := check(name, methods[name], tools[name])
		if err != nil {
			return fmt.Errorf("mcp: %s: %w", name, err)
		}
		schemas[name] = schema
	}
	for _, name := range names {
		method, tool := methods[name], tools[name]
		server.AddTool(&mcp.Tool{
			Name: name, Description: tool.Description, InputSchema: schemas[name],
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: method.Spec().IdempotencyLevel == connect.IdempotencyNoSideEffects},
		}, handler(method, tool))
	}
	return nil
}

func check(name string, method rpc.Method, tool Tool) (json.RawMessage, error) {
	switch {
	case !toolName.MatchString(name):
		return nil, errors.New("not a name of a tool")
	case method.Descriptor() == nil:
		return nil, errors.New("the method is not bound")
	case tool.Description == "" || len(tool.Output) == 0 || tool.Session == nil:
		return nil, errors.New("a tool needs a description, output fields and a session")
	}
	for _, field := range tool.Output {
		if found := method.Descriptor().Output().Fields().ByName(protoreflect.Name(field)); found == nil || found.Message() != nil {
			return nil, fmt.Errorf("no plain response field %s", field)
		}
	}
	return schemaOf(method.Descriptor().Input())
}

func handler(method rpc.Method, tool Tool) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.Params.Arguments
		if len(args) == 0 || string(args) == "null" { // a tool without arguments
			args = json.RawMessage(`{}`)
		}
		resp, err := method.CallJSON(tool.Session(ctx, req), &connect.CallInfo{Protocol: "mcp"}, args)
		var out json.RawMessage
		if err == nil {
			out, err = narrow(resp, tool.Output)
		}
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: text(public(err))}, nil
		}
		return &mcp.CallToolResult{StructuredContent: out, Content: text(string(out))}, nil
	}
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

// narrow marshals the listed fields and nothing else. Unset fields are included:
// for an assistant a missing number is not a zero.
func narrow(resp proto.Message, output []string) (json.RawMessage, error) {
	data, err := protojson.MarshalOptions{EmitDefaultValues: true}.Marshal(resp)
	if err != nil {
		return nil, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	kept := make(map[string]json.RawMessage, len(output))
	fields := resp.ProtoReflect().Descriptor().Fields()
	for _, name := range output {
		key := fields.ByName(protoreflect.Name(name)).JSONName()
		if value, ok := all[key]; ok {
			kept[key] = value
		}
	}
	return json.Marshal(kept)
}

const stringType = "string"

// schema is the part of JSON Schema that describes one argument.
type schema struct {
	Type    string   `json:"type"`
	Items   *schema  `json:"items,omitempty"`
	Enum    []string `json:"enum,omitempty"`
	Minimum *int     `json:"minimum,omitempty"`
	Pattern string   `json:"pattern,omitempty"`
}

func schemaOf(input protoreflect.MessageDescriptor) (json.RawMessage, error) {
	properties := map[string]*schema{}
	for i := range input.Fields().Len() {
		field := input.Fields().Get(i)
		item := scalar(field)
		if item == nil || field.IsMap() {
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
// strings there. It returns nil for a kind that is not offered.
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
		return &schema{Type: "integer"}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return &schema{Type: "integer", Minimum: new(0)}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return &schema{Type: stringType, Pattern: "^-?[0-9]{1,19}$"}
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return &schema{Type: stringType, Pattern: "^[0-9]{1,20}$"}
	default:
		return nil
	}
}
