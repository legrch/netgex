package contract_test

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/internal/contract"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
)

func TestCheckTheWayIn(t *testing.T) {
	ledger := testapi.File_ledger_proto.Services().ByName("Ledger").Methods()
	account := testapi.File_testapi_proto.Services().ByName("Account").Methods()
	for method, want := range map[protoreflect.MethodDescriptor][3]bool{ // cli, mcp, schedule
		ledger.ByName("Balance"): {true, true, false},
		ledger.ByName("Audit"):   {false, false, true},
		ledger.ByName("Post"):    {false, false, false},
		account.ByName("Show"):   {true, true, true}, // no option
		fake.Contradiction():     {false, false, false},
	} {
		got := [3]bool{contract.CheckCLI(method) == nil, contract.CheckMCP(method) == nil, contract.CheckSchedule(method) == nil}
		if got != want {
			t.Errorf("%s opens on %v, want %v", method.FullName(), got, want)
		}
	}
	const want = "/netgex.testapi.v1.Ledger/Post has the option netgex.api.internal and not netgex.api.cli"
	if err := contract.CheckCLI(ledger.ByName("Post")); err == nil || err.Error() != want {
		t.Errorf("CheckCLI() = %v", err)
	}
}

func TestCheckGRPC(t *testing.T) {
	web := fake.Contradiction()
	err := contract.CheckGRPC(string(web.Parent().FullName()), string(web.Name()))
	if err == nil || !strings.Contains(err.Error(), "cannot have the option google.api.http") {
		t.Errorf("an internal method with a path: %v", err)
	}
	for service, name := range map[string]string{
		"netgex.testapi.v1.Ledger":    "Post",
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
