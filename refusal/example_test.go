package refusal_test

import (
	"errors"
	"fmt"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/refusal"
)

func ExampleRules() {
	const api refusal.Domain = "shop.example"
	errNoInvoice := errors.New("billing: no invoice")
	rules := api.Rules(refusal.Rule{
		Cause: errNoInvoice, Code: codes.NotFound, Reason: "no_such_invoice", Metadata: refusal.FieldOf("invoiceId"),
	})

	for _, cause := range []error{
		fmt.Errorf("load row 7: %w", errNoInvoice),
		errors.New("billing: the database refused the password"),
	} {
		st := status.Convert(rules.Error(cause))
		info := st.Details()[0].(*errdetails.ErrorInfo)
		fmt.Printf("%s %q %s %s %v\n", st.Code(), st.Message(), info.GetDomain(), info.GetReason(), info.GetMetadata())
	}
	// Output:
	// NotFound "no such invoice" shop.example no_such_invoice map[field:invoiceId]
	// Internal "internal error" shop.example internal map[]
}
