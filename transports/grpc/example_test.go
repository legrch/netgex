package grpc_test

import (
	"context"
	"fmt"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/internal/testapi"
	"github.com/legrch/netgex/internal/testapi/fake"
	"github.com/legrch/netgex/internal/testapi/testapiconnect"
	"github.com/legrch/netgex/service"
	bridge "github.com/legrch/netgex/transports/grpc"
)

// accounts is a service that registers itself, and also tells the application who
// may call its methods.
type accounts struct{ *fake.Account }

func (a accounts) RegisterGRPC(s *grpc.Server) { testapi.RegisterAccountServer(s, a) }

func (accounts) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	return testapi.RegisterAccountHandlerFromEndpoint(ctx, mux, endpoint, opts)
}

func (accounts) Access() map[string]string {
	return map[string]string{
		"/netgex.testapi.v1.Account/Show":   "member",
		"/netgex.testapi.v1.Account/Rename": "owner",
	}
}

// moved puts accounts behind an interceptor chain. It embeds the concrete type, so
// Access and everything else of accounts is still there, and replaces one method.
type moved struct {
	accounts
	srv *connect.Server
}

func (m moved) RegisterGRPC(s *grpc.Server) {
	err := bridge.Register(s, m.srv, bridge.Service{Name: "netgex.testapi.v1.Account", Implementation: m.accounts})
	if err != nil {
		panic(err)
	}
}

// withoutRule returns the methods that would be served without an access rule. An
// application checks this before it starts.
func withoutRule(registrar service.Registrar) []string {
	rules := map[string]string{}
	if declared, ok := registrar.(interface{ Access() map[string]string }); ok {
		rules = declared.Access()
	}
	s := grpc.NewServer()
	registrar.RegisterGRPC(s)
	var missing []string
	for name, info := range s.GetServiceInfo() {
		for _, method := range info.Methods {
			if full := "/" + name + "/" + method.Name; rules[full] == "" {
				missing = append(missing, full)
			}
		}
	}
	slices.Sort(missing)
	return missing
}

// Moving a service to the bridge replaces RegisterGRPC and keeps the rest of its
// type. A wrapper of service.Registrar has only the methods of that interface.
func ExampleRegister() {
	one := accounts{&fake.Account{}} // the same instance on both sides
	srv := connect.NewServer()
	testapiconnect.RegisterAccountHandler(srv, one)
	registrar := moved{accounts: one, srv: srv}

	fmt.Println("concrete type:", withoutRule(registrar))
	fmt.Println("wrapped interface:", withoutRule(struct{ service.Registrar }{registrar}))
	// Output:
	// concrete type: []
	// wrapped interface: [/netgex.testapi.v1.Account/Rename /netgex.testapi.v1.Account/Show]
}
