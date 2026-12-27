package contract_test

import (
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/internal/contract"
	"github.com/legrch/netgex/internal/testkit/testapi"
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
)

func method(service, name protoreflect.Name) protoreflect.MethodDescriptor {
	file := testapi.File_ledger_proto
	if service != "Ledger" {
		file = testapi.File_testapi_proto
	}
	return file.Services().ByName(service).Methods().ByName(name)
}

func TestCheckTransport(t *testing.T) {
	const cli, grpc = rpcv1.Transport_TRANSPORT_CLI, rpcv1.Transport_TRANSPORT_GRPC
	for _, tc := range []struct {
		method    protoreflect.MethodDescriptor
		transport rpcv1.Transport
		passes    bool
	}{
		{method("Ledger", "Balance"), cli, true},
		{method("Ledger", "Balance"), rpcv1.Transport_TRANSPORT_SCHEDULE, false},
		{method("Ledger", "Audit"), grpc, false},
		{method("Ledger", "Post"), cli, false},
		{method("Ledger", "Post"), rpcv1.Transport_TRANSPORT_INPROC, true},
		{method("Account", "Show"), cli, true}, // no option
	} {
		if err := contract.CheckTransport(tc.method, tc.transport); (err == nil) != tc.passes {
			t.Errorf("CheckTransport(%s, %s) = %v", tc.method.FullName(), tc.transport, err)
		}
	}
	if contract.Has(method("Account", "Show"), grpc) || contract.Options(nil) != nil {
		t.Error("a method without the option has one")
	}
}

func TestCheckGRPC(t *testing.T) {
	const ledger = "netgex.testapi.v1.Ledger"
	if err := contract.CheckGRPC(ledger, "Post"); err == nil {
		t.Error("Post may be on gRPC")
	}
	for service, name := range map[string]string{
		ledger:                        "Balance",
		"netgex.testapi.v1.Account":   "Show",
		"netgex.testapi.v1.Workspace": "Missing",
		"netgex.testapi.v1.Unknown":   "Show", // registered by hand
		"netgex.testapi.v1.Mode":      "Show", // not a service
	} {
		if err := contract.CheckGRPC(service, name); err != nil {
			t.Errorf("%s/%s: %v", service, name, err)
		}
	}
}
