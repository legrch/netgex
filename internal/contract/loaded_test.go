package contract_test

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/legrch/netgex/internal/contract"
	"github.com/legrch/netgex/internal/testkit/testapi"
	netgexpb "github.com/legrch/netgex/proto/netgex/api"
)

// loaded is the contract of the ledger as a program has it that got it as bytes and
// decoded its extensions with types.
func loaded(t *testing.T, types interface {
	protoregistry.ExtensionTypeResolver
	protoregistry.MessageTypeResolver
}, change func(*descriptorpb.FileDescriptorProto)) protoreflect.MethodDescriptors {
	t.Helper()
	file := protodesc.ToFileDescriptorProto(testapi.File_ledger_proto)
	if change != nil {
		change(file)
	}
	wire, err := proto.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	read := new(descriptorpb.FileDescriptorProto)
	if err := (proto.UnmarshalOptions{Resolver: types}).Unmarshal(wire, read); err != nil {
		t.Fatal(err)
	}
	made, err := protodesc.NewFile(read, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	return made.Services().ByName("Ledger").Methods()
}

func TestOptionsOfALoadedContract(t *testing.T) {
	dynamic := new(protoregistry.Types)
	for _, option := range []protoreflect.ExtensionType{netgexpb.E_Internal, netgexpb.E_Cli, netgexpb.E_Schedule, netgexpb.E_Mcp} {
		if err := dynamic.RegisterExtension(dynamicpb.NewExtensionType(option.TypeDescriptor())); err != nil {
			t.Fatal(err)
		}
	}
	generated := testapi.File_ledger_proto.Services().ByName("Ledger").Methods()
	for name, types := range map[string]*protoregistry.Types{"unknown fields": new(protoregistry.Types), "dynamic messages": dynamic} {
		methods := loaded(t, types, nil)
		for i := range methods.Len() {
			got, want := methods.Get(i), generated.Get(i)
			if contract.IsInternal(got) != contract.IsInternal(want) ||
				contract.CLI(got).GetCommand() != contract.CLI(want).GetCommand() ||
				contract.MCP(got).GetName() != contract.MCP(want).GetName() ||
				(contract.Check(got) == nil) != (contract.Check(want) == nil) ||
				(contract.CheckCLI(got) == nil) != (contract.CheckCLI(want) == nil) ||
				(contract.CheckMCP(got) == nil) != (contract.CheckMCP(want) == nil) ||
				(contract.CheckSchedule(got) == nil) != (contract.CheckSchedule(want) == nil) {
				t.Errorf("%s: %s is not read as in the generated contract", name, want.FullName())
			}
		}
	}
}

// Options that are not what the extension says fail the check, and such a method is not
// taken for one that is open to everybody.
func TestOptionsThatCannotBeRead(t *testing.T) {
	broken := loaded(t, new(protoregistry.Types), func(file *descriptorpb.FileDescriptorProto) {
		options := new(descriptorpb.MethodOptions)
		// netgex.api.cli, a message of one byte that ends inside its first field.
		options.ProtoReflect().SetUnknown(protoreflect.RawFields{0xc2, 0xeb, 0x18, 0x01, 0x0a})
		file.Service[0].Method[0].Options = options
	}).Get(0)
	if contract.Check(broken) == nil || contract.CheckCLI(broken) == nil || contract.CheckMCP(broken) == nil {
		t.Error("options that cannot be read pass the check")
	}
	if !contract.IsInternal(broken) {
		t.Error("a method whose options cannot be read counts as open")
	}
}
