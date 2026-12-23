package grpc_test

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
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

// checkAccess fails when a method of registrars would be served without an access
// rule. Call it with the registrars that go to server.WithServices, and do not
// start the server when it fails. It registers them on a server of its own, so the
// health and reflection services, which netgex adds and which have no rule, are
// not in the way.
func checkAccess(registrars ...service.Registrar) error {
	s := grpc.NewServer()
	rules := map[string]string{}
	for _, registrar := range registrars {
		registrar.RegisterGRPC(s)
		if declared, ok := registrar.(interface{ Access() map[string]string }); ok {
			maps.Copy(rules, declared.Access())
		}
	}
	var missing []string
	for name, info := range s.GetServiceInfo() {
		for _, method := range info.Methods {
			if full := "/" + name + "/" + method.Name; rules[full] == "" {
				missing = append(missing, full)
			}
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("no access rule for %v", missing)
	}
	return nil
}

// Moving a service to the bridge replaces RegisterGRPC and keeps the rest of its
// type. A wrapper of service.Registrar has only the methods of that interface, and
// the check before the start finds what it lost.
func ExampleRegister() {
	one := accounts{&fake.Account{}} // the same instance on both sides
	srv := connect.NewServer()
	testapiconnect.RegisterAccountHandler(srv, one)
	registrar := moved{accounts: one, srv: srv}

	fmt.Println("concrete type:", checkAccess(registrar))
	fmt.Println("wrapped interface:", checkAccess(struct{ service.Registrar }{registrar}))
	// Output:
	// concrete type: <nil>
	// wrapped interface: no access rule for [/netgex.testapi.v1.Account/Rename /netgex.testapi.v1.Account/Show]
}
