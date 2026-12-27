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

func TestOnGRPC(t *testing.T) {
	for m, want := range map[protoreflect.MethodDescriptor]bool{
		method("Ledger", "Balance"): true,
		method("Ledger", "Audit"):   false,
		method("Ledger", "Post"):    false,
		method("Account", "Show"):   true, // no option
	} {
		if got := contract.OnGRPC(m); got != want {
			t.Errorf("OnGRPC(%s) = %t", m.FullName(), got)
		}
	}
	if contract.Has(method("Account", "Show"), rpcv1.Transport_TRANSPORT_GRPC) || contract.Options(nil) != nil {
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
