package rpc_test

import (
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	netgexpb "github.com/legrch/netgex/proto/netgex/api"
	"github.com/legrch/netgex/rpc"
)

const plans = "/acme.v1.Plans/"

type option func(*descriptorpb.MethodOptions)

func internal(o *descriptorpb.MethodOptions) {
	proto.SetExtension(o, netgexpb.E_Internal, &netgexpb.Internal{})
}

func scheduled(o *descriptorpb.MethodOptions) {
	proto.SetExtension(o, netgexpb.E_Schedule, &netgexpb.Schedule{})
}

func path(o *descriptorpb.MethodOptions) {
	proto.SetExtension(o, annotations.E_Http, &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/plan"}})
}

func command(name string) option {
	return func(o *descriptorpb.MethodOptions) {
		proto.SetExtension(o, netgexpb.E_Cli, &netgexpb.Cli{Command: name})
	}
}

func tool(name string) option {
	return func(o *descriptorpb.MethodOptions) { proto.SetExtension(o, netgexpb.E_Mcp, &netgexpb.Mcp{Name: name}) }
}

// describe makes the service acme.v1.Plans with a method for each list of options: A, B
// and so on.
func describe(t *testing.T, methods ...[]option) (*connect.Server, protoreflect.MethodDescriptors) {
	t.Helper()
	empty := proto.String(".google.protobuf.Empty")
	service := &descriptorpb.ServiceDescriptorProto{Name: proto.String("Plans")}
	for i, list := range methods {
		options := &descriptorpb.MethodOptions{}
		for _, set := range list {
			set(options)
		}
		service.Method = append(service.Method, &descriptorpb.MethodDescriptorProto{
			Name: proto.String(string(rune('A' + i))), InputType: empty, OutputType: empty, Options: options,
		})
	}
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("plans.proto"), Package: proto.String("acme.v1"), Syntax: proto.String("proto3"),
		Dependency: []string{"google/protobuf/empty.proto"}, Service: []*descriptorpb.ServiceDescriptorProto{service},
	}, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	described := file.Services().Get(0).Methods()
	srv := connect.NewServer()
	srv.Register(connect.Method{Spec: connect.Spec{Procedure: "/other/Method"}}) // no protobuf
	for i := range described.Len() {
		srv.Register(connect.Method{Spec: connect.Spec{Procedure: plans + string(described.Get(i).Name()), Schema: described.Get(i)}})
	}
	return srv, described
}

func TestCheckOptions(t *testing.T) {
	type methods = [][]option
	for name, tc := range map[string]struct {
		methods methods
		want    []string // parts of the error; none when it passes
	}{
		"no option":     {methods{{}, {path}}, nil},
		"every way in":  {methods{{path, command("plan show"), tool("get_plan"), scheduled}}, nil},
		"internal":      {methods{{internal}, {internal, command("plan"), scheduled}}, nil},
		"other names":   {methods{{command("plan"), tool("plan")}, {command("plan show"), tool("plan_show")}}, nil},
		"internal path": {methods{{internal, path}}, []string{plans + "A is internal and cannot have the option google.api.http"}},
		"internal tool": {methods{{internal, tool("plan")}}, []string{plans + "A is internal and cannot have the option netgex.api.mcp"}},
		"no command":    {methods{{command("")}}, []string{plans + `A has the command ""`}},
		"like a flag":   {methods{{command("plan --show")}}, []string{plans + `A has the command "plan --show"`}},
		"no tool name":  {methods{{tool("")}}, []string{plans + `A has the tool ""`}},
		"a dotted tool": {methods{{tool("plan.show")}}, []string{plans + `A has the tool "plan.show"`}},
		"same command":  {methods{{command("plan")}, {}, {command("plan")}}, []string{`"plan" names both`, plans + "A", plans + "C"}},
		"same tool":     {methods{{tool("plan")}, {tool("plan")}}, []string{`"plan" names both`, plans + "A", plans + "B"}},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := describe(t, tc.methods...)
			err := rpc.CheckOptions(srv)
			if (err == nil) != (len(tc.want) == 0) {
				t.Fatalf("CheckOptions() = %v, want %q", err, tc.want)
			}
			for _, part := range tc.want {
				if !strings.HasPrefix(err.Error(), "rpc: ") || !strings.Contains(err.Error(), part) {
					t.Errorf("CheckOptions() = %v, want %q", err, part)
				}
			}
		})
	}
}

func TestReadOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		options       []option
		command, tool string
		internal      bool
	}{
		"none":     {options: []option{path}},
		"both":     {options: []option{command("plan show"), tool("get_plan")}, command: "plan show", tool: "get_plan"},
		"internal": {options: []option{internal, command("plan")}, command: "plan", internal: true},
		"refused":  {options: []option{internal, command("plan"), tool("plan")}, internal: true},
	} {
		_, methods := describe(t, tc.options)
		method := methods.Get(0)
		if c, m, i := rpc.Command(method), rpc.Tool(method), rpc.IsInternal(method); c != tc.command || m != tc.tool || i != tc.internal {
			t.Errorf("%s: command %q, tool %q, internal %v", name, c, m, i)
		}
	}
	if rpc.IsInternal(nil) {
		t.Error("no method is internal")
	}
}

// Both the contract and the application open a method.
func TestBindWithTheOptions(t *testing.T) {
	srv := connect.NewServer()
	testapiconnect.RegisterLedgerHandler(srv, testapiconnect.UnimplementedLedgerHandler{})
	testapiconnect.RegisterAccountHandler(srv, &fake.Account{})
	if err := rpc.CheckOptions(srv); err != nil {
		t.Fatal(err)
	}
	for want, name := range map[string]func(protoreflect.MethodDescriptor) string{
		"balance show": rpc.Command, "show_balance": rpc.Tool,
	} {
		methods, err := rpc.Bind(srv, name, testapiconnect.LedgerBalanceProcedure)
		if err != nil || len(methods) != 1 || methods[want].Spec().Procedure != testapiconnect.LedgerBalanceProcedure {
			t.Errorf("Bind() = %v, %v", methods, err)
		}
	}
	for _, closed := range []string{testapiconnect.LedgerPostProcedure, testapiconnect.AccountShowProcedure} {
		if _, err := rpc.Bind(srv, rpc.Command, closed); err == nil || !strings.Contains(err.Error(), closed) {
			t.Errorf("Bind(%s) = %v", closed, err)
		}
	}
}
