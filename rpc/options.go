package rpc

import (
	"fmt"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/internal/contract"
)

// IsInternal reports whether a method has the option netgex.api.internal: it is for your
// own services only. Netgex does not know who calls, and serves such a method on gRPC to
// whoever reaches the server: a server that opens internal methods on a network has to
// refuse callers that are not its own services. Ask IsInternal in the interceptor that
// checks access.
func IsInternal(method protoreflect.MethodDescriptor) bool { return contract.IsInternal(method) }

// Command returns the command that the option netgex.api.cli gives a method, or "" when it
// is none or CheckOptions refuses the method. Give it to Bind for transports/cli.
func Command(method protoreflect.MethodDescriptor) string {
	if contract.Check(method) != nil {
		return ""
	}
	return contract.CLI(method).GetCommand()
}

// Tool returns the name that the option netgex.api.mcp gives a method, or "" when it is no
// tool or CheckOptions refuses the method. Give it to Bind for transports/mcp.
func Tool(method protoreflect.MethodDescriptor) string {
	if contract.Check(method) != nil {
		return ""
	}
	return contract.MCP(method).GetName()
}

// CheckOptions checks the options of netgex.api of every method registered on srv. It
// fails, naming the method, when a command or a tool has no name or not a valid one, when
// two methods have the same command or the same tool, and when an internal method has the
// option netgex.api.mcp or google.api.http. A path in a separate file for grpc-gateway is
// not seen. Methods without the options pass. Call it when the services are registered,
// and treat an error as fatal.
func CheckOptions(srv *connect.Server) error {
	commands, tools := map[string]string{}, map[string]string{} // procedures by name
	for spec := range srv.Specs() {
		method, ok := spec.Schema.(protoreflect.MethodDescriptor)
		if !ok {
			continue
		}
		if err := contract.Check(method); err != nil {
			return fmt.Errorf("rpc: %w", err)
		}
		if err := claim(commands, Command(method), spec.Procedure); err != nil {
			return err
		}
		if err := claim(tools, Tool(method), spec.Procedure); err != nil {
			return err
		}
	}
	return nil
}

func claim(taken map[string]string, name, procedure string) error {
	if name == "" {
		return nil
	}
	if other, ok := taken[name]; ok {
		return fmt.Errorf("rpc: %q names both %s and %s", name, other, procedure)
	}
	taken[name] = procedure
	return nil
}
