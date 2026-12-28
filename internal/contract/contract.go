// Package contract reads what the options of netgex.api say about a method.
package contract

import (
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	netgexpb "github.com/legrch/netgex/proto/netgex/api"
)

// CLI returns the option netgex.api.cli of a method, or nil.
func CLI(method protoreflect.MethodDescriptor) *netgexpb.Cli {
	option, _ := get(method, netgexpb.E_Cli).(*netgexpb.Cli)
	return option
}

// MCP returns the option netgex.api.mcp of a method, or nil.
func MCP(method protoreflect.MethodDescriptor) *netgexpb.Mcp {
	option, _ := get(method, netgexpb.E_Mcp).(*netgexpb.Mcp)
	return option
}

// IsInternal reports whether a method has the option netgex.api.internal. A method whose
// options cannot be read counts as one: Check refuses it, and whoever does not ask Check
// must not open it.
func IsInternal(method protoreflect.MethodDescriptor) bool {
	options, err := read(method)
	return err != nil || proto.HasExtension(options, netgexpb.E_Internal)
}

func has(method protoreflect.MethodDescriptor, option protoreflect.ExtensionType) bool {
	options, err := read(method)
	return err == nil && proto.HasExtension(options, option)
}

func get(method protoreflect.MethodDescriptor, option protoreflect.ExtensionType) any {
	if !has(method, option) {
		return nil
	}
	options, _ := read(method)
	return proto.GetExtension(options, option)
}

// read returns the options of a method with the extensions as this package knows them. A
// contract loaded at run time, from a descriptor set or from another program, can have
// them as unknown fields or as dynamic messages: those are decoded again.
func read(method protoreflect.MethodDescriptor) (*descriptorpb.MethodOptions, error) {
	if method == nil {
		return nil, nil //nolint:nilnil // no method has no options
	}
	options, ok := method.Options().(*descriptorpb.MethodOptions)
	if !ok || options == nil {
		return nil, nil //nolint:nilnil // no options
	}
	if known(options) {
		return options, nil
	}
	wire, err := proto.MarshalOptions{AllowPartial: true}.Marshal(options)
	if err != nil {
		return nil, fmt.Errorf("%s has options that cannot be read: %w", Procedure(method), err)
	}
	decoded := new(descriptorpb.MethodOptions)
	if err := (proto.UnmarshalOptions{AllowPartial: true}).Unmarshal(wire, decoded); err != nil {
		return nil, fmt.Errorf("%s has options that cannot be read: %w", Procedure(method), err)
	}
	return decoded, nil
}

func known(options *descriptorpb.MethodOptions) bool {
	if len(options.ProtoReflect().GetUnknown()) > 0 {
		return false
	}
	generated := true
	options.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.IsExtension() && field.Message() != nil && !field.IsList() && !field.IsMap() {
			_, dynamic := value.Message().Interface().(*dynamicpb.Message)
			generated = !dynamic
		}
		return generated
	})
	return generated
}

// Check fails, naming the method, when its options are wrong or contradict each other.
func Check(method protoreflect.MethodDescriptor) error {
	if _, err := read(method); err != nil {
		return err
	}
	if option := CLI(method); option != nil && !IsCommand(option.GetCommand()) {
		return fmt.Errorf("%s has the command %q, which is not a command name", Procedure(method), option.GetCommand())
	}
	if option := MCP(method); option != nil && !IsTool(option.GetName()) {
		return fmt.Errorf("%s has the tool %q, which is not a name of a tool", Procedure(method), option.GetName())
	}
	for _, outside := range []protoreflect.ExtensionType{annotations.E_Http, netgexpb.E_Mcp} {
		if IsInternal(method) && has(method, outside) {
			return fmt.Errorf("%s is internal and cannot have the option %s", Procedure(method), nameOf(outside))
		}
	}
	return nil
}

// IsCommand reports whether name is one or more words with one space between them, and
// none that looks like a flag.
func IsCommand(name string) bool {
	return name != "" && strings.Join(strings.Fields(name), " ") == name &&
		!strings.HasPrefix(name, "-") && !strings.Contains(name, " -")
}

// tool is what assistants accept, narrower than the specification.
var tool = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// IsTool reports whether name may be the name of a tool.
func IsTool(name string) bool { return tool.MatchString(name) }

// CheckCLI fails, naming the method, when its options fail Check, or when it has options
// of netgex.api and not cli. A method without any passes. The transports ask this and its
// siblings before they make a method callable: the name of a method comes from a function
// of the application, which may not look at the options.
func CheckCLI(method protoreflect.MethodDescriptor) error { return check(method, netgexpb.E_Cli) }

// CheckMCP is CheckCLI for mcp.
func CheckMCP(method protoreflect.MethodDescriptor) error { return check(method, netgexpb.E_Mcp) }

// CheckSchedule is CheckCLI for schedule.
func CheckSchedule(method protoreflect.MethodDescriptor) error {
	return check(method, netgexpb.E_Schedule)
}

func check(method protoreflect.MethodDescriptor, opens protoreflect.ExtensionType) error {
	if err := Check(method); err != nil {
		return err
	}
	if has(method, opens) {
		return nil
	}
	for _, other := range []protoreflect.ExtensionType{netgexpb.E_Internal, netgexpb.E_Cli, netgexpb.E_Schedule, netgexpb.E_Mcp} {
		if has(method, other) {
			return fmt.Errorf("%s has the option %s and not %s", Procedure(method), nameOf(other), nameOf(opens))
		}
	}
	return nil
}

func nameOf(option protoreflect.ExtensionType) protoreflect.FullName {
	return option.TypeDescriptor().FullName()
}

// CheckGRPC is Check for a method that a gRPC server serves. A service without a
// descriptor in this process has no options.
func CheckGRPC(service, method string) error {
	found, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service))
	if err != nil {
		return nil //nolint:nilerr // see above
	}
	described, ok := found.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil
	}
	contract := described.Methods().ByName(protoreflect.Name(method))
	if contract == nil {
		return nil
	}
	return Check(contract)
}

// Procedure returns the name of a method as calls have it.
func Procedure(method protoreflect.MethodDescriptor) string {
	return "/" + string(method.Parent().FullName()) + "/" + string(method.Name())
}
