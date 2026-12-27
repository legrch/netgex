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
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
	"github.com/legrch/netgex/rpc"
)

const (
	inproc   = rpcv1.Transport_TRANSPORT_INPROC
	cli      = rpcv1.Transport_TRANSPORT_CLI
	grpc     = rpcv1.Transport_TRANSPORT_GRPC
	mcp      = rpcv1.Transport_TRANSPORT_MCP
	jsonrpc  = rpcv1.Transport_TRANSPORT_JSONRPC
	schedule = rpcv1.Transport_TRANSPORT_SCHEDULE
)

func on(name string, joins bool, transports ...rpcv1.Transport) *rpcv1.MethodOptions {
	return &rpcv1.MethodOptions{Name: name, JoinsTransaction: joins, Transports: transports}
}

// describe makes the method /acme.v1.Plans/Get with an option.
func describe(
	t *testing.T, option *rpcv1.MethodOptions, more ...func(*descriptorpb.MethodOptions),
) (*connect.Server, protoreflect.MethodDescriptor) {
	t.Helper()
	options := &descriptorpb.MethodOptions{}
	if option != nil {
		proto.SetExtension(options, rpcv1.E_Method, option)
	}
	for _, add := range more {
		add(options)
	}
	empty := proto.String(".google.protobuf.Empty")
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("plans.proto"), Package: proto.String("acme.v1"), Syntax: proto.String("proto3"),
		Dependency: []string{"google/protobuf/empty.proto"},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: proto.String("Plans"),
			Method: []*descriptorpb.MethodDescriptorProto{{
				Name: proto.String("Get"), InputType: empty, OutputType: empty, Options: options,
			}},
		}},
	}, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	method := file.Services().Get(0).Methods().Get(0)
	srv := connect.NewServer()
	srv.Register(connect.Method{Spec: connect.Spec{Procedure: "/other/Method"}}, // no protobuf
		connect.Method{Spec: connect.Spec{Procedure: plans, Schema: method}})
	return srv, method
}

func TestCheckOptionsOfAPath(t *testing.T) {
	const http = rpcv1.Transport_TRANSPORT_HTTP
	for name, tc := range map[string]struct {
		option *rpcv1.MethodOptions
		passes bool
	}{
		"no option":    {nil, true},
		"listed":       {on("", false, http, grpc), true},
		"not listed":   {on("", false, inproc, grpc), false},
		"no transport": {on("", false), false},
	} {
		srv, _ := describe(t, tc.option, func(options *descriptorpb.MethodOptions) {
			proto.SetExtension(options, annotations.E_Http, &annotations.HttpRule{
				Pattern: &annotations.HttpRule_Get{Get: "/v1/plan"},
			})
		})
		err := rpc.CheckOptions(srv)
		if tc.passes != (err == nil) || err != nil && !strings.Contains(err.Error(), plans+" has a path of google.api.http") {
			t.Errorf("%s: CheckOptions() = %v", name, err)
		}
	}
}

const plans = "/acme.v1.Plans/Get"

func TestCheckOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		option *rpcv1.MethodOptions
		want   string // empty: it passes
	}{
		"no option":                  {nil, ""},
		"closed":                     {on("", false), ""},
		"every transport":            {on("plan show", false, 1, 2, 3, 4, 5, 6, 7), ""},
		"style of another transport": {on("plan.show", false, cli, mcp), ""},
		"no name needed":             {on("", false, inproc, grpc, rpcv1.Transport_TRANSPORT_HTTP, jsonrpc, schedule), ""},
		"HTTP and gRPC":              {on("", false, rpcv1.Transport_TRANSPORT_HTTP, grpc), ""},
		"HTTP alone":                 {on("", false, inproc, rpcv1.Transport_TRANSPORT_HTTP), "and not TRANSPORT_GRPC"},
		"joins":                      {on("", true, inproc), ""},
		"joins and closed":           {on("", true), ""},
		"joins on the network":       {on("", true, inproc, grpc), "joins the transaction of its caller"},
		"joins on a schedule":        {on("", true, schedule), "cannot have the transport TRANSPORT_SCHEDULE"},
		"twice":                      {on("", false, inproc, grpc, inproc), "has the transport TRANSPORT_INPROC twice"},
		"unspecified":                {on("", false, 0), "has the transport TRANSPORT_UNSPECIFIED"},
		"of a newer contract":        {on("", false, 99), "has the transport 99"},
		"a command without a name":   {on("", false, inproc, cli), "has the transport TRANSPORT_CLI and no name"},
		"a tool without a name":      {on("", false, mcp), "has the transport TRANSPORT_MCP and no name"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := describe(t, tc.option)
			err := rpc.CheckOptions(srv)
			if tc.want == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), "rpc: "+plans+" ") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("CheckOptions() = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestName(t *testing.T) {
	for name, tc := range map[string]struct {
		option    *rpcv1.MethodOptions
		transport rpcv1.Transport
		want      string
	}{
		"no option":             {nil, cli, ""},
		"not listed":            {on("plan show", false, cli), mcp, ""},
		"as it is written":      {on("plan show", false, cli, mcp), mcp, "plan show"},
		"given":                 {on("plan.show", false, jsonrpc), jsonrpc, "plan.show"},
		"not given":             {on("", false, schedule), schedule, plans},
		"in the process":        {on("plan show", false, cli, inproc), inproc, plans},
		"joins off the process": {on("plan show", true, inproc, cli), cli, ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, method := describe(t, tc.option)
			if got := rpc.Name(tc.transport)(method); got != tc.want {
				t.Errorf("Name() = %q, want %q", got, tc.want)
			}
			if got := rpc.Options(method); !proto.Equal(got, tc.option) {
				t.Errorf("Options() = %v", got)
			}
		})
	}
}

// Both the contract and the application open a method.
func TestBindWithTheOption(t *testing.T) {
	srv := connect.NewServer()
	testapiconnect.RegisterLedgerHandler(srv, testapiconnect.UnimplementedLedgerHandler{})
	testapiconnect.RegisterAccountHandler(srv, &fake.Account{})
	if err := rpc.CheckOptions(srv); err != nil {
		t.Fatal(err)
	}
	methods, err := rpc.Bind(srv, rpc.Name(cli), testapiconnect.LedgerBalanceProcedure)
	if err != nil || len(methods) != 1 || methods["balance show"].Spec().Procedure != testapiconnect.LedgerBalanceProcedure {
		t.Errorf("Bind() = %v, %v", methods, err)
	}
	dotted := func(m protoreflect.MethodDescriptor) string { return strings.ReplaceAll(rpc.Name(cli)(m), " ", ".") }
	if methods, err = rpc.Bind(srv, dotted, testapiconnect.LedgerBalanceProcedure); err != nil || methods["balance.show"].Descriptor() == nil {
		t.Errorf("Bind() = %v, %v", methods, err)
	}
	for _, closed := range []string{testapiconnect.LedgerPostProcedure, testapiconnect.AccountShowProcedure} {
		if _, err := rpc.Bind(srv, rpc.Name(cli), closed); err == nil || !strings.Contains(err.Error(), closed) {
			t.Errorf("Bind(%s) = %v", closed, err)
		}
	}
}
